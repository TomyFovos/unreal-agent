package tool

import (
	"slices"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

type withdrawalContext struct {
	recordingContext
	requests []operation.ID
	pending  operation.ID
}

func (c *withdrawalContext) WithdrawApproval(id operation.ID) bool {
	c.requests = append(c.requests, id)
	if id != c.pending {
		return false
	}
	c.pending = ""
	return true
}

func TestWithdrawApprovalOnlyOnceAndReplay(t *testing.T) {
	enabled := NewRegistry(StaticTranslators{}, WithdrawApprovalName)
	tr, ok := enabled.Resolve(WithdrawApprovalName)
	if defs := enabled.StaticDefinitions(); !ok || len(defs) != 1 || defs[0].Tool.Name != WithdrawApprovalName || !slices.Contains(StaticNames(), WithdrawApprovalName) {
		t.Fatalf("missing static withdrawal: %v", defs)
	}
	disabled := NewRegistry(StaticTranslators{})
	if _, ok := disabled.Resolve(WithdrawApprovalName); ok || len(disabled.StaticDefinitions()) != 0 {
		t.Fatal("unselected withdrawal enabled")
	}
	history, ok := ResolveHistory(disabled, WithdrawApprovalName)
	if !ok {
		t.Fatal("missing history decoder")
	}
	owner := &withdrawalContext{pending: "op-1"}
	call := llm.ToolCall{Name: WithdrawApprovalName, Arguments: `{"operation_id":"op-1"}`}
	for i, ctx := range []Context{owner, owner, &recordingContext{}} {
		got := tr.Translate(ctx, call)
		want := "Approval request withdrawn."
		if i != 0 {
			want = "Approval request was not withdrawn."
		}
		if (got.Error != "") != (i != 0) || len(got.WaitingFor) != 0 || got.AcceptedResult != nil {
			t.Fatalf("attempt %d: unexpected status %+v", i, got)
		}
		result, err := history.TranslateResult("call-id", got, nil)
		if err != nil || result.CallID != "call-id" || len(result.Output) != 1 || result.Output[0].Kind != llm.ToolResultText || result.Output[0].Value != want {
			t.Fatalf("attempt %d: result = %+v, %v", i, result, err)
		}
	}
	if !slices.Equal(owner.requests, []operation.ID{"op-1", "op-1"}) || len(owner.specs) != 0 {
		t.Fatalf("unexpected calls or external operations: %+v", owner)
	}
}

func TestWithdrawApprovalInvalidOrDenied(t *testing.T) {
	owner := &withdrawalContext{pending: "op-1"}
	tr := withdrawApprovalTranslator{}
	for _, input := range []string{"", "null", "{}", `{"operation_id":" "}`, `{"operation_id":" op-1"}`, `{"operation_id":1}`, `{"operation_id":"op-1","allow":true}`, `{"operation_id":"op-1","operation_id":"op-2"}`} {
		if got := tr.Translate(owner, llm.ToolCall{Name: WithdrawApprovalName, Arguments: input}); got.Error == "" {
			t.Errorf("accepted malformed arguments %q", input)
		}
	}
	if got := tr.Translate(owner, llm.ToolCall{Name: BashName, Arguments: `{"operation_id":"op-1"}`}); got.Error == "" {
		t.Fatal("accepted mismatched tool call")
	}
	if len(owner.requests) != 0 || len(owner.specs) != 0 {
		t.Fatalf("invalid withdrawal invoked coordinator: %+v", owner)
	}
	for _, denied := range []CallStatus{{Error: "blocked by policy"}, {Denial: &permission.Error{}}} {
		result, err := tr.TranslateResult("call-id", denied, nil)
		if err != nil || len(result.Output) != 1 || result.Output[0].Value == "Approval request withdrawn." || denied.Error != "" && result.Output[0].Value != denied.Error {
			t.Fatalf("denied withdrawal = %+v, %v", result, err)
		}
	}
}
