package viewer

import (
	"encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

type responseKey struct {
	Turn     session.TurnID
	ID       string
	Sequence sessionstore.Sequence
}

type timing struct{ start, end time.Time }
type decodedChild struct {
	child Child
	ok    bool
	err   error
}

type childAttempt struct {
	id       operation.ID
	rework   uint64
	launch   LaunchState
	approval bool
}

// The edge keeps the original handle, even if the snapshot arrives in ID
// order rather than in the order in which attempts were requested.
func (p *projection) rememberAttempt(child Child, id operation.ID) {
	if child.rework == 0 || p.attempts[child.handle].rework > child.rework {
		return
	}
	if p.attempts == nil {
		p.attempts = make(map[operation.ID]childAttempt)
	}
	p.attempts[child.handle] = childAttempt{id, child.rework, child.Launch, child.ParentApprovalPending}
}

func (p *projection) childStatus(handle operation.ID, status operation.Status) operation.Status {
	if a, ok := p.attempts[handle]; ok {
		if latest, exists := p.operations[a.id]; exists {
			return latest.Status
		}
	}
	return status
}

type projection struct {
	attempts             map[operation.ID]childAttempt
	compact              *childDisplay
	children             map[operation.ID]decodedChild
	view                 host.View
	cursor               sessionstore.Sequence
	recent               []host.HistoryItem
	recentNext           int
	activityTimes        [256]time.Time
	activityNext         int
	activityCount        int
	lastActivityAt       time.Time
	operations           map[operation.ID]operation.Operation
	unfinished           map[operation.ID]struct{}
	operationRawCapacity int64
	times                map[operation.ID]timing
	callTargets          map[string]string
	callOrder            []string
	targets              map[operation.ID]string
	opSequences          map[operation.ID]sessionstore.Sequence
	responses            map[responseKey]bool
	usage                Usage
	lastUsage            Usage
	lastContext          CallContext
	outputTPS            float64
	outputTPSKnown       bool
	observedRework       uint64
	finish               *Finish
	end                  *sessionstore.EndRecord
	activity             string
	activityIsModel      bool
	usageWaitUntil       time.Time
	liveUsageRetryAt     time.Time
	runtime              Liveness
	resync               bool
	more                 bool
	problem              string
	managedPolicyMode    string
	selection            *sessionstore.RuntimeSelection
	observedModel        string
	// oldModelHandles are the child start handles this Session's history
	// records as started on a superseded model version under "all" (Job 4,
	// section 5), keyed by handle so rows() can mark exactly those children.
	oldModelHandles map[operation.ID]bool
}
type Model struct {
	version  uint64
	mu       sync.Mutex
	options  Options
	sessions map[session.ID]*projection
	memory   projectionMemory
	selected session.ID
}

func New(options Options) *Model {
	if options.RecentLimit <= 0 {
		options.RecentLimit = 128
	}
	if options.RecentLimit > 4096 {
		options.RecentLimit = 4096
	}
	return &Model{options: options, sessions: map[session.ID]*projection{}}
}
func copyValue[T any](v T) (T, error) {
	var out T
	b, err := json.Marshal(v)
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	return out, err
}
func validPage(after sessionstore.Sequence, page host.HistoryPage) bool {
	cursor := after
	for _, item := range page.Items {
		if cursor == sessionstore.Sequence(math.MaxUint64) || item.Sequence != cursor+1 {
			return false
		}
		cursor = item.Sequence
	}
	return page.NextAfter == cursor && (!page.More || len(page.Items) > 0)
}

// Replace starts a subscription epoch from sequence 1. Only the current Watch
// may call it; delayed responses from old subscriptions must not start epochs.
func (m *Model) Replace(id session.ID, view host.View) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.version++
	if id == "" || view.Session.Session.ID != id || !validPage(0, view.History) {
		return ErrInvalidPage
	}
	v, err := copyValue(view)
	if err != nil {
		return err
	}
	p := &projection{operations: map[operation.ID]operation.Operation{}, times: map[operation.ID]timing{}, responses: map[responseKey]bool{}, runtime: RuntimeUnknown,
		callTargets: map[string]string{}, targets: map[operation.ID]string{}, opSequences: map[operation.ID]sessionstore.Sequence{}}
	before := measureProjection(m.sessions[id])
	m.sessions[id] = p
	defer func() { m.memory.replace(before, measureProjection(p)) }()
	if m.selected == "" {
		m.selected = id
	}
	m.snapshot(p, v)
	for _, item := range v.History.Items {
		if err = m.item(p, item); err != nil {
			p.resync = true
			p.runtime = RuntimeUnknown
			return err
		}
	}
	m.mergeOperations(p, v.Operations, nil)
	p.more = v.History.More
	return nil
}

// Child plans are decoded when their Operation changes, never when a UI asks
// for rows or advances its clock.
func (m *Model) setOperation(p *projection, op operation.Operation) bool {
	return m.observeOperation(p, op, nil)
}
func (m *Model) observeOperation(p *projection, op operation.Operation, changed *[]session.ID) bool {
	old, exists := p.operations[op.ID]
	if exists && (reflect.DeepEqual(old, op) || terminal(old.Status) && !terminal(op.Status)) {
		// An ID lookup can see the terminal checkpoint before an older
		// queued event or page arrives. An Operation does not go live again
		// within this projection epoch.
		return false
	}
	var childChanged bool
	if m.options.DecodeChild != nil {
		child, ok, err := m.options.DecodeChild(p.view.Session.Session.ID, op)
		if child.Selection != nil {
			selection := *child.Selection
			selection.Binding = ""
			child.Selection = &selection
		}
		p.rememberAttempt(child, op.ID)
		if changed != nil && err == nil {
			id := child.ID
			if child.handle != "" {
				id = p.children[child.handle].child.ID
			}
			if id != "" {
				*changed = append(*changed, id)
			}
		}
		decoded := decodedChild{child, ok, err}
		childChanged = !reflect.DeepEqual(p.children[op.ID], decoded)
		if ok || err != nil {
			if p.children == nil {
				p.children = make(map[operation.ID]decodedChild)
			}
			p.children[op.ID] = decoded
		} else {
			delete(p.children, op.ID)
		}
	}
	if terminal(op.Status) {
		// Only metadata and the decoded lineage are used by viewer rows.
		// Terminal states from replayed pages must not accumulate here.
		delete(p.unfinished, op.ID)
		op = operation.Operation{ID: op.ID, Type: op.Type, ToolName: op.ToolName, Status: op.Status}
	} else {
		if p.unfinished == nil {
			p.unfinished = make(map[operation.ID]struct{})
		}
		p.unfinished[op.ID] = struct{}{}
	}
	p.operationRawCapacity += operationRawCapacity(op) - operationRawCapacity(old)
	p.operations[op.ID] = op
	return childChanged || !exists || !reflect.DeepEqual(old, op)
}

func (m *Model) mergeOperations(p *projection, ops []operation.Operation, removed []operation.ID) bool {
	changed := false
	for _, id := range removed {
		if op, ok := p.operations[id]; ok {
			p.operationRawCapacity -= operationRawCapacity(op)
			delete(p.operations, id)
			delete(p.unfinished, id)
			delete(p.children, id)
			changed = true
		}
	}
	for _, op := range ops {
		changed = m.setOperation(p, op) || changed
	}
	return changed
}

func (m *Model) snapshot(p *projection, v host.View) {
	p.view.Session = v.Session
	p.view.Generation = v.Generation
	p.view.Revision = v.Revision
	p.view.Running = v.Running
	p.view.Failure = v.Failure
	p.view.ProjectInstructions = v.ProjectInstructions
	p.view.ModelPhase = v.ModelPhase
	p.liveUsageRetryAt = v.Progress.UsageRetryAt()
	p.runtime = RuntimeUnknown
	if v.Generation != "" {
		p.runtime = RuntimeStopped
		if v.Running {
			p.runtime = RuntimeRunning
		}
	}
}
func (m *Model) AppendPage(id session.ID, after sessionstore.Sequence, view host.View) error {
	return m.appendPage(id, after, view, nil)
}

func (m *Model) appendPage(id session.ID, after sessionstore.Sequence, view host.View, removed []operation.ID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := true
	defer func() {
		if changed {
			m.version++
		}
	}()
	p := m.sessions[id]
	if p == nil || p.resync {
		return ErrResync
	}
	if view.Session.Session.ID != id || view.Generation != p.view.Generation {
		p.resync = true
		p.runtime = RuntimeUnknown
		return ErrStale
	}
	if after != p.cursor || !validPage(after, view.History) {
		p.resync = true
		p.runtime = RuntimeUnknown
		return ErrInvalidPage
	}
	if view.Revision < p.view.Revision {
		return ErrStale
	}
	unchanged := (!view.Running || p.runtime != RuntimeUnknown) && len(view.History.Items) == 0 && !view.History.More && !p.more && view.Revision == p.view.Revision && reflect.DeepEqual(view.Session, p.view.Session) && view.Running == p.view.Running && view.Failure == p.view.Failure && view.ModelPhase == p.view.ModelPhase && view.Progress.UsageRetryAt().Equal(p.liveUsageRetryAt) && reflect.DeepEqual(view.ProjectInstructions, p.view.ProjectInstructions)
	if unchanged && len(view.Operations) == 0 && len(removed) == 0 {
		changed = false
		return nil
	}
	v, err := copyValue(view)
	if err != nil {
		return err
	}
	before := measureProjection(p)
	defer func() { m.memory.replace(before, measureProjection(p)) }()
	m.snapshot(p, v)
	for _, item := range v.History.Items {
		if err = m.item(p, item); err != nil {
			p.resync = true
			p.runtime = RuntimeUnknown
			return err
		}
	}
	changed = m.mergeOperations(p, v.Operations, removed) || !unchanged
	p.more = v.History.More
	return nil
}

// Apply accepts only the next post-commit event. Old revisions/generations cannot
// overwrite state. A missing revision or history sequence requires resync.
func (m *Model) Apply(id session.ID, event host.Event) error {
	return m.apply(id, event, nil)
}
func (m *Model) apply(id session.ID, event host.Event, changed *[]session.ID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.sessions[id]
	if p == nil || p.resync {
		return ErrResync
	}
	if event.Generation != p.view.Generation || event.Revision <= p.view.Revision {
		return ErrStale
	}
	if event.Kind == "gap" || event.Revision != p.view.Revision+1 || p.more {
		p.resync = true
		p.runtime = RuntimeUnknown
		m.version++
		return ErrResync
	}
	if event.Kind == "progress" || event.Kind == "context" {
		// The main chat consumes stream text. The viewer needs only the reset.
		if event.Kind == "progress" {
			if until := event.Progress.UsageRetryAt(); !until.Equal(p.liveUsageRetryAt) {
				p.liveUsageRetryAt = until
				m.version++
			}
		}
		p.view.Revision = event.Revision
		return nil
	}
	m.version++
	e, err := copyValue(event)
	if err != nil {
		return err
	}
	before := measureProjection(p)
	defer func() { m.memory.replace(before, measureProjection(p)) }()
	switch e.Kind {
	case "item":
		if e.Item == nil || e.Item.Sequence != p.cursor+1 {
			p.resync = true
			p.runtime = RuntimeUnknown
			return ErrResync
		}
		if err = m.item(p, *e.Item); err != nil {
			p.resync = true
			p.runtime = RuntimeUnknown
			return err
		}
		switch data := e.Item.Data.(type) {
		case sessionstore.ToolCallStatus:
			for _, op := range data.Operations {
				m.observeOperation(p, op, changed)
			}
		case inbox.Input:
			if op, err := sessionstore.DecodeOperationIntent(data); err == nil {
				m.observeOperation(p, op, changed)
			}
		}
	case "operation":
		if e.Operation == nil || e.Operation.ID == "" {
			p.resync = true
			p.runtime = RuntimeUnknown
			return ErrResync
		}
		m.observeOperation(p, *e.Operation, changed)
	case "stopped":
		p.runtime = RuntimeStopped
		p.view.Running = false
		p.liveUsageRetryAt = time.Time{}
	default:
		p.resync = true
		p.runtime = RuntimeUnknown
		return ErrResync
	}
	p.view.Revision = e.Revision
	return nil
}
func (m *Model) Disconnect(id session.ID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.sessions[id]; p != nil && (p.runtime != RuntimeUnknown || p.view.ModelPhase != "" || !p.liveUsageRetryAt.IsZero()) {
		p.runtime = RuntimeUnknown
		p.view.ModelPhase = ""
		p.liveUsageRetryAt = time.Time{}
		m.version++
	}
}
func (m *Model) Invalidate(id session.ID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.version++
	if p := m.sessions[id]; p != nil {
		p.runtime = RuntimeUnknown
		p.resync = true
	}
}
func (m *Model) item(p *projection, item host.HistoryItem) error {
	return m.observeItem(p, item, true)
}

func (m *Model) observeItem(p *projection, item host.HistoryItem, keepRecent bool) error {
	if item.Sequence != p.cursor+1 {
		return ErrInvalidPage
	}
	if m.options.DecodeFinish != nil {
		f, err := m.options.DecodeFinish(item)
		if err != nil {
			return err
		}
		if f != nil {
			if p.finish != nil {
				return fmt.Errorf("multiple canonical Finish records")
			}
			p.finish = f
			if rec, ok := item.Data.(sessionstore.HostRecord); ok && rec.Finish != nil {
				p.observedRework = rec.Finish.Rework
			}
			p.finish.RecordedAt = item.RecordedAt
		}
	}
	p.cursor = item.Sequence
	p.activityTimes[p.activityNext] = item.RecordedAt
	p.activityNext = (p.activityNext + 1) % len(p.activityTimes)
	p.activityCount = min(p.activityCount+1, len(p.activityTimes))
	if item.RecordedAt.After(p.lastActivityAt) {
		p.lastActivityAt = item.RecordedAt
	}
	if keepRecent {
		if len(p.recent) < m.options.RecentLimit {
			p.recent = append(p.recent, item)
		} else {
			p.recent[p.recentNext] = item
			p.recentNext = (p.recentNext + 1) % len(p.recent)
		}
	}
	switch data := item.Data.(type) {
	case sessionstore.HostRecord:
		if data.Kind == sessionstore.HostEnded {
			p.end = data.End
		}
		if a := data.Activity; a != nil && a.Kind == "host_start" {
			p.end = nil
		}
		if a := data.Activity; a != nil && a.Kind == "usage_limit_wait" {
			p.usageWaitUntil = a.RetryAt
		}
		if data.Activity != nil && data.Activity.Kind == llm.ActivityModelVersionOld && data.Activity.VersionOld != nil && data.Activity.VersionOld.Handle != "" && !strings.HasSuffix(data.Activity.VersionOld.Source, "(lead)") {
			// Job 4, section 5: this Session recorded one of its children as
			// started on a superseded version. Remember the handle so the
			// child's card can show the old mark from the record alone. A
			// "role worker (lead)" note carries the lead's handle but is about
			// a worker bound below it, so it does not mark the lead's card.
			if p.oldModelHandles == nil {
				p.oldModelHandles = map[operation.ID]bool{}
			}
			p.oldModelHandles[operation.ID(data.Activity.VersionOld.Handle)] = true
		}
		if data.Kind == sessionstore.HostContext && data.Context != nil && data.Context.Conversation != nil && data.Context.Conversation.Usage != nil {
			addUsage(&p.usage, *data.Context.Conversation.Usage)
		}
		if data.Kind == sessionstore.HostContext && data.Context != nil && data.Context.Usage != nil {
			addUsage(&p.usage, *data.Context.Usage)
		}
		if data.Kind == "configuration" {
			p.managedPolicyMode = sessionstore.ManagedPolicyModeFromConfiguration(data.Configuration)
			p.selection = sessionstore.SelectionFromConfiguration(data.Configuration)
		} else if data.Kind == sessionstore.HostRuntimeApplied && data.Selection != nil {
			copy := *data.Selection
			if p.selection == nil || p.selection.Model != copy.Model || p.selection.Provider != copy.Provider {
				p.clearLastResponse()
			}
			p.selection = &copy
			p.observedModel = ""
			if copy.Binding != "" {
				p.managedPolicyMode = sessionstore.ManagedPolicyModeFromConfiguration([]byte(copy.Binding))
			} else if copy.Provider != "claude-code" {
				p.managedPolicyMode = ""
			}
		}
	case sessionstore.Fork:
		clear(p.operations)
		clear(p.unfinished)
		clear(p.children)
		clear(p.attempts)
		p.finish, p.end, p.observedRework = nil, nil, 0
		p.operationRawCapacity = 0
		p.managedPolicyMode = ""
		p.selection = nil
		p.clearLastResponse()
		p.observedModel = ""
		clear(p.oldModelHandles)
	case sessionstore.ModelResponse:
		// A committed response supersedes a historical usage-limit wait.
		p.usageWaitUntil = time.Time{}
		if data.Response.Model != "" {
			p.observedModel = SafeText(data.Response.Model)
		}
		key := responseKey{Turn: data.TurnID, ID: data.Response.ID}
		if data.Response.ID == "" {
			key = responseKey{Sequence: item.Sequence}
		}
		if !p.responses[key] {
			p.responses[key] = true
			addUsage(&p.usage, data.Response.Usage)
			p.observeLastResponse(data.Response)
		}
		for _, out := range data.Response.Output {
			if msg, ok := out.Data.(llm.Message); ok && msg.Role == llm.RoleAssistant {
				p.activity, p.activityIsModel = short(msg.Text), true
			}
			if call, ok := out.Data.(llm.ToolCall); ok {
				p.activity, p.activityIsModel = "tool: "+short(call.Name), false
				if _, exists := p.callTargets[call.CallID]; !exists {
					p.callOrder = append(p.callOrder, call.CallID)
				}
				p.callTargets[call.CallID] = SafeToolTarget(call)
				// This is a disposable display linkage cache, not tool state.
				if len(p.callOrder) > 4096 {
					delete(p.callTargets, p.callOrder[0])
					p.callOrder = p.callOrder[1:]
				}
			}
		}
	case inbox.Input:
		if peer, e := data.DecodePeerMessage(); e == nil && peer.Kind == "message" && peer.Rework != 0 {
			p.finish, p.end, p.observedRework = nil, nil, peer.Rework
			p.activity, p.activityIsModel = "", false
			p.usageWaitUntil = time.Time{}
		}
		switch data.Kind {
		case inbox.InputExternal:
			var text string
			if json.Unmarshal(data.Payload, &text) == nil {
				p.activity, p.activityIsModel = "input: "+short(text), false
			}
		case inbox.InputControl:
			p.activity, p.activityIsModel = "control received", false
		case inbox.InputCrash:
			p.activity, p.activityIsModel = "crash recorded", false
		}
	case sessionstore.ToolCallStatus:
		if target, ok := p.callTargets[data.CallID]; ok {
			for _, id := range data.Status.WaitingFor {
				p.targets[id] = target
			}
			for _, op := range data.Operations {
				p.targets[op.ID] = target
			}
		}
		for _, op := range data.Operations {
			p.opSequences[op.ID] = item.Sequence
			t := p.times[op.ID]
			if !item.RecordedAt.IsZero() {
				if op.Status == operation.StatusReady && t.start.IsZero() {
					t.start = item.RecordedAt
				}
				if terminal(op.Status) {
					t.end = item.RecordedAt
				}
			}
			p.times[op.ID] = t
		}
	}
	return nil
}
func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	const limit = 160
	if len(s) <= limit {
		return s
	}
	// Fields has collapsed CR/LF. Check one extra ASCII byte to ensure
	// a combining mark does not extend the last displayed character.
	for i := range limit + 1 {
		if s[i] >= utf8.RuneSelf {
			return shortUnicode(s, limit)
		}
	}
	return s[:limit] + "..."
}

func shortUnicode(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	end, state, runes := 0, -1, 0
	for end < len(s) {
		cluster, _, _, next := uniseg.FirstGraphemeClusterInString(s[end:], state)
		runes += utf8.RuneCountInString(cluster)
		if runes > limit {
			break
		}
		end += len(cluster)
		state = next
	}
	return s[:end] + "..."
}

func (p *projection) observeLastResponse(r llm.Response) {
	g := r.Generation
	// Late responses still count toward total spend. Do not combine their
	// usage with the window or throughput of the newly selected model.
	if g != nil && g.Model != "" && p.selection != nil && g.Model != p.selection.Model {
		return
	}
	p.lastUsage, p.lastContext = Usage{}, CallContext{}
	addUsage(&p.lastUsage, r.Usage)
	var rate float64
	var known bool
	if g != nil {
		rate, known = g.OutputTPS()
		if g.ContextKnown {
			p.lastContext.Input, p.lastContext.Known = g.ContextInput()
		}
		p.lastContext.Window = max(0, g.ContextWindow)
	}
	if known || !p.lastUsage.Known || !llm.ReportedTokens(r.Usage).OutputKnown {
		p.outputTPS, p.outputTPSKnown = rate, known
	}
}

func (p *projection) clearLastResponse() {
	p.lastUsage, p.lastContext = Usage{}, CallContext{}
	p.outputTPS, p.outputTPSKnown = 0, false
}

func addUsage(total *Usage, u llm.Usage) {
	total.Responses++
	for _, field := range u.Unknown {
		if !slices.Contains(total.Unknown, field) {
			total.Unknown = append(total.Unknown, field)
		}
	}
	total.Partial = total.Partial || len(u.Unknown) > 0
	known := len(u.Raw) > 0 && string(u.Raw) != "null" || u.InputTokens != 0 || u.OutputTokens != 0 || u.CachedInputTokens != 0 || u.CacheWriteInputTokens != 0 || u.ReasoningTokens != 0
	if !known {
		total.Partial = true
		return
	}
	values := []int64{u.InputTokens, u.CachedInputTokens, u.CacheWriteInputTokens, u.OutputTokens, u.ReasoningTokens}
	targets := []*int64{&total.Input, &total.CachedInput, &total.CacheWriteInput, &total.Output, &total.Reasoning}
	total.Known = true
	for i, v := range values {
		*targets[i] += v
	}
}

// AddUsage shares the existing Known/Partial/overflow rules with read-only analyses.
func AddUsage(total *Usage, u llm.Usage) { addUsage(total, u) }
func terminal(s operation.Status) bool {
	return s == operation.StatusCompleted || s == operation.StatusFailed || s == operation.StatusCanceled
}
func elapsed(start, end, now time.Time, runtime Liveness) Duration {
	if start.IsZero() {
		return Duration{}
	}
	if end.IsZero() {
		if runtime != RuntimeRunning {
			return Duration{}
		}
		end = now
	}
	if end.Before(start) {
		return Duration{}
	}
	return Duration{Known: true, Value: end.Sub(start)}
}
func (m *Model) base(id session.ID, p *projection, now time.Time) Row {
	r := Row{ID: id, Runtime: RuntimeUnknown, More: true}
	if p == nil {
		return r
	}
	if p.compact != nil {
		return childDisplayAt(p.compact.Row, now)
	}
	r.ProjectInstructions = p.view.ProjectInstructions
	r.ManagedPolicyMode = p.managedPolicyMode
	if p.selection != nil {
		copy := *p.selection
		copy.Binding = ""
		r.Selection = &copy
	}
	r.ObservedModel = p.observedModel
	r.Generation = p.view.Generation
	r.Runtime = p.runtime
	r.Failure = p.view.Failure
	r.Activity, r.ActivityIsModel = p.activity, p.activityIsModel
	r.ModelPhase = p.view.ModelPhase
	r.UsageWaitUntil = p.usageWaitUntil
	if !p.liveUsageRetryAt.IsZero() && !p.resync {
		r.UsageWaitUntil = p.liveUsageRetryAt
	}
	r.CreatedAt = p.view.Session.Session.CreatedAt
	r.LastActivityAt = p.lastActivityAt
	cutoff := now.Add(-10 * time.Minute)
	for i := 0; i < p.activityCount; i++ {
		at := p.activityTimes[(p.activityNext-p.activityCount+i+len(p.activityTimes))%len(p.activityTimes)]
		if !at.IsZero() && (now.IsZero() || !at.Before(cutoff) && !at.After(now)) {
			r.RecentActivity = append(r.RecentActivity, at)
		}
	}
	r.Usage = p.usage
	r.LastUsage, r.LastContext = p.lastUsage, p.lastContext
	r.OutputTPS = p.outputTPS
	r.OutputTPSKnown = p.outputTPSKnown
	r.Usage.Partial = r.Usage.Partial || p.more || p.resync
	r.Cursor = p.cursor
	r.More = p.more
	r.NeedsResync = p.resync
	r.Problem = p.problem
	r.Finish = p.finish
	r.ObservedRework = p.observedRework
	if p.end != nil {
		end := *p.end
		r.End = &end
		r.Runtime = RuntimeStopped
		r.UsageWaitUntil = time.Time{}
	}
	if p.finish != nil || p.end != nil || p.resync || p.runtime == RuntimeStopped {
		r.ModelPhase = ""
	}
	end := time.Time{}
	if p.finish != nil {
		end = p.finish.RecordedAt
	} else if p.end != nil {
		end = p.end.EndedAt
	}
	r.Elapsed = elapsed(p.view.Session.Session.CreatedAt, end, now, p.runtime)
	for _, op := range p.operations {
		t := p.times[op.ID]
		runtime := p.runtime
		if terminal(op.Status) && t.end.IsZero() {
			runtime = RuntimeUnknown
		}
		r.Operations = append(r.Operations, OperationRow{ID: op.ID, Tool: op.ToolName, Target: p.targets[op.ID], Type: op.Type, Status: op.Status, Sequence: p.opSequences[op.ID], Elapsed: elapsed(t.start, t.end, now, runtime)})
	}
	sort.Slice(r.Operations, func(i, j int) bool { return r.Operations[i].ID < r.Operations[j].ID })
	return r
}
func (m *Model) rows(now time.Time) []Row {
	byID := map[session.ID]Row{}
	for id, p := range m.sessions {
		byID[id] = m.base(id, p, now)
	}
	ids := make([]session.ID, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if m.options.DecodeChild != nil {
		for _, parent := range ids {
			p := m.sessions[parent]
			ops := make([]operation.Operation, 0, len(p.operations))
			for _, op := range p.operations {
				ops = append(ops, op)
			}
			sort.Slice(ops, func(i, j int) bool { return ops[i].ID < ops[j].ID })
			for _, op := range ops {
				decoded := p.children[op.ID]
				child, ok, err := decoded.child, decoded.ok, decoded.err
				if err != nil {
					r := byID[parent]
					r.Problem = "invalid child plan: " + err.Error()
					byID[parent] = r
					continue
				}
				if !ok {
					continue
				}
				if child.ID == "" || child.ID == parent {
					r := byID[parent]
					r.Problem = "invalid child identity"
					byID[parent] = r
					continue
				}
				r, exists := byID[child.ID]
				if !exists {
					r = m.base(child.ID, nil, now)
				}
				if r.ParentID != "" && (r.ParentID != parent || r.ParentOperationID != op.ID) {
					r.Problem = "child has conflicting parent operations"
					byID[child.ID] = r
					continue
				}
				r.ParentID = parent
				r.ParentRuntime = p.runtime
				r.ParentOperationID = op.ID
				r.ParentOperationStatus = p.childStatus(op.ID, op.Status)
				r.Label = child.Label
				r.PurposeID, r.Layer = child.PurposeID, child.Layer
				r.PurposeMaxActive, r.PurposeMaxPerParent = child.PurposeMaxActive, child.PurposeMaxPerParent
				r.ParentApprovalPending = child.ParentApprovalPending
				r.Launch = child.Launch
				// The parent's attempt can advance while the child still has its
				// previous Finish in the display cache (including a retired display).
				// Expose a fresh launch using only parent evidence until the matching
				// peer input is committed. Do not mutate the saved child projection.
				if attempt, ok := p.attempts[op.ID]; ok {
					r.ParentAttemptID, r.Launch = attempt.id, attempt.launch
					r.ParentApprovalPending = attempt.approval
					if r.ObservedRework < attempt.rework {
						if !terminal(r.ParentOperationStatus) && r.Launch == "" {
							r.Launch = Launching
						}
						r.Finish, r.End, r.Runtime = nil, nil, RuntimeUnknown
						r.Activity, r.ActivityIsModel, r.ModelPhase = "", false, ""
						r.Elapsed, r.Operations, r.RecentActivity = Duration{}, nil, nil
						r.UsageWaitUntil, r.LastActivityAt = time.Time{}, time.Time{}
						r.OutputTPSKnown, r.OutputTPS, r.LastUsage, r.LastContext = false, 0, Usage{}, CallContext{}
					}
				}
				if terminal(r.ParentOperationStatus) || r.ParentOperationStatus == operation.StatusCanceling || r.Finish != nil || r.End != nil || r.Launch == Launching && (!r.LastActivityAt.IsZero() || r.ModelPhase != "" || !r.UsageWaitUntil.IsZero()) {
					r.Launch = ""
				}
				if terminal(r.ParentOperationStatus) || p.runtime == RuntimeStopped || r.Finish != nil || r.End != nil {
					r.ParentApprovalPending = false
				}
				if terminal(r.ParentOperationStatus) || p.runtime == RuntimeStopped {
					r.ModelPhase = ""
				}
				if r.Selection == nil && child.Selection != nil {
					copy := *child.Selection
					copy.Binding = ""
					r.Selection = &copy
				}
				// Job 4, section 5: the parent Session's own canonical
				// history recorded this start handle as a kept old version.
				if p.oldModelHandles[op.ID] {
					r.OldModel = true
				}

				byID[child.ID] = r
			}
		}
	}
	children := map[session.ID][]session.ID{}
	for id, r := range byID {
		children[r.ParentID] = append(children[r.ParentID], id)
	}
	for p := range children {
		sort.Slice(children[p], func(i, j int) bool { return children[p][i] < children[p][j] })
	}
	var rows []Row
	visited := map[session.ID]bool{}
	var walk func(session.ID, int)
	walk = func(id session.ID, depth int) {
		if visited[id] {
			return
		}
		visited[id] = true
		r := byID[id]
		r.Depth = depth
		// The parent may settle before its next child snapshot is fetched.
		// A retained descendant from the stopped attempt is no longer live.
		if parent, ok := byID[r.ParentID]; ok && !parent.NeedsResync && (terminal(parent.ParentOperationStatus) || parent.ParentRuntime == RuntimeStopped || parent.End != nil || parent.Launch != "") {
			r.ParentRuntime = RuntimeStopped
			byID[id] = r
		}
		rows = append(rows, r)
		for _, child := range children[id] {
			walk(child, depth+1)
		}
	}
	for _, id := range children[""] {
		walk(id, 0)
	}
	all := make([]session.ID, 0, len(byID))
	for id := range byID {
		all = append(all, id)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	for _, id := range all {
		if !visited[id] {
			r := byID[id]
			r.Problem = "cyclic parent lineage"
			byID[id] = r
		}
	}
	for _, id := range all {
		if !visited[id] {
			walk(id, 0)
		}
	}

	return rows
}
func (m *Model) Rows(now time.Time) []Row {
	rows, _ := m.RowsVersion(now)
	return rows
}

// RowsVersion returns the projection version atomically with its rows. Time is
// deliberately separate: elapsed/activity displays can advance without data.
func (m *Model) RowsVersion(now time.Time) ([]Row, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.rows(now)
	for i := range rows {
		rows[i] = cloneRow(rows[i])
	}
	return rows, m.version
}
func (m *Model) Select(id session.ID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.version++
	for _, r := range m.rows(time.Now()) {
		if r.ID == id {
			m.selected = id
			return nil
		}
	}
	return fmt.Errorf("unknown session %q", id)
}
func (m *Model) Selected() session.ID { m.mu.Lock(); defer m.mu.Unlock(); return m.selected }
func (m *Model) Detail(id session.ID, now time.Time) (Detail, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows(now) {
		if r.ID == id {
			d := Detail{Row: cloneRow(r)}
			if p := m.sessions[id]; p != nil {
				items := p.recent
				if p.recentNext != 0 {
					items = slices.Concat(items[p.recentNext:], items[:p.recentNext])
				}
				var err error
				d.Recent, err = copyValue(items)
				if err != nil {
					return Detail{}, false
				}
				if len(d.Recent) > 0 {
					d.RecentAfter = d.Recent[0].Sequence - 1
				}
			}
			return d, true
		}
	}
	return Detail{}, false
}

func cloneRow(r Row) Row {
	if r.ProjectInstructions != nil {
		metadata := *r.ProjectInstructions
		r.ProjectInstructions = &metadata
	}
	r.Operations = append([]OperationRow(nil), r.Operations...)
	if r.Finish != nil {
		f := *r.Finish
		f.ChangedFiles = append([]string(nil), f.ChangedFiles...)
		f.Tests = append([]string(nil), f.Tests...)
		f.Blockers = append([]string(nil), f.Blockers...)
		r.Finish = &f
	}
	return r
}

func (m *Model) Version() uint64 { m.mu.Lock(); defer m.mu.Unlock(); return m.version }

func (m *Model) hasChildren(id session.ID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.sessions[id]; p != nil {
		for _, c := range p.children {
			if c.ok {
				return true
			}
		}
	}
	return false
}
