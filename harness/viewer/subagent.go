package viewer

import (
	"context"
	"fmt"
	"io/fs"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

// SubagentOptions binds the real versioned Subagent plan and child Finish codec.
func SubagentOptions() Options {
	return Options{DecodeChild: DecodeSubagent, DecodeFinish: DecodeFinish}
}
func DecodeSubagent(parent session.ID, op operation.Operation) (Child, bool, error) {
	if op.Type != operation.TypeRemoteJob {
		return Child{}, false, nil
	}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return Child{}, false, err
	}
	if state.Plan.Type != subagent.PlanType {
		return Child{}, false, nil
	}
	plan, err := subagent.DecodePlan(op)
	if err != nil {
		return Child{}, false, err
	}
	if plan.ParentID != parent {
		return Child{}, false, fmt.Errorf("subagent parent identity mismatch")
	}
	var launch LaunchState
	var approval bool
	if (plan.Action == "start" || plan.Action == "continue") && !terminal(op.Status) {
		launch = Launching
		if len(state.Handle) != 0 {
			if h, err := subagent.DecodeHandle(op); err == nil {
				approval = len(h.Approvals) != 0
				if h.Started {
					launch = ""
				} else if h.QueuedAhead != nil {
					launch = Queued
				}
			}
		}
	}
	if plan.Action == "continue" {
		return Child{handle: plan.Handle, rework: plan.Rework, Launch: launch, ParentApprovalPending: approval}, false, nil
	}
	if plan.Action != "start" {
		return Child{}, false, nil
	}
	cfg := plan.Configuration
	return Child{ID: plan.ChildID, Launch: launch, Label: strings.Clone(short(taskTitle(plan.Title()))),
		Selection: sessionstore.SelectionFromConfiguration(cfg.Runtime), Layer: cfg.Layer, PurposeID: cfg.PurposeID,
		PurposeMaxActive: cfg.PurposeMaxActive, PurposeMaxPerParent: cfg.PurposeMaxPerParent,
		ParentApprovalPending: approval}, true, nil
}
func DecodeFinish(item host.HistoryItem) (*Finish, error) {
	if item.Kind != sessionstore.ItemHostRecord {
		return nil, nil
	}
	if _, ok := item.Data.(host.ProjectInstructionRecord); ok {
		return nil, nil
	}
	record, ok := item.Data.(sessionstore.HostRecord)
	if !ok {
		return nil, fmt.Errorf("invalid canonical host record")
	}
	if record.Kind != "finish" {
		return nil, nil
	}
	if err := record.Validate(); err != nil {
		return nil, err
	}
	f := record.Finish
	return &Finish{OperationID: f.OperationID, Status: f.Result.Status, Summary: f.Result.Summary,
		ChangedFiles: append([]string(nil), f.Result.ChangedFiles...), Tests: append([]string(nil), f.Result.Tests...), Blockers: append([]string(nil), f.Result.Blockers...), RecordedAt: item.RecordedAt}, nil
}

// ParentReader is restricted to a Host-owned parent and its canonical direct
// children. Child reads never acquire writer ownership or imply runtime liveness.
type ParentReader struct {
	cache     *parentReadCache
	Host      *host.Host
	ParentID  session.ID
	Directory string
	// SharedSubscription, when set, supplies allowance observations shared
	// across Sessions and folders (for example from the process-wide store).
	// They are merged with the parent's descendant observations.
	SharedSubscription func() (llm.SubscriptionObservations, error)
}

func (r ParentReader) owner(ctx context.Context) (*host.Session, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if r.Host == nil || r.ParentID == "" {
		return nil, ErrUnavailable
	}
	return r.Host.Attach(r.ParentID)
}

func (r ParentReader) Observe(ctx context.Context, id session.ID, recent int) (host.View, error) {
	if id != r.ParentID {
		return host.View{}, ErrUnavailable
	}
	owner, err := r.owner(ctx)
	if err != nil {
		return host.View{}, err
	}
	return owner.Observe(ctx, recent)
}

func (r ParentReader) ObservePages(ctx context.Context, id session.ID, recent int, consume func(host.View) error) error {
	if id != r.ParentID {
		return ErrUnavailable
	}
	owner, err := r.owner(ctx)
	if err != nil {
		return err
	}
	return owner.ObservePages(ctx, recent, consume)
}

func (r ParentReader) Inspect(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error) {
	if limit < 1 || limit > 4096 {
		return host.View{}, ErrInvalidPage
	}
	owner, err := r.owner(ctx)
	if err != nil {
		return host.View{}, err
	}
	if id == r.ParentID {
		return owner.Inspect(after, limit)
	}
	return r.childPage(ctx, id, after, limit, false, true)
}

// Operation reads a single canonical value without loading a history page.
func (r ParentReader) Operation(ctx context.Context, id session.ID, oid operation.ID) (operation.Operation, error) {
	if id != r.ParentID {
		return r.childOperation(ctx, id, "", oid)
	}
	owner, err := r.owner(ctx)
	if err != nil {
		return operation.Operation{}, err
	}
	if op, ok := owner.Operation(oid); ok {
		return op, nil
	}
	return operation.Operation{}, fs.ErrNotExist
}

func (r ParentReader) Subscribe(ctx context.Context, id session.ID, after sessionstore.Sequence, limit, capacity int) (host.Subscription, error) {
	if capacity < 1 || capacity > 4096 {
		return host.Subscription{}, ErrInvalidPage
	}
	if id == r.ParentID {
		owner, err := r.owner(ctx)
		if err != nil {
			return host.Subscription{}, err
		}
		return owner.Subscribe(after, limit, capacity)
	}
	v, err := r.Inspect(ctx, id, after, limit)
	if err != nil {
		return host.Subscription{}, err
	}
	// A filesystem snapshot is not a live subscription. The UI may explicitly
	// Refresh selected children; it must continue to show runtime unknown.
	closed := make(chan host.Event)
	close(closed)
	return host.Subscription{Initial: v, Events: closed, Cancel: func() {}}, nil
}

// HostControls delegates every action to the existing owner. A Viewer cannot
// open/resume a stopped parent; explicit gateway Open uses the Host's lock gate.
type HostControls struct{ Host *host.Host }

func (c HostControls) owner(ctx context.Context, r ControlRequest) (*host.Session, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if c.Host == nil {
		return nil, ErrUnavailable
	}
	return c.Host.Attach(r.ParentID)
}
func (c HostControls) SteerChild(ctx context.Context, r ControlRequest) (host.Receipt, error) {
	owner, err := c.owner(ctx, r)
	if err != nil {
		return host.Receipt{}, err
	}
	return subagent.SteerChild(ctx, owner, subagent.ControlRequest(r))
}
func (c HostControls) CancelChild(ctx context.Context, r ControlRequest) (host.Receipt, error) {
	owner, err := c.owner(ctx, r)
	if err != nil {
		return host.Receipt{}, err
	}
	return subagent.CancelChild(ctx, owner, subagent.ControlRequest(r))
}
func (c HostControls) ApproveChild(ctx context.Context, r ControlRequest) (host.Receipt, error) {
	owner, err := c.owner(ctx, r)
	if err != nil {
		return host.Receipt{}, err
	}
	return subagent.ApproveChild(ctx, owner, subagent.ControlRequest(r))
}
func (c HostControls) ReviewChild(ctx context.Context, r ControlRequest) (host.Receipt, error) {
	owner, err := c.owner(ctx, r)
	if err != nil {
		return host.Receipt{}, err
	}
	return subagent.ReviewChild(ctx, owner, subagent.ControlRequest(r))
}
func (c HostControls) ResumeChild(ctx context.Context, r ControlRequest) error {
	owner, err := c.owner(ctx, r)
	if err != nil {
		return err
	}
	return subagent.ResumeChild(ctx, owner, subagent.ControlRequest(r))
}

var _ Reader = ParentReader{}
var _ Controls = HostControls{}

// taskTitle is a task's first non-empty line: the parent writes a short title
// there, and the views show it as what the child works on.
func taskTitle(task string) string {
	for _, line := range strings.Split(task, "\n") {
		if line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#")); line != "" {
			return line
		}
	}
	return ""
}
