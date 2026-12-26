// Package analysis derives metadata/statistics from public canonical history.
// Reports contain no input/output bodies, tool arguments or credential fields.
package analysis

import (
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"slices"
	"sort"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type Selection struct {
	Provider, Model, Name, Effort string
	Revision                      uint64
	ContextWindow                 int64 `json:",omitzero"`
}
type Turn struct {
	ID            session.TurnID
	Number        int
	At            time.Time
	Selection     *Selection `json:",omitzero"`
	Usage         viewer.Usage
	ObservedModel string `json:",omitzero"`
}
type Counts struct {
	Calls, Completed, Failed, Canceled, Unresolved int
	Elapsed                                        viewer.Duration
	ElapsedPartial                                 bool
}
type Tool struct {
	Name string
	Counts
}
type NestedTool struct {
	Name  string
	Calls int
}
type Agent struct {
	Selection     *Selection `json:",omitzero"`
	ObservedModel string     `json:",omitzero"`
	ID            session.ID
	Observed      bool
	Runtime       viewer.Liveness
	ParentStatus  operation.Status
	Finish        string
	Usage         viewer.Usage
	Elapsed       viewer.Duration
	Operations    *int `json:",omitzero"`
}
type AgentCounts struct {
	Discovered, Observed, Success, Failed, Canceled, UnknownFinish int
}
type Event struct {
	At         time.Time
	Kind, Name string
	Question   string `json:"-"` // question heading for the expanded TUI timeline
}
type Errors struct {
	Provider, Tools, Children, Crashes int
	CrashesKnown                       bool
	Recent                             []Event
}
type Report struct {
	BundleScope         BundleScope `json:"-"`
	embedded            *TreeReport
	Ledger              *subagent.UsageReport    `json:"-"`
	Dashboard           *Dashboard               `json:"-"`
	Tree                *TreeReport              `json:",omitzero"`
	ContextMeasurements *ContextMeasurements     `json:",omitzero"`
	SubscriptionUsage   []SubscriptionWindow     `json:",omitzero"`
	Routing             []RoutingCount           `json:",omitzero"`
	Activities          []llm.ActivityRecord     `json:",omitzero"`
	Redactions          []RedactionTotals        `json:",omitzero"`
	Compactions         []llm.ConversationRecord `json:",omitzero"`
	RoleUsage           []RoleUsage              `json:",omitempty"`
	UsageRetryAt        time.Time                `json:",omitzero"`
	AverageInputTokens  float64
	InputTokenResponses int
	Pruning             Pruning
	LatestUsage         viewer.Usage
	Version             int
	Session             session.ID
	At, CreatedAt       time.Time
	Partial, Resync     bool
	Selection           *Selection `json:",omitzero"`
	Pending             *Selection `json:",omitzero"`
	ManagedPolicyMode   string     `json:"managedPolicyMode,omitzero"`
	ToolCapability      string     `json:",omitzero"`
	ToolBridgeEnabled   bool       `json:",omitzero"`
	ToolBridgeMode      string     `json:",omitzero"`
	ToolBridgeStatus    string     `json:",omitzero"` // live registration, not a permission grant
	Elapsed             viewer.Duration
	Usage               viewer.Usage
	Turns               []Turn
	Tools               Counts
	ByTool              []Tool
	NestedTools         []NestedTool `json:",omitzero"`
	Agents              []Agent
	AgentCounts         AgentCounts
	Context             []Turn
	ContextPackage      *contextengine.Diagnostics `json:",omitzero"`
	ContextWindow       int64                      `json:",omitzero"`
	Timeline            []Event
	Errors              Errors
}

type Pruning struct {
	Results, Epochs int
	Tokens          int64 // estimated net tokens removed, as recorded at each prune boundary
}

type RedactionTotals struct {
	Reason                  string
	Count                   int
	BeforeBytes, AfterBytes int64
}

// JSON duration values are nanoseconds. Explicit encoding keeps the projection
// independent of json/v2's deliberately unspecified default duration format.
func (r Report) MarshalJSON() ([]byte, error) {
	type plain Report
	return json.Marshal(plain(r), jsonv1.FormatDurationAsNano(true), json.Deterministic(true))
}

type call struct {
	target                         string
	sequence                       sessionstore.Sequence
	name                           string
	id                             string
	turn                           session.TurnID
	start, end                     time.Time
	endSequence                    sessionstore.Sequence
	waitingFor                     []operation.ID
	statusKnown, failed, childWait bool
}
type Accumulator struct {
	usagePositions      map[int]UsagePosition
	metrics             *sessionMetrics
	context             contextReplay
	activities          []llm.ActivityRecord
	subscriptionUsage   llm.SubscriptionObservations
	compactions         []llm.ConversationRecord
	inputTokens         int64
	inputTokenResponses int
	pruning             Pruning
	id                  session.ID
	created             time.Time
	usage               viewer.Usage
	latestUsage         viewer.Usage
	turns               []Turn
	turnIndex           map[session.TurnID]int
	continuations       map[session.TurnID]session.TurnID
	active, pending     *sessionstore.RuntimeSelection
	managedPolicyMode   string
	toolBridgeEnabled   bool
	toolBridgeMode      string
	calls               map[string]*call
	toolScopes          llm.ToolScopes
	nestedTools         map[string]int
	operations          map[operation.ID]operationSummary
	// The projected tree consumes latest checkpoints separately from historical
	// receipts. Only receipts supply the timestamps for tool-call timing.
	projected, childOnly bool
	treeReceipts         treeReceiptBatch
	lastChildTurn        session.TurnID
	lastChildModel       string
	routingInputs        routingCounts
	deliveredReports     map[operation.ID]bool
	events, errors       []Event
	providerErrors       int
	providerOK           []time.Time
	crashes              int
	partial              bool
	lastActivity         time.Time
	approvalStarts       map[string]time.Time
	approvalSpans        []workSpan
}

func New(id session.ID) *Accumulator {
	return &Accumulator{
		metrics: newSessionMetrics(id), context: newContextReplay(id), id: id, turnIndex: map[session.TurnID]int{},
		calls: map[string]*call{}, operations: map[operation.ID]operationSummary{},
		routingInputs: routingCounts{}, deliveredReports: map[operation.ID]bool{},
	}
}
func summarize(s *sessionstore.RuntimeSelection) *Selection {
	if s == nil {
		return nil
	}
	return &Selection{Provider: viewer.SafeText(s.Provider), Model: viewer.SafeText(s.Model), Name: viewer.SafeText(s.Name), Effort: string(s.Effort), Revision: s.Revision, ContextWindow: s.ContextWindow}
}
func (a *Accumulator) Created(at time.Time) { a.created = at; a.metrics.created = at }
func (a *Accumulator) Apply(item host.HistoryItem) {
	if item.RecordedAt.After(a.lastActivity) {
		a.lastActivity = item.RecordedAt
	}
	e := Event{At: item.RecordedAt}
	switch v := item.Data.(type) {
	case sessionstore.HostRecord:
		switch v.Kind {
		case sessionstore.HostActivity:
			if v.Activity != nil {
				index := len(a.activities)
				a.recordActivity(*v.Activity)
				if act := v.Activity; len(a.activities) > index && act.Usage != nil && (act.Kind == "claude_usage" || act.Kind == "provider_usage") {
					if a.usagePositions == nil {
						a.usagePositions = map[int]UsagePosition{}
					}
					pos := a.metrics.roles.activityPosition(*act)
					pos.Sequence = item.Sequence
					a.usagePositions[index] = pos
				}
				a.subscriptionUsage.Observe(*v.Activity, item.RecordedAt)
				e.Kind, e.Name = v.Activity.Kind, viewer.SafeText(v.Activity.ID)
				switch v.Activity.Kind {
				case "model_retry":
					a.providerErrors++
					a.addError(Event{At: item.RecordedAt, Kind: "provider retry", Name: viewer.SafeText(v.Activity.Reason)})
				case llm.ActivityModelFailure:
					a.providerErrors++
					a.addError(Event{At: item.RecordedAt, Kind: "provider", Name: viewer.SafeText(v.Activity.Reason)})
				}
			}
		case sessionstore.HostContext:
			if v.Context != nil && v.Context.Conversation != nil {
				c := *v.Context.Conversation
				if c.Phase == "compact" || c.Compacted || c.Interrupted || c.Error != "" {
					if c.Usage != nil {
						a.observeInputTokens(*c.Usage)
						viewer.AddUsage(&a.usage, *c.Usage)
					}
					if !a.childOnly {
						if a.projected {
							c.Usage = compactUsage(c.Usage)
						}
						a.compactions = append(a.compactions, c)
					}
					e.Kind = "historical Claude compaction"
				}
			}
			if !a.childOnly && v.Context != nil && v.Context.Kind == "prune" {
				a.pruning.Epochs++
				a.pruning.Results += len(v.Context.Projections)
				if v.Context.UnitID != "" {
					a.pruning.Results++
				}
				a.pruning.Tokens += v.Context.PrunedTokens
				e.Kind = "historical context prune"
			}
			if v.Context != nil && v.Context.Usage != nil {
				a.observeInputTokens(*v.Context.Usage)
				viewer.AddUsage(&a.usage, *v.Context.Usage)
				if !a.childOnly {
					a.latestUsage = viewer.Usage{}
					viewer.AddUsage(&a.latestUsage, *v.Context.Usage)
				}
				e.Kind = "historical context compaction"
			}
		case "configuration":
			if a.active == nil {
				a.active = sessionstore.SelectionFromConfiguration(v.Configuration)
			}
			if !a.childOnly {
				a.observeToolPolicy(v.Configuration)
			}
		case sessionstore.HostRuntimeSelection:
			if !a.childOnly {
				a.pending = a.keepSelection(v.Selection)
			}
			e.Kind = "model selection queued"
			if v.Selection != nil {
				e.Name = viewer.SafeText(v.Selection.Model)
			}
		case sessionstore.HostRuntimeApplied:
			a.active = a.keepSelection(v.Selection)
			if !a.childOnly && v.Selection != nil {
				if v.Selection.Binding != "" {
					a.observeToolPolicy([]byte(v.Selection.Binding))
				} else if v.Selection.Provider != "claude-code" {
					a.managedPolicyMode = ""
					a.toolBridgeEnabled = false
					a.toolBridgeMode = ""
				}
			}
			a.pending = nil
			e.Kind = "model selection applied"
			if v.Selection != nil {
				e.Name = viewer.SafeText(v.Selection.Model)
			}
		case sessionstore.HostApproval:
			if !a.childOnly {
				a.observeApproval(v, item.RecordedAt)
			}
			e.Kind = "approval requested"
			if v.Approval != nil && v.Approval.Decision != "" {
				e.Kind = "approval resolved"
			}
		case "finish":
			e.Kind = "canonical finish"
		}
	case sessionstore.Fork:
		a.active, a.pending = nil, nil
		a.managedPolicyMode = ""
		a.toolBridgeEnabled = false
		a.toolBridgeMode = ""
		e.Kind = "fork"
	case inbox.Input:
		a.observeRoutingInput(v)
		if v.Kind == inbox.InputExternal {
			e.Kind = "user input"
		} else if v.Kind == inbox.InputPeer {
			e.Kind = "peer input"
		} else if v.Kind == inbox.InputCrash {
			a.crashes++
			e.Kind = "canonical crash"
			a.addError(Event{At: item.RecordedAt, Kind: "crash", Name: "canonical crash record"})
		} else {
			e.Kind = "control"
			if control, err := v.DecodeControlMessage(); err == nil && control.Mode == inbox.UpdateSettings && a.active != nil {
				choice := *a.active
				choice.Effort = control.Parameters.(inbox.Settings).ReasoningEffort
				a.active = &choice
				e.Kind = "reasoning settings"
			}
			if !a.childOnly {
				if op, err := sessionstore.DecodeOperationIntent(v); err == nil {
					e.Kind, e.Name = "operation intent", viewer.SafeText(op.ToolName)
				}
			}
		}
	case session.Turn:
		if v.ToolContinuation != "" {
			if a.continuations == nil {
				a.continuations = make(map[session.TurnID]session.TurnID)
			}
			origin := v.ToolContinuation
			if previous := a.continuations[origin]; previous != "" {
				origin = previous
			}
			a.continuations[v.ID] = origin
		}
		if v.Type == session.TurnCompaction {
			e.Kind = "historical Unreal compaction"
		}
		known := a.active != nil && a.active.Revision == v.RuntimeRevision
		a.partial = a.partial || !known
		a.turnIndex[v.ID] = len(a.turns)
		if a.childOnly {
			a.lastChildTurn, a.lastChildModel = v.ID, ""
		} else {
			t := Turn{ID: v.ID, Number: len(a.turns) + 1, At: item.RecordedAt}
			if known {
				t.Selection = summarize(a.active)
			}
			a.turns = append(a.turns, t)
		}
	case sessionstore.ModelResponse:
		v.ObserveSubscriptionSuccess(&a.subscriptionUsage, a.active, item.RecordedAt)
		a.observeInputTokens(v.Response.Usage)
		viewer.AddUsage(&a.usage, v.Response.Usage)
		if !a.childOnly {
			a.latestUsage = viewer.Usage{}
			viewer.AddUsage(&a.latestUsage, v.Response.Usage)
		}
		if index, ok := a.turnIndex[v.TurnID]; !ok {
			a.partial = true
		} else if !a.childOnly {
			viewer.AddUsage(&a.turns[index].Usage, v.Response.Usage)
			a.turns[index].ObservedModel = viewer.SafeText(v.Response.Model)
		} else if v.TurnID == a.lastChildTurn {
			a.lastChildModel = viewer.SafeText(v.Response.Model)
		}
		e.Kind = "model response"
		if v.Response.Failure != nil {
			a.providerErrors++
			a.addError(Event{At: item.RecordedAt, Kind: "provider", Name: "canonical model failure"})
		} else {
			a.providerOK = append(a.providerOK, item.RecordedAt)
		}
		a.toolScopes.Observe(v.Response.Output)
		for _, out := range v.Response.Output {
			if a.toolScopes.Nested(out) {
				continue
			}
			if tc, ok := out.Data.(llm.ToolCall); ok {
				key := string(v.TurnID) + "\x00" + tc.CallID
				a.calls[key] = &call{target: targetKey(tc), sequence: item.Sequence, name: viewer.SafeText(tc.Name), id: tc.CallID, turn: v.TurnID, start: item.RecordedAt, childWait: toolWaitsForChildren(tc)}
				a.addEvent(Event{At: item.RecordedAt, Kind: "tool call", Name: viewer.SafeText(tc.Name)})
			}
			if a.childOnly {
				continue
			}
			for _, observation := range out.ToolObservations {
				if observation.Type == llm.ItemToolCall && observation.Tool != "" {
					if a.nestedTools == nil {
						a.nestedTools = make(map[string]int)
					}
					a.nestedTools[viewer.SafeText(observation.Tool)]++
				}
			}
		}
	case contextstate.Event:
		if !a.childOnly && v.Kind == contextstate.QuestionChanged && v.Version == contextstate.Version {
			var q contextstate.Question
			if json.Unmarshal(v.Data, &q) == nil {
				e.Kind, e.Name, e.Question = string(v.Kind), viewer.SafeText(string(q.Status)), q.FirstLine
			}
		}
	case sessionstore.ToolCallStatus:
		for _, op := range v.Operations {
			if op.ToolName == "SubagentStart" {
				a.observeRoutingReport(op)
			}
		}
		key := string(v.TurnID) + "\x00" + v.CallID
		if c := a.calls[key]; c != nil {
			c.statusKnown, c.failed = true, v.Status.Error != ""
			c.waitingFor = slices.Clone(v.Status.WaitingFor)
			if a.projected {
				a.stageTreeReceipt(c, item.Sequence, item.RecordedAt, v.Operations)
			} else {
				for _, op := range v.Operations {
					prior, exists := a.operations[op.ID]
					if !exists || prior.status != op.Status {
						a.addEvent(Event{At: item.RecordedAt, Kind: "operation " + string(op.Status), Name: viewer.SafeText(op.ToolName)})
					}
					a.operations[op.ID] = summarizeOperation(op)
				}
				if terminalCall(c, a.operationStatus) != "" {
					c.end = item.RecordedAt
				}
			}
		}
		e.Kind = "tool status"
	}
	if e.Kind != "" {
		a.addEvent(e)
	}
	a.metrics.apply(item, a.active)
	a.context.apply(item, a.active, a.metrics)
}

func (a *Accumulator) observeToolPolicy(configuration []byte) {
	a.managedPolicyMode = sessionstore.ManagedPolicyModeFromConfiguration(configuration)
	a.toolBridgeEnabled = sessionstore.ToolBridgeEnabledFromConfiguration(configuration)
	a.toolBridgeMode = sessionstore.ToolBridgeModeFromConfiguration(configuration)
}

func (a *Accumulator) observeInputTokens(usage llm.Usage) {
	if a.childOnly {
		return
	}
	if reported := llm.ReportedTokens(usage); reported.InputKnown {
		a.inputTokens += reported.Input
		a.inputTokenResponses++
	}
}
func (a *Accumulator) addEvent(e Event) {
	if a.childOnly || e.At.IsZero() {
		return
	}
	a.events = append(a.events, e)
}
func (a *Accumulator) addError(e Event) {
	a.errors = append(a.errors, e)
}
func terminalCall(c *call, statusOf func(operation.ID) operation.Status) string {
	if !c.statusKnown {
		return ""
	}
	if c.failed {
		return "failed"
	}
	return terminalWait(c.waitingFor, statusOf)
}

func terminalWait(waitingFor []operation.ID, statusOf func(operation.ID) operation.Status) string {
	status := "completed"
	for _, id := range waitingFor {
		switch statusOf(id) {
		case operation.StatusFailed:
			status = "failed"
		case operation.StatusCanceled:
			if status != "failed" {
				status = "canceled"
			}
		case operation.StatusCompleted:
		default:
			return ""
		}
	}
	return status
}
func count(c *Counts, status string, d viewer.Duration) {
	c.Calls++
	switch status {
	case "completed":
		c.Completed++
	case "failed":
		c.Failed++
	case "canceled":
		c.Canceled++
	default:
		c.Unresolved++
	}
	if d.Known {
		c.Elapsed.Known = true
		c.Elapsed.Value += d.Value
	} else {
		c.ElapsedPartial = true
	}
}

// ObserveOperation records only the fields used by analysis, not the checkpoint State.
func (a *Accumulator) ObserveOperation(op operation.Operation) {
	a.operations[op.ID] = summarizeOperation(op)
}

// ObserveOperationsFrom overlays operation summaries after a history replay.
// The caller may select only IDs whose source checkpoint is newer.
func (a *Accumulator) ObserveOperationsFrom(src *Accumulator, accept func(operation.ID) bool) {
	for id, op := range src.operations {
		if accept == nil || accept(id) {
			a.operations[id] = op
		}
	}
}

func (a *Accumulator) Snapshot(now time.Time, _ bool, resync bool, rows []viewer.Row, ops []operation.Operation) Report {
	for _, op := range ops {
		a.ObserveOperation(op)
	}
	return a.snapshot(now, resync, rows, nil)
}

func (a *Accumulator) snapshot(now time.Time, resync bool, rows []viewer.Row, operationCounts map[session.ID]int) Report {
	r := Report{LatestUsage: a.latestUsage, Version: 1, Session: a.id, At: now, CreatedAt: a.created, Partial: a.partial || resync, Resync: resync, Selection: summarize(a.active), Pending: summarize(a.pending), Usage: a.usage, Turns: append([]Turn(nil), a.turns...), Timeline: append([]Event(nil), a.events...), Errors: Errors{Provider: a.providerErrors, Crashes: a.crashes, Recent: append([]Event(nil), a.errors...)}}
	r.Activities = append([]llm.ActivityRecord(nil), a.activities...)
	r.SubscriptionUsage = SubscriptionWindows(a.subscriptionUsage, now)
	r.UsageRetryAt = a.metrics.waitRetryAt
	r.Redactions = redactionTotals(r.Activities)
	r.Compactions = append([]llm.ConversationRecord(nil), a.compactions...)
	r.Pruning, r.InputTokenResponses = a.pruning, a.inputTokenResponses
	if a.inputTokenResponses > 0 {
		r.AverageInputTokens = float64(a.inputTokens) / float64(a.inputTokenResponses)
	}
	r.ToolCapability = "unknown"
	if a.active != nil {
		for _, d := range provider.Defaults(nil) {
			if d.ID == a.active.Provider {
				r.ToolCapability = "text-only"
				if slices.Contains(d.Capabilities, "tools") {
					r.ToolCapability = "tools supported"
				}
			}
		}
	}
	r.ManagedPolicyMode = a.managedPolicyMode
	r.ToolBridgeEnabled = a.toolBridgeEnabled
	r.ToolBridgeMode = a.toolBridgeMode
	if r.ToolBridgeEnabled {
		r.ToolCapability = "Tools available"
		if r.ToolBridgeMode == "structured" {
			r.ToolCapability = "Unreal tools via structured actions"
		}
	}
	r.Usage.Partial = r.Usage.Partial || r.Partial
	r.Routing = a.routing().sorted()
	byTool := map[string]*Tool{}
	nativeTimes := map[string]viewer.Duration{}
	for _, activity := range a.activities {
		if activity.Kind != "native_bash" {
			continue
		}
		if _, exists := nativeTimes[activity.ID]; !exists {
			nativeTimes[activity.ID] = viewer.Duration{}
		}
		if !activity.StartedAt.IsZero() && !activity.EndedAt.IsZero() && !activity.EndedAt.Before(activity.StartedAt) {
			nativeTimes[activity.ID] = viewer.Duration{Known: true, Value: activity.EndedAt.Sub(activity.StartedAt)}
		}
	}
	for _, c := range a.calls {
		status := terminalCall(c, a.operationStatus)
		d, native := nativeTimes[c.id]
		if !native && !c.start.IsZero() && !c.end.IsZero() && !c.end.Before(c.start) {
			d = viewer.Duration{Known: true, Value: c.end.Sub(c.start)}
		}
		count(&r.Tools, status, d)
		if byTool[c.name] == nil {
			byTool[c.name] = &Tool{Name: c.name}
		}
		count(&byTool[c.name].Counts, status, d)
		if status == "failed" || status == "canceled" {
			r.Errors.Tools++
			r.Errors.Recent = append(r.Errors.Recent, Event{At: c.end, Kind: "tool", Name: c.name + " " + status})
		}
	}
	for _, t := range byTool {
		r.ByTool = append(r.ByTool, *t)
	}
	sort.Slice(r.ByTool, func(i, j int) bool { return r.ByTool[i].Name < r.ByTool[j].Name })
	for name, calls := range a.nestedTools {
		r.NestedTools = append(r.NestedTools, NestedTool{Name: name, Calls: calls})
	}
	sort.Slice(r.NestedTools, func(i, j int) bool { return r.NestedTools[i].Name < r.NestedTools[j].Name })
	for _, row := range rows {
		if row.ID == a.id {
			r.Elapsed = row.Elapsed
			r.Partial = r.Partial || row.More || row.NeedsResync
			r.Resync = r.Resync || row.NeedsResync
			r.Usage.Partial = r.Usage.Partial || r.Partial
			continue
		}
		if row.ParentID != a.id {
			continue
		}
		agent := Agent{ID: row.ID, Observed: row.Cursor > 0 && !row.NeedsResync && !row.More, Runtime: row.Runtime, ParentStatus: row.ParentOperationStatus, Elapsed: row.Elapsed, Usage: row.Usage, Selection: summarize(row.Selection), ObservedModel: viewer.SafeText(row.ObservedModel)}
		r.AgentCounts.Discovered++
		if agent.Observed {
			r.AgentCounts.Observed++
			count := len(row.Operations)
			if operationCounts != nil {
				count = operationCounts[row.ID]
			}
			agent.Operations = &count
		} else {
			agent.Usage = viewer.Usage{Partial: true}
		}
		if row.Finish != nil {
			agent.Finish = viewer.SafeText(row.Finish.Status)
			if !row.Finish.RecordedAt.IsZero() {
				r.Timeline = append(r.Timeline, Event{At: row.Finish.RecordedAt, Kind: "child finished", Name: viewer.SafeText(string(row.ID)) + " " + agent.Finish})
			}
		}
		switch {
		case agent.Finish == "success" || agent.Finish == "completed":
			r.AgentCounts.Success++
		case agent.Finish == "failure" || agent.Finish == "failed" || agent.ParentStatus == operation.StatusFailed:
			r.AgentCounts.Failed++
		case agent.ParentStatus == operation.StatusCanceled:
			r.AgentCounts.Canceled++
		default:
			r.AgentCounts.UnknownFinish++
		}
		if agent.Finish == "failure" || agent.ParentStatus == operation.StatusFailed {
			r.Errors.Children++
			at := time.Time{}
			if row.Finish != nil {
				at = row.Finish.RecordedAt
			}
			r.Errors.Recent = append(r.Errors.Recent, Event{At: at, Kind: "child failure", Name: viewer.SafeText(string(row.ID))})
		}
		r.Agents = append(r.Agents, agent)
	}
	if a.active != nil {
		r.ContextWindow = a.active.ContextWindow
	}
	for _, turn := range r.Turns {
		if turn.Usage.Known && !(turn.Usage.Input == 0 && slices.Contains(turn.Usage.Unknown, llm.UsageInput)) {
			r.Context = append(r.Context, turn)
		}
	}
	sort.SliceStable(r.Timeline, func(i, j int) bool { return r.Timeline[i].At.Before(r.Timeline[j].At) })
	// Calls are keyed by ID, so map iteration cannot define recency. Sort the
	// observed timestamps before bounding the recent view; retain exact counts.
	sort.Slice(r.Errors.Recent, func(i, j int) bool {
		x, y := r.Errors.Recent[i], r.Errors.Recent[j]
		if !x.At.Equal(y.At) {
			return x.At.Before(y.At)
		}
		if x.Kind != y.Kind {
			return x.Kind < y.Kind
		}
		return x.Name < y.Name
	})
	r.Errors.CrashesKnown = !r.Partial
	r.Usage.Partial = r.Usage.Partial || r.Partial
	return r
}

// DashboardReport enriches a single-Session snapshot with the terminal's
// series and phase intervals.
func (a *Accumulator) DashboardReport(r *Report, rows []viewer.Row) {
	r.Dashboard = a.dashboard(r, nil, rows)
	// Embedded terminals have no subtree reader. Label this projection partial
	// when there are children, instead of inventing their runtime histories.
	if r.Tree == nil {
		tree := &Tree{nodes: []*TreeNode{{acc: a, observed: !r.Partial}}}
		t := &TreeReport{Partial: r.Partial || len(rows) > 1, Sessions: []SessionMetric{{ID: a.id, Layer: a.sessionRole(), Observed: !r.Partial}}}
		t.Work = projectWork(tree, t)
		t.Orchestration = tree.accounting(t, nil)
		r.embedded = t
	}
}
func (r Report) orchestrationTree() *TreeReport {
	if r.Tree != nil {
		return r.Tree
	}
	return r.embedded
}
