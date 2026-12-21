//go:build linux || darwin

package main

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// mobileToolDetailNameBytes is the bound of 5.3: the name is kept to 128 bytes,
// like the TUI's newReceipt.
const mobileToolDetailNameBytes = 128

// mobileToolDetailReply is the body of GET /sessions/{id}/tools/{part}/{n}
// (5.3). The blocks are always an array; a call without output has none.
type mobileToolDetailReply struct {
	Name   string            `json:"name"`
	Target string            `json:"target,omitzero"`
	Status string            `json:"status"`
	Reason string            `json:"reason,omitzero"`
	Blocks []mobileToolBlock `json:"blocks"`
}

// mobileToolDetailCall is one call of a history item: what 5.2, 5.3 and 5.4
// read of it.
type mobileToolDetailCall struct {
	CallID     string
	Name       string
	Target     string
	Arguments  string
	Operations []operation.ID
	Status     operation.Status
}

// mobileToolDetailEntry is one Entry of the projection (4.1). Only the calls are
// kept: the detail does not read the text.
type mobileToolDetailEntry struct {
	Calls []mobileToolDetailCall
}

// serveToolDetail answers GET /sessions/{id}/tools/{part}/{n} (5.2, 5.6). The
// part is the rest of the route: t<sequence>.<order>/<n>.
func (b *mobileBridge) serveToolDetail(w http.ResponseWriter, r *http.Request, id, rest string) {
	if r.Method != http.MethodGet {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では GET だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	reply, err := mobileToolDetail(r.Context(), view, rest)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	mobileReply(w, b.output, http.StatusOK, reply)
}

// mobileToolDetail resolves one tools part of the display to its call and
// answers 5.3 (5.2). The part names the sequence and the order of an Entry; the
// call is n inside that Entry, never guessed from the ID alone.
func mobileToolDetail(ctx context.Context, view *mobileView, rest string) (mobileToolDetailReply, error) {
	part, number, found := strings.Cut(rest, "/")
	if !found {
		return mobileToolDetailReply{}, mobileFail("invalid_part", nil)
	}
	kind, sequence, _, ok := mobileHistoryKey(part)
	if !ok || kind != mobileKindTools || !mobileDecimal(number) {
		return mobileToolDetailReply{}, mobileFail("invalid_part", nil)
	}
	// A decimal number too large to be a position is out of range, not a
	// malformed part (5.2).
	index, err := strconv.ParseInt(number, 10, 32)
	if err != nil || index < 0 {
		return mobileToolDetailReply{}, mobileFail("tool_not_found", nil)
	}
	// The part number indexes the projected group. Hidden nested calls
	// and merged responses make it different from the raw output index.
	var callID string
	if projected := view.toolReceipts(part); projected != nil {
		if int(index) >= len(projected) {
			return mobileToolDetailReply{}, mobileFail("tool_not_found", nil)
		}
		ref := projected[index]
		if ref.Source != 0 {
			sequence = int64(ref.Source)
		}
		callID = ref.CallID
	}
	history, err := view.reader.InspectBefore(ctx, view.name, sessionstore.Sequence(sequence)+1, 1)
	if err != nil {
		return mobileToolDetailReply{}, mobileFail("tool_failed", err)
	}
	item, found := mobileToolDetailItem(history.History.Items, sequence)
	if !found {
		return mobileToolDetailReply{}, mobileFail("tool_not_found", nil)
	}
	calls := mobileToolDetailCalls(item)
	if callID != "" {
		index = int64(slices.IndexFunc(calls, func(c mobileToolDetailCall) bool { return c.CallID == callID }))
	}
	if index < 0 || int(index) >= len(calls) {
		return mobileToolDetailReply{}, mobileFail("tool_not_found", nil)
	}
	call := calls[index]
	recorded := mobileToolDetailRecorded(history.HistoryReceipts, call.CallID)
	receipt := mobileToolDetailReceipt(call, recorded)
	operations := mobileToolDetailOperations(receipt, recorded, history.Operations)
	status := mobileToolCallStatus(receipt, operations, history.Permissions)
	name, target := tui.DisplayTool(call.Name, call.Target)
	reply := mobileToolDetailReply{
		Name:   mobileToolDetailCallName(name),
		Target: mobilePartText(target),
		Status: string(status),
		Blocks: mobileToolDetailBlocks(call, recorded, operations),
	}
	if status == operation.StatusFailed {
		reply.Reason = mobileToolReason(mobileToolDetailReason(recorded, operations))
	}
	return reply, nil
}

// toolReceipts uses the same immutable projection that supplied the part.
// Older, paged-out parts still use their canonical sequence for lookup.
func (v *mobileView) toolReceipts(id string) []tui.Receipt {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, part := range v.parts {
		if part.ID == id {
			return part.calls
		}
	}
	return nil
}

// mobileToolDetailItem returns the history item the part names, out of the one
// item InspectBefore read (5.2).
func mobileToolDetailItem(items []host.HistoryItem, sequence int64) (host.HistoryItem, bool) {
	for _, item := range items {
		if int64(item.Sequence) == sequence {
			return item, true
		}
	}
	return host.HistoryItem{}, false
}

// mobileToolDetailCalls returns the calls of one history item in the order the
// display lists them (4.1, 5.2): a response's tool calls in the output's order,
// or the one operation a user started. The order after the part's dot is not
// checked, because one response puts its calls on one part.
func mobileToolDetailCalls(item host.HistoryItem) []mobileToolDetailCall {
	switch data := item.Data.(type) {
	case inbox.Input:
		return mobileToolDetailInputCalls(data)
	case sessionstore.ModelResponse:
		var calls []mobileToolDetailCall
		var scopes llm.ToolScopes
		scopes.Observe(data.Response.Output)
		for _, output := range data.Response.Output {
			if call, ok := output.Data.(llm.ToolCall); ok && !scopes.Nested(output) {
				calls = append(calls, mobileToolDetailCall{
					CallID:    call.CallID,
					Name:      mobileToolDetailCallName(call.Name),
					Target:    viewer.SafeToolTarget(call),
					Arguments: call.Arguments,
					Status:    operation.StatusAwaiting,
				})
			}
		}
		return calls
	}
	return nil
}

// mobileToolDetailInputCalls turns a user-started operation into its one call
// (4.1): no call ID, the tool name of the intent, its operation and awaiting.
func mobileToolDetailInputCalls(input inbox.Input) []mobileToolDetailCall {
	if input.Kind != inbox.InputControl {
		return nil
	}
	control, err := input.DecodeControlMessage()
	if err != nil || control.Mode != inbox.DispatchOperation {
		return nil
	}
	intent, ok := control.Parameters.(inbox.OperationIntent)
	if !ok {
		return nil
	}
	return []mobileToolDetailCall{{
		Name:       mobileToolDetailCallName(intent.ToolName),
		Operations: []operation.ID{operation.ID(intent.OperationID)},
		Status:     operation.StatusAwaiting,
	}}
}

// mobileToolDetailCallName is the call's name bounded like the TUI's newReceipt
// (5.3): 128 bytes, cut at a grapheme boundary, with control and bidi
// characters replaced.
func mobileToolDetailCallName(name string) string {
	safe := viewer.SafeText(name)
	if len(safe) <= mobileToolDetailNameBytes {
		return safe
	}
	g := uniseg.NewGraphemes(safe)
	end := 0
	for g.Next() {
		_, next := g.Positions()
		if next > mobileToolDetailNameBytes {
			break
		}
		end = next
	}
	return safe[:end]
}

// mobileToolDetailRecorded returns the record of one call the TUI applies last,
// the state the detail reads (5.2, 5.3). A user-started operation has no call
// ID and so no record.
func mobileToolDetailRecorded(receipts []host.HistoryReceipt, callID string) *sessionstore.ToolCallStatus {
	if callID == "" {
		return nil
	}
	var recorded *sessionstore.ToolCallStatus
	for _, receipt := range receipts {
		if receipt.Status.CallID != callID {
			continue
		}
		value := receipt.Status
		recorded = &value
	}
	return recorded
}

// mobileToolDetailReceipt merges the record of one call into its receipt, as
// the TUI's updateReceipts does (5.1, 5.2).
func mobileToolDetailReceipt(call mobileToolDetailCall, recorded *sessionstore.ToolCallStatus) tui.Receipt {
	receipt := tui.Receipt{
		CallID:     call.CallID,
		Name:       call.Name,
		Target:     call.Target,
		Operations: slices.Clone(call.Operations),
		Status:     call.Status,
	}
	if recorded == nil {
		return receipt
	}
	receipt.Operations = slices.Clone(recorded.Status.WaitingFor)
	for _, op := range recorded.Operations {
		if !slices.Contains(receipt.Operations, op.ID) {
			receipt.Operations = append(receipt.Operations, op.ID)
		}
	}
	receipt.Status = mobileToolStatus(recorded.Operations)
	if len(recorded.Operations) == 0 && len(recorded.Status.WaitingFor) > 0 {
		receipt.Status = operation.StatusAwaiting
	}
	if recorded.Status.Error != "" || recorded.Status.Denial != nil {
		receipt.Status = operation.StatusFailed
	}
	return receipt
}

// mobileToolDetailOperations gathers the operations 5.2 reports: the record's
// own, replaced by the view's where it has the same ID, in the order of the
// call's receipt.
func mobileToolDetailOperations(receipt tui.Receipt, recorded *sessionstore.ToolCallStatus, current []operation.Operation) []operation.Operation {
	index := make(map[operation.ID]operation.Operation, len(current))
	for _, op := range current {
		if _, ok := index[op.ID]; !ok {
			index[op.ID] = op
		}
	}
	if recorded != nil {
		for _, op := range recorded.Operations {
			if _, ok := index[op.ID]; !ok {
				index[op.ID] = op
			}
		}
	}
	operations := make([]operation.Operation, 0, len(receipt.Operations))
	for _, id := range receipt.Operations {
		if op, ok := index[id]; ok {
			operations = append(operations, op)
		}
	}
	return operations
}

// mobileToolDetailReason is the reason of a failed call in the order of 5.3:
// the recorded error, the recorded denial, then the operation's reason, the
// later one overwriting (updateReceipts and currentReceipt).
func mobileToolDetailReason(recorded *sessionstore.ToolCallStatus, operations []operation.Operation) string {
	reason := ""
	if recorded != nil {
		if recorded.Status.Error != "" {
			reason = recorded.Status.Error
		}
		if recorded.Status.Denial != nil {
			reason = recorded.Status.Denial.Error()
		}
		for _, op := range recorded.Operations {
			if value := mobileOperationReason(op); value != "" {
				reason = value
			}
		}
	}
	for _, op := range operations {
		if value := mobileOperationReason(op); value != "" {
			reason = value
		}
	}
	return reason
}

// mobileToolDetailBlocks builds the blocks of 5.4. The record is the tool's own
// status: a refused or broken call reports it as its one result.
func mobileToolDetailBlocks(call mobileToolDetailCall, recorded *sessionstore.ToolCallStatus, operations []operation.Operation) []mobileToolBlock {
	var status tool.CallStatus
	if recorded != nil {
		status = recorded.Status
	}
	blocks := mobileToolBlocks(call.Name, call.Arguments, operations, status)
	if blocks == nil {
		blocks = []mobileToolBlock{}
	}
	return blocks
}
