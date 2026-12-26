package claudeagent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"sync"
	"unicode/utf8"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// The Read Only gate runs before Claude Code's own rules, which would otherwise
// approve their allowed commands by themselves.
const gateMatcher = "Bash|PowerShell|Edit|MultiEdit|Write|NotebookEdit|Agent|Task"

const delegationDenied = "Unreal Agent disables Claude Code's Agent and Task tools. Use Unreal's SubagentStart through `unreal-agent subagent start` instead."

func nativeDelegation(name string) bool {
	return name == "Agent" || name == "Task"
}

// approver asks Unreal's permission mode about Claude Code's tool calls, one at
// a time: parallel prompts would make an open TUI prompt stale. cli is the
// Host's executable when Claude may drive subagents with it.
type approver struct {
	mu         sync.Mutex
	cli        string
	contextCLI string
	dir        string // the workspace Claude Code runs in
}

// workspaceReadAnswer names Claude Code's own read, search and list tools to a
// model whose one-stage read of the workspace the file tools answer.
const workspaceReadAnswer = "Use Read, Grep or Glob instead, and put several independent Read calls in one response."

func (a *approver) hostCommand(command string) bool {
	return subagentCommand(command, a.cli) || literalSessionCommand(command, a.contextCLI, "state", "record")
}

func (a *approver) decide(ctx context.Context, toolName string, input jsontext.Value, toolUseID string) (bool, string) {
	if nativeDelegation(toolName) {
		return false, delegationDenied
	}
	if toolName == "AskUserQuestion" {
		return false, "Unreal Agent cannot show question dialogs. Ask the user in your reply instead."
	}
	if toolName == "Bash" && a.hostCommand(inputFields(input).Command) {
		return true, ""
	}
	controller := permission.ControllerFromContext(ctx)
	if controller == nil {
		if err := policyCheck(ctx, toolName, input); err != nil {
			return false, "Unreal Agent's permission policy denied this tool call: " + err.Error()
		}
		return true, ""
	}
	name, scope := approvalSubject(toolName, input)
	readOnly := toolName == "Bash" && permission.ReadOnlyCommand(inputFields(input).Command) || toolName == "Read" && clihost.Dropped(inputFields(input).FilePath)
	id := "claude:" + toolUseID
	if toolUseID == "" {
		id = "claude:" + uuid.New().String()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// The controller always answers, including when ctx ends, so the permit is
	// never left unreleased.
	request := permission.Request{ID: id, Tool: name, Scope: scope, Privileged: !readOnly, ReadOnlyCommand: readOnly}
	request.RememberKey = fileRememberKey(toolName, input, scope)
	permit := <-controller.Request(ctx, request)
	permit.Release()
	if permit.Denial == nil {
		return true, ""
	}
	return false, denialMessage(permit.Decision.State)
}

// Only the single-file tools provide an unambiguous action and target.
// The command preview lacks the actual shell, cwd and environment. Do not
// extend a one-time answer to Bash, PowerShell, MultiEdit or custom tools.
func fileRememberKey(toolName string, input jsontext.Value, scope string) string {
	if toolName != "Write" && toolName != "Edit" {
		return ""
	}
	var f fields
	if json.Unmarshal(input, &f) != nil || f.NotebookPath != "" || f.Path != "" || f.Command != "" ||
		scope != "Claude Code "+toolName+": "+f.FilePath {
		return ""
	}
	return permission.FileRememberKey("claude-code", strings.ToLower(toolName), f.FilePath)
}

// gate answers PreToolUse before Claude Code applies its own permission rules.
func (a *approver) gate(ctx context.Context, in hookInput) map[string]any {
	refuse := func(reason string) map[string]any {
		return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": reason}}
	}
	if nativeDelegation(in.ToolName) {
		return refuse(delegationDenied)
	}
	if in.ToolName == "Bash" && a.hostCommand(inputFields(in.ToolInput).Command) {
		return map[string]any{} // the Host applies the Session's permissions
	}
	if in.ToolName == "Bash" {
		original := inputFields(in.ToolInput).Command
		if permission.WorkspaceReadCommand(original, a.dir, in.Cwd) {
			return refuse(permission.WorkspaceReadMessage(workspaceReadAnswer))
		}
		command, ok := currentSubagentCommand(original, a.cli)
		if !ok {
			command, ok = currentSessionCommand(original, a.contextCLI, "state", "record")
		}
		if ok {
			var input map[string]any
			if json.Unmarshal(in.ToolInput, &input) == nil {
				input["command"] = command
				return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "permissionDecision": "allow", "permissionDecisionReason": "Unreal Agent ran its current Session command.", "updatedInput": input}}
			}
		}
	}
	if controller := permission.ControllerFromContext(ctx); controller != nil {
		readOnly := in.ToolName == "Bash" && permission.ReadOnlyCommand(inputFields(in.ToolInput).Command)
		if controller.Snapshot().Mode == permission.ReadOnly && !readOnly {
			return refuse("Unreal Agent is in Read Only mode, so " + in.ToolName + " calls are denied.")
		}
		return map[string]any{}
	}
	if err := policyCheck(ctx, in.ToolName, in.ToolInput); err != nil {
		return refuse("Unreal Agent's permission policy denied this tool call: " + err.Error())
	}
	return map[string]any{}
}

// policyCheck applies a fixed session policy, used where no human mode exists.
func policyCheck(ctx context.Context, toolName string, input jsontext.Value) error {
	policy := permission.FromContext(ctx)
	fields := inputFields(input)
	switch toolName {
	case "Bash", "PowerShell":
		return policy.CheckProcess()
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		return policy.CheckPath(first(fields.FilePath, fields.NotebookPath), true)
	case "Read":
		return policy.CheckPath(fields.FilePath, false)
	}
	return nil
}

type fields struct {
	FilePath     string `json:"file_path"`
	NotebookPath string `json:"notebook_path"`
	Command      string `json:"command"`
	URL          string `json:"url"`
	Path         string `json:"path"`
	Pattern      string `json:"pattern"`
}

func inputFields(input jsontext.Value) fields {
	var f fields
	_ = json.Unmarshal(input, &f)
	return f
}

// approvalSubject names the call with Unreal's own tool names, which the
// operator maximum lists, and describes it for the human in Scope.
func approvalSubject(toolName string, input jsontext.Value) (string, string) {
	f := inputFields(input)
	name, detail := tool.ClaudeCodeName, ""
	switch toolName {
	case "Edit", "MultiEdit", "NotebookEdit":
		name, detail = tool.EditName, first(f.FilePath, f.NotebookPath)
	case "Write":
		name, detail = tool.WriteName, f.FilePath
	case "Bash", "PowerShell":
		name, detail = tool.BashName, f.Command
	case "Read":
		name, detail = tool.ReadName, f.FilePath
	default:
		detail = first(f.URL, f.FilePath, f.Path, f.Pattern, f.Command)
		if detail == "" && len(input) > 0 {
			detail = string(input)
		}
	}
	scope := "Claude Code " + toolName
	if detail != "" {
		scope += ": " + detail
	}
	return name, clip(scope, 512)
}

func denialMessage(state string) string { return clihost.DenialMessage(state) }

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// clip keeps one line of at most limit bytes, cut on a rune boundary.
func clip(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, "�"))
	if len(text) <= limit {
		return text
	}
	cut := limit - len("…")
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}
