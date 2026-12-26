package agyagent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"sync"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// approver asks Unreal's permission mode about agy's tool calls, one at a
// time: two human prompts must never interleave.
type approver struct {
	mu         sync.Mutex
	cli        string
	contextCLI string
}

// decide maps agy's permission request onto Unreal's permission request and
// returns whether the tool call may run, with the denial text for the UI.
func (a *approver) decide(ctx context.Context, params permissionParams) (bool, string) {
	if params.ToolCall.Name == "run_command" {
		var input struct {
			CommandLine string `json:"CommandLine"`
		}
		if json.Unmarshal(params.ToolCall.RawInput, &input) == nil &&
			clihost.HostCommand(input.CommandLine, a.cli, a.contextCLI) {
			return true, ""
		}
	}
	request, detail := approvalRequest(params)
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil {
		return false, denialMessage("canceled")
	}
	controller := permission.ControllerFromContext(ctx)
	if controller == nil {
		if err := policyCheck(ctx, request.Tool, detail); err != nil {
			return false, "Unreal Agent's permission policy denied this tool call: " + err.Error()
		}
		return true, ""
	}
	// The controller always answers, including when ctx ends, so the permit is
	// never left unreleased.
	permit := <-controller.Request(ctx, request)
	permit.Release()
	if permit.Denial == nil {
		return true, ""
	}
	return false, denialMessage(permit.Decision.State)
}

// policyCheck applies a fixed session policy, used where no human mode exists:
// process creation for Bash, and a path check for every other tool.
func policyCheck(ctx context.Context, name, detail string) error {
	policy := permission.FromContext(ctx)
	if name == tool.BashName {
		return policy.CheckProcess()
	}
	return policy.CheckPath(detail, name != tool.ReadName)
}

// approvalRequest maps agy's tool call to Unreal's tool name, human scope and
// privilege. detail is the command or path the call carries.
func approvalRequest(params permissionParams) (permission.Request, string) {
	call := params.ToolCall
	var input struct {
		CommandLine string `json:"CommandLine"`
		Path        string `json:"Path"`
		Url         string `json:"Url"`
		URL         string `json:"URL"`
		Query       string `json:"Query"`
	}
	decoded := json.Unmarshal(call.RawInput, &input) == nil
	name := tool.AntigravityCLIName
	detail := ""
	readOnly := false
	switch {
	case call.Name == "run_command":
		name = tool.BashName
		detail = input.CommandLine
		readOnly = permission.ReadOnlyCommand(input.CommandLine)
	case call.Name == "write_file":
		name = tool.WriteName
		detail = input.Path
	case call.Name == "edit_file" || call.Kind == "edit" || call.Kind == "delete" || call.Kind == "move":
		name = tool.EditName
		detail = input.Path
	case call.Name == "read_file":
		name = tool.ReadName
		detail = input.Path
	default:
		detail = first(input.Url, input.URL, input.Path, input.Query, input.CommandLine)
		if detail == "" && len(call.RawInput) > 0 && string(call.RawInput) != "null" {
			detail = compactJSON(call.RawInput)
		}
	}
	display := call.Name
	if display == "" {
		display = call.Title
	}
	scope := "Antigravity CLI " + display
	if detail != "" {
		scope += ": " + detail
	}
	id := "agy:" + call.ToolCallID
	if call.ToolCallID == "" {
		id = "agy:" + uuid.New().String()
	}
	request := permission.Request{
		ID:              id,
		Tool:            name,
		Scope:           clip(scope, 512),
		Privileged:      !readOnly,
		ReadOnlyCommand: readOnly,
	}
	// Generic edit/delete/move labels cannot establish the operation.
	// run_command does not specify the complete execution context.
	if decoded && call.Kind == "edit" && request.Scope == scope && input.CommandLine == "" &&
		(len(call.Locations) == 0 || len(call.Locations) == 1 && call.Locations[0].Path == input.Path) {
		switch call.Name {
		case "write_file":
			request.RememberKey = permission.FileRememberKey("agy", "write", input.Path)
		case "edit_file":
			request.RememberKey = permission.FileRememberKey("agy", "edit", input.Path)
		}
	}
	return request, detail
}

// outcomeFor answers agy with an option it actually offered: allow_once to
// allow, reject_once to deny. allow_always and reject_always are never chosen.
// A missing allow_once denies; a missing reject_once answers cancelled.
func outcomeFor(allow bool, options []permissionOption) permissionOutcome {
	if allow {
		if id := optionID(options, "allow_once"); id != "" {
			return permissionOutcome{Outcome: "selected", OptionID: id}
		}
		if id := optionID(options, "reject_once"); id != "" {
			return permissionOutcome{Outcome: "selected", OptionID: id}
		}
		return permissionOutcome{Outcome: "cancelled"}
	}
	if id := optionID(options, "reject_once"); id != "" {
		return permissionOutcome{Outcome: "selected", OptionID: id}
	}
	return permissionOutcome{Outcome: "cancelled"}
}

func optionID(options []permissionOption, kind string) string {
	for _, option := range options {
		if option.Kind == kind && option.OptionID != "" {
			return option.OptionID
		}
	}
	return ""
}

func denialMessage(state string) string {
	switch state {
	case "read_only":
		return "Unreal Agent is in Read Only mode, so this tool call was denied."
	case "timeout":
		return "No one approved this tool call in Unreal Agent in time, so it was denied."
	case "canceled", "revoked":
		return "Unreal Agent canceled the approval for this tool call."
	}
	return "Unreal Agent denied this tool call."
}

func compactJSON(raw jsontext.Value) string {
	value := raw.Clone()
	if err := value.Compact(); err != nil {
		return clip(string(raw), 512)
	}
	return string(value)
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
