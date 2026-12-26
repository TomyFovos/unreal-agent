package subagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/projectinstructions"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/machinecheck"
	"github.com/unreallabsai/unreal-agent/harness/usage"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type Config struct {
	continuation      *inbox.Input
	Owner             *host.Session
	TreeRoot          session.ID
	MaxActiveChildren int
	Directory         string
	Binary            string
	Arguments         []string
	ContextFile       *contextengine.ConfigFile
	Environment       []string
	Templates         map[string]Template
	Child             *ChildConfig
	SendParent        Sender
	ValidateTemplate  func(Template, Template) error
	ResolveRuntime    RuntimeResolver
	Purposes          PurposeSource
	DescribeProviders func() string
}
type job struct {
	continuation *inbox.Input
	ctx          context.Context
	operation    operation.Operation
	done         chan struct{}
	cancel       chan struct{}
	once         sync.Once
	connection   *processChannel
	approvals    []Approval // the child's requests waiting for this parent
}
type Manager struct {
	ctx              context.Context
	cancel           context.CancelFunc
	config           Config
	mu               sync.Mutex
	jobs             map[operation.ID]*job
	canceled         map[operation.ID]bool
	changed          chan struct{}
	updates          chan operation.Operation
	closed           bool
	recovering       map[operation.ID]bool
	restartEnds      map[operation.ID]*sessionstore.EndRecord
	resumeQueueOwner map[operation.ID]bool
	workers          sync.WaitGroup
	usage            *UsageReader
	limit            activeChildLimit
}

func NewManager(ctx context.Context, c Config) (*Manager, error) {
	if c.Owner == nil {
		return nil, fmt.Errorf("subagent owner is required")
	}
	if len(c.Templates) > 0 && (!filepath.IsAbs(c.Binary) || !filepath.IsAbs(c.Directory)) {
		return nil, fmt.Errorf("absolute child binary and store directory are required")
	}
	data, err := json.Marshal(c.Templates)
	if err != nil {
		return nil, err
	}
	c.Templates = nil
	if err = json.Unmarshal(data, &c.Templates); err != nil {
		return nil, err
	}
	c.Arguments = append([]string(nil), c.Arguments...)
	c.Environment = append([]string(nil), c.Environment...)
	if c.Child != nil {
		raw, _ := json.Marshal(c.Child)
		var copy ChildConfig
		_ = json.Unmarshal(raw, &copy)
		c.Child = &copy
	}
	if c.Directory == "" && c.Child != nil {
		c.Directory = c.Child.SessionDirectory
	}
	var reader *UsageReader
	if c.Directory != "" {
		reader, err = OpenUsageReader(c.Directory)
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Manager{ctx: ctx, cancel: cancel, config: c, jobs: map[operation.ID]*job{}, canceled: map[operation.ID]bool{}, recovering: map[operation.ID]bool{}, restartEnds: map[operation.ID]*sessionstore.EndRecord{}, resumeQueueOwner: map[operation.ID]bool{}, changed: make(chan struct{}), updates: make(chan operation.Operation), usage: reader, limit: activeChildLimit{current: c.MaxActiveChildren}}, nil
}
func (m *Manager) RemoteJobPlanType() operation.RemoteJobPlanType       { return PlanType }
func (m *Manager) RemoteJobPlanVersion() operation.RemoteJobPlanVersion { return PlanVersion }
func (m *Manager) RemoteJobUpdates() <-chan operation.Operation         { return m.updates }

// InterruptedInput is owner composition for Coordinator restoration, not an
// asynchronous submission from the old child transport. The operation is
// canceled without respawning, and this ended message wakes its parent.
func (m *Manager) InterruptedInput(op operation.Operation) (*inbox.Input, error) {
	if op.Type != operation.TypeRemoteJob {
		return nil, nil
	}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return nil, nil // unknown envelopes keep the existing cancellation path
	}
	if state.Plan.Type != PlanType {
		return nil, nil
	}
	p, err := DecodePlan(op)
	if err != nil {
		return nil, nil // a notification must not add a restoration barrier
	}
	if p.Action != "start" && p.Action != "continue" {
		return nil, nil
	}
	sender := p.ChildID
	if sender == "" {
		sender = ChildID(p.ParentID, op.ID)
	}
	id := p.ChildHandle(op.ID)
	text := fmt.Sprintf("Child %s stopped because Unreal Agent restarted. Its partial report: subagent show %s. Start it again if the work is still needed.", id, id)
	m.mu.Lock()
	end := m.restartEnds[op.ID]
	m.mu.Unlock()
	if end != nil {
		text += fmt.Sprintf(" ended_by=%s ended_at=%s", end.EndedBy, end.EndedAt.UTC().Format(time.RFC3339Nano))
	}
	peer := inbox.PeerMessage{Version: 1, Sender: string(sender), Target: string(p.ParentID), Handle: string(id), Kind: "ended", Text: text}
	if p.Action == "continue" {
		peer.Attempt, peer.Rework = string(op.ID), p.Rework
		peer.Text += fmt.Sprintf(" (rework %d)", p.Rework)
	}
	payload, err := json.Marshal(peer)
	if err != nil {
		return nil, err
	}
	return &inbox.Input{ID: inbox.ID("restarted:" + string(op.ID)), Kind: inbox.InputPeer, Payload: payload}, nil
}
func (m *Manager) AddRemoteJob(op operation.Operation) error {
	return m.AddRemoteJobWithContext(m.ctx, op)
}
func (m *Manager) AddRemoteJobWithContext(ctx context.Context, op operation.Operation) error {
	plan, err := DecodePlan(op)
	if err != nil {
		return err
	}
	if plan.ParentID != m.config.Owner.ID {
		return fmt.Errorf("subagent plan belongs to another parent")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return host.ErrStopped
	}
	if _, ok := m.jobs[op.ID]; ok {
		return nil
	}
	j := &job{ctx: ctx, operation: op, cancel: make(chan struct{}), done: make(chan struct{})}
	if m.canceled[op.ID] || op.Status == operation.StatusCanceling {
		j.once.Do(func() { close(j.cancel) })
	}
	m.jobs[op.ID] = j
	m.notify()
	m.workers.Go(func() { m.run(j, plan) })
	return nil
}
func (m *Manager) notify() { close(m.changed); m.changed = make(chan struct{}) }
func (m *Manager) CancelRemoteJob(id operation.ID, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.canceled[id] = true
	if j := m.jobs[id]; j != nil {
		j.once.Do(func() { close(j.cancel) })
	}
	return nil
}

// Close self-cancels and drains children. It never waits on the owning Session.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.workers.Wait()
		return nil
	}
	m.closed = true
	m.cancel()
	m.notify()
	m.mu.Unlock()
	m.workers.Wait()
	return nil
}
func (m *Manager) emit(op operation.Operation) {
	select {
	case m.updates <- op:
	case <-m.ctx.Done():
	}
}
func (m *Manager) run(j *job, p Plan) {
	defer func() { close(j.done); m.mu.Lock(); m.notify(); m.mu.Unlock() }()
	ctx, cancel := context.WithCancel(j.ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	defer cancel()
	go func() {
		select {
		case <-j.cancel:
			cancel()
		case <-ctx.Done():
		}
	}()
	op := j.operation
	state, _ := operation.DecodeRemoteJobState(op)
	status := operation.StatusCompleted
	var err error
	select {
	case <-j.cancel:
		status = operation.StatusCanceled
	default:
		switch p.Action {
		case "start", "continue":
			if p.Action == "continue" {
				start, e := m.ownedChild(p.Handle)
				if e != nil {
					err = e
					break
				}
				// Keep this attempt's intent separate from the original task.
				p.Configuration, p.Template, p.Brief = start.Configuration, start.Template, start.Brief
				p.RuntimeBound, p.RuntimeOverride = start.RuntimeBound, start.RuntimeOverride
				instruction := p.Text
				p.Text = start.Text
				data, _ := json.Marshal(inbox.PeerMessage{Version: 1, Sender: string(p.ParentID), Target: string(p.ChildID), Handle: string(p.Handle), Kind: "message", Text: instruction, Rework: p.Rework})
				j.continuation = &inbox.Input{ID: inbox.ID("continue:" + string(op.ID)), Kind: inbox.InputPeer, Payload: data}
			}
			m.mu.Lock()
			recovering := m.recovering[j.operation.ID]
			m.mu.Unlock()
			if recovering {
				status, err = m.watchRecovered(ctx, j, p, &state)
			} else {
				status, err = m.spawn(ctx, j, p, &state)
			}
		case "providers":
			if m.config.DescribeProviders == nil {
				err = &RuntimeError{Code: "providers_unavailable"}
				break
			}
			state.TerminalResult = m.config.DescribeProviders()
		case "purposes":
			state.TerminalResult, err = m.config.Purposes.InspectPurposes(ctx, p.ParentID, m.config.Templates, p.InspectAll, p.PlannedCount)
		case "list", "show", "wait":
			state.TerminalResult, err = m.inspectChildren(ctx, p)
		case "send":
			var connection *processChannel
			connection, err = m.connection(ctx, p.Handle)
			if err == nil {
				target := ChildID(p.ParentID, p.Handle)
				payload, _ := json.Marshal(inbox.PeerMessage{Version: 1, Sender: string(p.ParentID), Target: string(target), Handle: string(p.Handle), Kind: "message", Text: p.Text})
				_, err = connection.send(ctx, inbox.Input{ID: inbox.ID("send:" + string(op.ID)), Kind: inbox.InputPeer, Payload: payload})
				if err != nil && ctx.Err() == nil {
					select {
					case <-connection.done:
						err = childEnded{p.Handle, m.closedChildStatus(ctx, p.Handle)}
					case <-connection.ctx.Done():
						err = childEnded{p.Handle, m.closedChildStatus(ctx, p.Handle)}
					default:
					}
				}
			}
			var ended childEnded
			if errors.As(err, &ended) {
				state.TerminalResult, err = ended.Error(), nil
			}
		case "approve":
			err = m.approve(ctx, p)
			if err == nil {
				state.TerminalResult = "Denied the child's request " + p.Request
				if p.Allow {
					state.TerminalResult = "Allowed the child's request " + p.Request
				}
			}
		case "review":
			_, err = m.config.Owner.RecordChildReview(ctx, m.config.Owner.Generation, sessionstore.ChildReview{InputID: inbox.ID("review:" + string(op.ID)), Handle: string(p.Handle), ChildID: string(ChildID(p.ParentID, p.Handle)), Decision: p.Review, Reason: p.Text})
			if err == nil {
				state.TerminalResult = "Recorded " + p.Review + " review for " + string(p.Handle)
			}
		case "cancel":
			_, err = m.ownedChild(p.Handle)
			if err == nil {
				_, err = m.config.Owner.CancelChildOperation(ctx, m.config.Owner.Generation, inbox.ID("cancel-request:"+string(op.ID)), p.Handle)
			}
		case "parent":
			if m.config.Child == nil || m.config.SendParent == nil {
				err = fmt.Errorf("parent channel unavailable")
			} else {
				c := m.config.Child
				kind := "message"
				var result ParentMessageReceipt
				if p.Progress {
					kind = "progress"
				} else {
					result = c.routeQuestion(p.Text)
				}
				if result.Answer == "" {
					payload, _ := json.Marshal(inbox.PeerMessage{Version: 1, Sender: string(c.ChildID), Target: string(c.ParentID), Handle: string(c.OperationID), Kind: kind, Text: p.Text, RuleID: result.RuleID})
					_, err = m.config.SendParent(ctx, inbox.Input{ID: inbox.ID("send:" + string(op.ID)), Kind: inbox.InputPeer, Payload: payload})
				} else {
					state.Handle, _ = json.Marshal(result)
				}
			}
		case "finish":
			err = m.config.Owner.CommitFinish(ctx, op.ID, *p.Result)
		}
	}
	select {
	case <-j.cancel:
		status = operation.StatusCanceled
	default:
	}
	if ctx.Err() != nil {
		if (p.Action == "start" || p.Action == "continue") && m.ctx.Err() != nil && !m.wasCanceled(j) {
			var h Handle
			if json.Unmarshal(state.Handle, &h) == nil && h.QueuedAhead != nil && !h.Started {
				return
			}
			if m.usage != nil && m.usage.hasQueuedDescendant(context.WithoutCancel(ctx), p.ChildID) {
				return
			}
		}
		status = operation.StatusCanceled
	}
	if err != nil && status != operation.StatusCanceled {
		status = operation.StatusFailed
		// The reason reaches the parent's model and the subagent command;
		// without it neither can tell what to fix.
		state.TerminalError = "subagent " + p.Action + " failed: " + clipError(err.Error())
		if errors.As(err, new(childStopped)) {
			state.TerminalError = "the child stopped with an error: " + clipError(err.Error())
		}
		if denial := permission.Failure(err); denial != nil {
			op.Denial = denial
			state.TerminalError = denial.Error()
		}
	} else if status == operation.StatusFailed && state.TerminalError == "" {
		state.TerminalError = "Child reported failed completion"
	} else if status == operation.StatusCompleted {
		if state.TerminalResult == "" {
			state.TerminalResult = "Subagent " + p.Action + " acknowledged"
		}
	}
	if status == operation.StatusCanceled {
		state.TerminalResult = ""
		state.TerminalError = ""
	}
	// A child that finished cleanly is checked before its end reaches the
	// parent, so a pass can travel as one line instead of a turn of its own.
	if (p.Action == "start" || p.Action == "continue") && err == nil && status == operation.StatusCompleted {
		m.checkFinishedChild(ctx, j, p, &state)
		select {
		case <-j.cancel:
			status = operation.StatusCanceled
			state.TerminalResult = ""
			state.TerminalError = ""
		default:
		}
	}
	step, updateErr := operation.UpdateRemoteJob(op, state, status)
	if updateErr == nil {
		m.emit(*step.Operation)
	}
}

// CompletedInput is called by the owning Coordinator at a model read boundary.
// Its terminal Operation is already canonical. Publishing the notice in that
// event boundary prevents one-shot completion from racing a background sender.
func (m *Manager) CompletedInput(op operation.Operation) (*inbox.Input, error) {
	if op.Type != operation.TypeRemoteJob || op.Status != operation.StatusCompleted && op.Status != operation.StatusFailed && op.Status != operation.StatusCanceled {
		return nil, nil
	}
	p, err := DecodePlan(op)
	if err != nil || p.Action != "start" && p.Action != "continue" {
		return nil, nil
	}
	if m.parentSaw(op.ID) {
		return nil, nil
	}
	m.mu.Lock()
	end := m.restartEnds[op.ID]
	m.mu.Unlock()
	if end != nil {
		return m.InterruptedInput(op)
	}
	handle, _ := DecodeHandle(op)
	if !p.Notify && handle.QueuedAhead == nil {
		return nil, nil
	}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return nil, err
	}
	sender := p.ChildID
	if sender == "" {
		sender = ChildID(p.ParentID, op.ID)
	}
	id := p.ChildHandle(op.ID)
	peer := inbox.PeerMessage{Version: 1, Sender: string(sender), Target: string(p.ParentID), Handle: string(id), Kind: "ended",
		Text: endedText(id, op.Status, handle.Finish, state.TerminalError) + machineCheckText(handle, id), ReportIncluded: handle.Finish != nil, ReportLocator: handle.FinishLocator}
	// A pass carries one line instead of the report: there is nothing for the
	// parent to decide, and the full report stays one command away.
	if handle.Check != nil && handle.Check.Passed {
		peer.Text, peer.AutoAccepted, peer.ReportIncluded = acceptedText(id, handle), true, false
	}
	if p.Action == "continue" {
		peer.Attempt, peer.Rework = string(op.ID), p.Rework
		first, rest, more := strings.Cut(peer.Text, "\n")
		peer.Text = fmt.Sprintf("%s (rework %d)", first, p.Rework)
		if more {
			peer.Text += "\n" + rest
		}
	}
	payload, err := json.Marshal(peer)
	if err != nil {
		return nil, err
	}
	return &inbox.Input{ID: inbox.ID("ended:" + string(op.ID)), Kind: inbox.InputPeer, Payload: payload}, nil
}

func endedText(id operation.ID, status operation.Status, finish *sessionstore.FinishRecord, failure string) string {
	text := "Child " + string(id) + " ended: " + string(status)
	if finish != nil {
		r := finish.Result
		if r.Status != string(status) {
			text += "\nResult: " + r.Status
		}
		text += "\nSummary: " + r.Summary
		if len(r.ChangedFiles) > 0 {
			text += "\nChanged files: " + strings.Join(r.ChangedFiles, ", ")
		}
		if len(r.Tests) > 0 {
			text += "\nTests: " + strings.Join(r.Tests, "; ")
		}
		if len(r.Blockers) > 0 {
			text += "\nBlockers: " + strings.Join(r.Blockers, "; ")
		}
	} else if failure != "" {
		text += "\nError: " + failure
	}
	return text
}
func (m *Manager) ownedChild(id operation.ID) (Plan, error) {
	if op, ok := m.config.Owner.Operation(id); ok {
		p, err := DecodePlan(op)
		if err != nil || p.Action != "start" || p.ParentID != m.config.Owner.ID {
			return Plan{}, fmt.Errorf("child ownership mismatch")
		}
		return p, nil
	}
	return Plan{}, fmt.Errorf("child operation not owned")
}

// approve answers a request the child still waits on (U17).
func (m *Manager) approve(ctx context.Context, p Plan) error {
	connection, err := m.connection(ctx, p.Handle)
	if err != nil {
		return err
	}
	attempt, _ := m.config.Owner.ChildAttempt(p.Handle)
	m.mu.Lock()
	waiting := false
	if j := m.jobs[attempt]; j != nil {
		for _, a := range j.approvals {
			waiting = waiting || a.ID == p.Request
		}
	}
	m.mu.Unlock()
	if !waiting {
		return fmt.Errorf("the child is not waiting for request %q", p.Request)
	}
	f := connection.endpoint.envelope("decide")
	f.Approval = &Approval{ID: p.Request, Allow: p.Allow}
	return connection.write(ctx, f)
}

func (m *Manager) connection(ctx context.Context, id operation.ID) (*processChannel, error) {
	if _, err := m.ownedChild(id); err != nil {
		return nil, err
	}
	attempt, _ := m.config.Owner.ChildAttempt(id)
	if op, ok := m.config.Owner.Operation(attempt); ok && terminalStatus(op.Status) {
		return nil, childEnded{id, op.Status}
	}
	for {
		m.mu.Lock()
		j := m.jobs[attempt]
		changed := m.changed
		var p *processChannel
		if j != nil {
			p = j.connection
		}
		closed := m.closed
		m.mu.Unlock()
		if p != nil {
			select {
			case <-p.done:
				return nil, childEnded{id, m.closedChildStatus(ctx, id)}
			default:
			}
			return p, nil
		}
		if closed {
			return nil, host.ErrStopped
		}
		if j != nil {
			select {
			case <-j.done:
				return nil, childEnded{id, m.closedChildStatus(ctx, id)}
			case <-j.cancel:
				return nil, childEnded{id, operation.StatusCanceled}
			default:
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}
func (m *Manager) spawn(ctx context.Context, j *job, p Plan, state *operation.RemoteJobState) (status operation.Status, resultErr error) {
	id := p.ChildHandle(j.operation.ID)
	allowed, ok := m.config.Templates[p.Template]
	actual, _ := json.Marshal(p.Configuration)
	expected, _ := json.Marshal(allowed)
	if !ok {
		return operation.StatusFailed, fmt.Errorf("child template changed")
	}
	if p.RuntimeOverride != nil {
		if p.RuntimeBound && m.config.ValidateTemplate != nil {
			selection := sessionstore.SelectionFromConfiguration(p.Configuration.Runtime)
			override := p.RuntimeOverride
			if selection == nil || override.Provider != "" && selection.Provider != override.Provider ||
				override.Model != "" && selection.Model != override.Model ||
				override.Effort != "" && selection.Effort != override.Effort.Normalize() {
				return operation.StatusFailed, fmt.Errorf("child template changed")
			}
			if err := m.config.ValidateTemplate(allowed, *p.Configuration); err != nil {
				return operation.StatusFailed, err
			}
			allowed = *p.Configuration
		} else {
			var err error
			allowed, err = overrideRuntime(allowed, *p.RuntimeOverride)
			if err != nil {
				return operation.StatusFailed, err
			}
			expected, _ = json.Marshal(allowed)
			if !sameJSON(actual, expected) {
				return operation.StatusFailed, fmt.Errorf("child template changed")
			}
		}
	} else if p.RuntimeBound && m.config.ValidateTemplate != nil {
		if err := m.config.ValidateTemplate(allowed, *p.Configuration); err != nil {
			return operation.StatusFailed, err
		}
		allowed = *p.Configuration
	} else if !sameJSON(actual, expected) {
		return operation.StatusFailed, fmt.Errorf("child template changed")
	}
	m.mu.Lock()
	resumeQueue := m.resumeQueueOwner[j.operation.ID]
	m.mu.Unlock()
	snapshot, err := projectinstructions.Discover(allowed.Workspace)
	if err != nil {
		return operation.StatusFailed, err
	}
	child := ChildConfig{MutationStateDirectory: allowed.MutationStateDirectory, ProjectInstructions: &snapshot, Version: 1, ParentID: p.ParentID, Template: p.Template, Layer: allowed.Layer, ChildID: p.ChildID, OperationID: id, SessionDirectory: m.config.Directory, Workspace: allowed.Workspace, Runtime: allowed.Runtime, Policy: allowed.Policy, Baseline: allowed.Baseline, Subagents: allowed.Subagents, ReadyID: inbox.ID("ready:" + string(id)), Task: p.Text}
	child.PurposeID, child.PurposeRevision = allowed.PurposeID, allowed.PurposeRevision
	if child.Layer == "" {
		parentLayer := "main"
		if parent := m.config.Child; parent != nil {
			parentLayer = parent.Layer
			if parentLayer == "" {
				parentLayer = RoleGroup(parent.Template)
			}
		}
		child.Layer = ResolveLayer(p.Template, parentLayer)
	}
	role := child.Layer
	if s := sessionstore.SelectionFromConfiguration(allowed.Runtime); s != nil && s.Provider == "claude-code" {
		child.TextOnly = !sessionstore.ToolBridgeEnabledFromConfiguration(child.Runtime)
		child.ProviderProcess = true
	}
	// With permission modes the child follows this Session's mode (D1, U17),
	// so its start holds the operator maximum (permission.Request.Orchestration),
	// which bounds the child process and its template.
	policy := permission.FromContext(ctx)
	if err := policy.CheckProcess(); err != nil {
		return operation.StatusFailed, err
	}
	control := permission.ControllerFromContext(ctx)
	var mode permission.Mode
	if control != nil {
		mode = control.Snapshot().Mode
	}
	brief := newBrief(child, p.Brief, child.Workspace, childTMPDIR(m.config.Environment), mode)
	child.Brief = &brief
	if prior, err := DecodeHandle(j.operation); err == nil && prior.Brief != nil {
		child.Brief = prior.Brief
	}
	if err := child.Validate(); err != nil {
		return operation.StatusFailed, err
	}
	for _, name := range child.Policy.Tools {
		if err := policy.CheckTool(name); err != nil {
			return operation.StatusFailed, err
		}
	}
	handle, err := DecodeHandle(j.operation)
	previous := err == nil
	if !previous {
		handle = Handle{Version: 1, ParentID: p.ParentID, ChildID: p.ChildID, OperationID: id, Brief: child.Brief}
	}
	if handle.UsageAtStart == nil {
		handle.UsageAtStart = m.startUsage(ctx)
	}
	collect := func(requireTerminal bool) (bool, error) {
		view, err := ReadChild(ctx, m.config.Directory, p.ChildID, 0, 1)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// Host creates the header (and optional instruction binding) before
		// configure commits lineage. A crash between these writes leaves a
		// legitimate, uninitialized child. Only that exact prefix may proceed
		// to Host.Open, which acquires the process-shared writer gate first.
		if view.Configuration == nil && view.Finish == nil && len(view.View.Operations) == 0 && !view.View.History.More {
			initializing := len(view.View.History.Items) == 0
			if len(view.View.History.Items) == 1 && child.ProjectInstructions != nil {
				if record, ok := view.View.History.Items[0].Data.(host.ProjectInstructionRecord); ok {
					got, _ := json.Marshal(record.ProjectInstructions)
					want, _ := json.Marshal(child.ProjectInstructions.Metadata())
					initializing = sameJSON(got, want)
				}
			}
			if initializing {
				return false, nil
			}
		}
		if view.Configuration == nil || view.Configuration.ParentID != p.ParentID || view.Configuration.OperationID != id {
			return false, fmt.Errorf("child canonical lineage mismatch")
		}
		// Older children have no template metadata. Keep their immutable
		// creation identity when resuming them; new children share cache keys.
		if view.Configuration.Template == "" {
			child.Template = ""
		}
		if view.Configuration.Layer == "" {
			child.Layer = ""
		}
		// Preserve the original permission/environment snapshot for this ID.
		child.Brief = view.Configuration.Brief
		handle.Brief = child.Brief
		if resumeQueue || p.Action == "continue" {
			child.ProjectInstructions = view.Configuration.ProjectInstructions
		}
		// Config bytes bind provider/profile/workspace/policy across restarts.
		got, _ := json.Marshal(view.Configuration)
		want, _ := json.Marshal(child)
		if !sameJSON(got, want) {
			return false, fmt.Errorf("child canonical configuration mismatch")
		}
		if view.Finish == nil || view.Finish.Rework != p.Rework {
			return false, nil
		}
		if requireTerminal {
			// A live channel's finish notification is not execution authority.
			// Only a fully drained canonical child may be torn down early;
			// active/uncertain child work remains owned by its existing runtime.
			for _, op := range view.View.Operations {
				if op.Status != operation.StatusCompleted && op.Status != operation.StatusFailed && op.Status != operation.StatusCanceled {
					return false, nil
				}
			}
		}
		handle.Finish = view.Finish
		handle.FinishLocator = view.FinishLocator
		handle.Approvals = nil
		state.Handle, _ = json.Marshal(handle)
		state.TerminalResult = view.Finish.Result.Summary
		return true, nil
	}
	if done, err := collect(false); done || err != nil {
		return finishStatus(handle), err
	}
	started := llm.ActivityRecord{Kind: "child_start", ID: string(j.operation.ID), StartedAt: time.Now().UTC(), Template: p.Template, Layer: RoleGroup(p.Template)}
	if child.Layer != "" {
		started.Layer = child.Layer
	}
	if selection := sessionstore.SelectionFromConfiguration(child.Runtime); selection != nil {
		started.Provider, started.Model, started.Effort = selection.Provider, selection.Model, string(selection.Effort)
	}
	// The enclosing Session already reserved this slot before shutdown.
	if !resumeQueue {
		if err := m.admitChild(ctx, j, p, started, &handle, state); err != nil {
			return operation.StatusFailed, err
		}
	}
	// Record the work root once, after the queue admitted this child and
	// before its process starts: a child that waited must not count what
	// another child changed while it waited. A resumed or started child
	// keeps the state it began from; it is never retaken.
	if p.Brief.MachineCheck.Set() && handle.CheckStart == nil && (!previous || !handle.Started) {
		snapshot := machinecheck.Snapshot(ctx, child.Workspace)
		handle.CheckStart = &snapshot
	}
	handle.Started = true
	m.publishStart(j, handle, state)
	select {
	case <-j.cancel:
		return operation.StatusCanceled, nil
	case <-ctx.Done():
		return operation.StatusCanceled, context.Cause(ctx)
	default:
	}
	// The parent may have changed modes while this start was queued.
	if control != nil {
		mode = control.Snapshot().Mode
	}
	config := m.config
	config.continuation = j.continuation
	config.TreeRoot = m.treeRoot(ctx)
	config.MaxActiveChildren = m.maxActiveChildren()
	channel := startProcess(ctx, config, child, mode, role)
	m.mu.Lock()
	j.connection = channel
	j.approvals = nil
	m.notify()
	m.mu.Unlock()
	defer func() {
		channel.cancel()
		<-channel.done
		if m.ctx.Err() != nil && !m.wasCanceled(j) {
			resultErr = errors.Join(resultErr, host.ReconcileStoppedSession(context.WithoutCancel(ctx), m.config.Directory, p.ChildID, m.retainQueuedWork))
		} else {
			resultErr = errors.Join(resultErr, host.ReconcileStoppedSession(context.WithoutCancel(ctx), m.config.Directory, p.ChildID))
		}
	}()
	if control != nil {
		m.workers.Go(func() { followMode(ctx, channel, control, mode) })
	}
	usageTick := time.NewTicker(500 * time.Millisecond)
	defer usageTick.Stop()
	defer m.checkChildUsage(ctx, p, id, nil)
	var canceled bool
	var timer <-chan time.Time
	cancellation := j.cancel
	for {
		select {
		case <-ctx.Done():
			channel.cancel()
			return operation.StatusCanceled, context.Cause(ctx)
		case <-cancellation:
			canceled = true
			cancellation = nil
			timer = time.After(2 * time.Second)
			m.workers.Go(func() {
				ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
				defer cancel()
				data, _ := json.Marshal(inbox.ControlMessage{Mode: inbox.StopHard, Reason: "parent canceled child"})
				_, _ = channel.send(ctx, inbox.Input{ID: inbox.ID("stop:" + string(j.operation.ID)), Kind: inbox.InputControl, Payload: data})
			})
		case <-usageTick.C:
			m.checkChildUsage(ctx, p, id, channel)
		case <-timer:
			channel.cancel()
			timer = nil
		case event := <-channel.approvals:
			m.mu.Lock()
			j.approvals = slices.DeleteFunc(j.approvals, func(a Approval) bool { return a.ID == event.approval.ID })
			if !event.done {
				j.approvals = append(j.approvals, event.approval)
			}
			handle.Approvals = slices.Clone(j.approvals)
			m.notify()
			m.mu.Unlock()
			state.Handle, _ = json.Marshal(handle)
			update, _ := operation.UpdateRemoteJob(j.operation, *state, operation.StatusAwaiting)
			m.emit(*update.Operation)
			if !event.done {
				m.workers.Go(func() { m.askParent(ctx, j, child, channel, event.approval) })
			}
		case <-channel.finishHint:
			if !canceled {
				if done, err := collect(true); done || err != nil {
					// spawn's defer cancels and joins this exact child channel
					// before run can publish a terminal parent Operation.
					return finishStatus(handle), err
				}
			}
		case <-channel.done:
			if canceled {
				// A Finish can commit while the cancellation is in flight.
				// The cancel outcome and the report are independent facts.
				_, _ = collect(false)
				return operation.StatusCanceled, nil
			}
			if done, err := collect(false); done || err != nil {
				return finishStatus(handle), err
			}
			err := channel.err
			if err == nil {
				err = fmt.Errorf("child exited without canonical Finish")
			}
			select {
			case <-channel.connected:
				err = childStopped{err}
			default:
			}
			return operation.StatusFailed, err
		}
	}
}

// childStopped is a child that started and then ended with an error, which
// "start failed" would misreport.
type childStopped struct{ err error }

func (e childStopped) Error() string { return e.err.Error() }
func (e childStopped) Unwrap() error { return e.err }

// followMode keeps a live child in this Session's permission mode.
func followMode(ctx context.Context, channel *processChannel, control *permission.Controller, sent permission.Mode) {
	for {
		snapshot, changed := control.Watch()
		if !snapshot.Stopped && snapshot.Mode != sent {
			f := channel.endpoint.envelope("mode")
			f.Mode = snapshot.Mode
			if channel.write(ctx, f) != nil {
				return
			}
			sent = snapshot.Mode
		}
		select {
		case <-ctx.Done():
			return
		case <-channel.done:
			return
		case <-changed:
		}
	}
}

// askParent wakes this Session's model with a child's request (U17). It is
// a peer message: provenance for the model, not an instruction. A model call
// in flight may answer the request itself (Claude waits with the subagent
// command); a notice then would only start another turn after the answer.
// So an idle parent hears at once, a busy one when its call ends with the
// request still open.
func (m *Manager) askParent(ctx context.Context, j *job, child ChildConfig, channel *processChannel, a Approval) {
	for {
		m.mu.Lock()
		open := slices.ContainsFunc(j.approvals, func(p Approval) bool { return p.ID == a.ID })
		changed := m.changed
		m.mu.Unlock()
		if !open {
			return
		}
		busy, responded := m.config.Owner.ModelBusy()
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-responded:
		}
	}
	text := fmt.Sprintf("Child %s asks for approval of request %s: %s %s. Allow or deny it as its parent; it waits until you answer.", child.OperationID, a.ID, a.Tool, a.Scope)
	payload, _ := json.Marshal(inbox.PeerMessage{Version: 1, Sender: string(child.ChildID), Target: string(child.ParentID), Handle: string(child.OperationID), Kind: "message", Text: text})
	sum := sha256.Sum256([]byte(string(child.OperationID) + "\x00" + channel.endpoint.connection + "\x00" + a.ID))
	input := inbox.Input{ID: inbox.ID("approval:" + hex.EncodeToString(sum[:16])), Kind: inbox.InputPeer, Payload: payload}
	_, _ = m.config.Owner.SubmitPeer(ctx, m.config.Owner.Generation, string(child.ChildID), string(child.OperationID), input)
}

func clipError(text string) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) > 2000 {
		cut := 2000
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "…"
	}
	return text
}

func sameJSON(a, b []byte) bool {
	x := jsontext.Value(a).Clone()
	y := jsontext.Value(b).Clone()
	return x.Canonicalize() == nil && y.Canonicalize() == nil && bytes.Equal(x, y)
}

func finishStatus(h Handle) operation.Status {
	if h.Finish != nil && h.Finish.Result.Status == "failed" {
		return operation.StatusFailed
	}
	return operation.StatusCompleted
}

// parentSaw reads the owner's replayed canonical delivery projection. A child
// end checkpoint alone is not evidence that the parent received its report.
func (m *Manager) parentSaw(id operation.ID) bool {
	return m.config.Owner.HasChildReport(id)
}

func (m *Manager) startUsage(ctx context.Context) []string {
	if m.usage != nil {
		report, err := m.usage.Read(ctx, m.config.Owner.ID, time.Now(), time.Hour)
		if err == nil {
			lines := usage.ProviderLines(report.All.ByProvider, report.Allowances)
			switch {
			case report.Partial:
				return append(lines, "Session tree usage partial")
			case len(lines) > 0:
				return lines
			default:
				return []string{"No recorded model calls in this Session tree."}
			}
		}
	}
	return []string{"Session tree usage unknown"}
}
