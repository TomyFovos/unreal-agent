package tool

import (
	"encoding/json/v2"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
)

func withdrawApprovalDefinition() Definition {
	return Definition{Tool: llm.Tool{
		Type:        llm.ToolFunction,
		Name:        WithdrawApprovalName,
		Description: "Withdraw your own pending approval by operation ID when it is no longer needed. This cannot grant permission or stop an approved operation. If withdrawal fails, check the original result before trying another action.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"operation_id": map[string]any{"type": "string", "minLength": 1},
			},
			"required":             []any{"operation_id"},
			"additionalProperties": false,
		},
	}}
}

type withdrawApprovalTranslator struct{}

func (withdrawApprovalTranslator) Translate(ctx Context, call llm.ToolCall) CallStatus {
	var args struct {
		ID string `json:"operation_id"`
	}
	if (call.Name != "" && call.Name != WithdrawApprovalName) ||
		json.Unmarshal([]byte(call.Arguments), &args, json.RejectUnknownMembers(true)) != nil ||
		args.ID == "" || args.ID != strings.TrimSpace(args.ID) {
		return CallStatus{Error: "WithdrawApproval requires one operation_id."}
	}
	// Only the owning coordinator can atomically withdraw an undecided
	// request. Never submit a cancellation job or disclose another owner.
	owner, ok := ctx.(interface{ WithdrawApproval(operation.ID) bool })
	if !ok || !owner.WithdrawApproval(operation.ID(args.ID)) {
		return CallStatus{Error: "Approval request was not withdrawn."}
	}
	return CallStatus{WithdrawnApproval: operation.ID(args.ID)}
}

func (withdrawApprovalTranslator) TranslateResult(callID string, status CallStatus, _ []operation.Operation) (llm.ToolResult, error) {
	text := status.Error
	if text == "" {
		if status.Denial != nil {
			text = "Approval request was not withdrawn."
		} else {
			text = "Approval request withdrawn."
		}
	}
	return llm.ToolResult{CallID: callID, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: text}}}, nil
}
