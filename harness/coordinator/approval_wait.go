package coordinator

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

type approvalWaits struct {
	due        map[operation.ID]time.Time
	wake       <-chan time.Time
	wakeAt     time.Time
	background map[operation.ID]string
	done       []approvalCompletion
}
type approvalCompletion struct {
	name string
	op   operation.Operation
}

// A single wakeup for each unanswered native call, never a permission
// timeout. Do not break an in-flight provider callback or a child decision.
func (c *coordinator) handoffApproval(ctx context.Context, op operation.Operation) bool {
	if c.dependencies.ApprovalGrace <= 0 || c.stop.request.Mode != "" || c.held() || c.bridge != nil ||
		op.Permission == nil || op.Permission.State != "pending" || op.Status == operation.StatusCanceling {
		return false
	}
	if op.Type != operation.TypeShell {
		if op.Type != operation.TypeRemoteJob {
			return false
		}
		state, err := operation.DecodeRemoteJobState(op)
		if err != nil || state.Plan.Type != "native_file" {
			return false
		}
	}
	control := permission.ControllerFromContext(ctx)
	if control == nil {
		return false
	}
	// The executor also emits a transient "pending" for automatic admits.
	// Only a live request can be handed off, including after the grace.
	if !control.Awaiting(string(op.ID)) {
		return false
	}
	a := &c.approvals
	if a.due == nil {
		a.due = make(map[operation.ID]time.Time)
	}
	now := time.Now()
	at, ok := a.due[op.ID]
	if !ok {
		at = now.Add(c.dependencies.ApprovalGrace)
		a.due[op.ID] = at
	}
	if !now.Before(at) {
		return true
	}
	if a.wake == nil || at.Before(a.wakeAt) {
		a.wake, a.wakeAt = time.After(at.Sub(now)), at
	}
	return false
}

func (c *coordinator) approvalResult(ctx context.Context, call string, id operation.ID) *llm.ToolResult {
	text := fmt.Sprintf("Operation %s is awaiting human approval. Execution has not been confirmed. Continue independent work or an already permitted alternative. Do not duplicate the operation or bypass approval.", id)
	if _, ok := c.dependencies.Tools.Resolve(tool.WithdrawApprovalName); ok && permission.FromContext(ctx).CheckTool(tool.WithdrawApprovalName) == nil {
		text += " If it is no longer needed, use WithdrawApproval with this operation_id before relying on an alternative."
	}
	text += " If blocked, end this turn and wait. The outcome will arrive automatically. Do not poll."
	return &llm.ToolResult{CallID: call, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: text}}}
}

func (t *toolCallContext) WithdrawApproval(id operation.ID) bool {
	return t.withdraw != nil && t.withdraw(id)
}

func (a *approvalWaits) track(id operation.ID, name string) {
	delete(a.due, id)
	if a.background == nil {
		a.background = map[operation.ID]string{}
	}
	a.background[id] = name
}

// Replay rebuilds the same association from records, never an authority.
func (a *approvalWaits) observe(op operation.Operation) {
	if op.Permission == nil || op.Permission.State != "pending" || operationIsTerminal(op.Status) {
		delete(a.due, op.ID)
	}
	if name, ok := a.background[op.ID]; ok && operationIsTerminal(op.Status) {
		delete(a.background, op.ID)
		a.done = append(a.done, approvalCompletion{name, op})
	}
}

func (c *coordinator) recordApprovalCompletions(ctx context.Context) error {
	for _, end := range c.approvals.done {
		op := end.op
		id := inbox.ID("approval-outcome:" + string(op.ID))
		if c.recordedInputIDs[id] || c.stop.request.Mode == inbox.StopHard {
			continue
		}
		// The real receipt stays in operation history. Never inject shell
		// output or file content as trusted control text, nor send a second
		// tool result with the same provider call ID.
		result := "outcome unknown; verify the state before continuing"
		translator, _ := tool.ResolveHistory(c.dependencies.Tools, end.name)
		switch terminalResultState(sessionstore.ToolCallStatus{Operations: []operation.Operation{op}}, translator, false) {
		case llm.ToolResultFailed:
			result = "failed or denied; check the receipt and do not bypass permission"
		case llm.ToolResultSucceeded:
			result = "completed successfully"
		}
		if op.Status == operation.StatusCanceled {
			result = "canceled; check state if execution had begun"
		}
		if op.Denial != nil {
			result = "not permitted; do not retry or bypass approval"
		}
		if op.Permission != nil && op.Permission.State == "canceled" {
			result = "request canceled before execution"
		}
		reason := fmt.Sprintf("Approval follow-up for operation %s: %s.", op.ID, result)
		if op.Type == operation.TypeShell && op.Status == operation.StatusCompleted {
			if state, err := operation.DecodeShellState(op); err == nil && state.Result != nil {
				reason += fmt.Sprintf(" Exit code %d.", state.Result.ExitCode)
			}
		}
		for _, stream := range operation.RecordStreams(op) {
			addr := record.Address{Kind: record.OperationOutput, Session: string(c.dependencies.SessionID), Operation: string(op.ID), Stream: stream}
			reason += " [Output via record show: " + string(addr.Locator()) + "]"
		}
		payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.Heartbeat, Reason: reason})
		if err != nil {
			return err
		}
		if err := c.handleInboxInputs(ctx, []inbox.Input{{ID: id, Kind: inbox.InputControl, Payload: payload}}); err != nil {
			return err
		}
	}
	c.approvals.done = nil
	return nil
}
