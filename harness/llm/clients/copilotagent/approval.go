package copilotagent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// Permission request kinds the CLI sends (SDK v2.0.8 PermissionRequest*).
const (
	kindShell = "shell"
	kindWrite = "write"
	kindRead  = "read"
	kindURL   = "url"
	kindMCP   = "mcp"
)

// The CLI's tools Unreal treats like Claude Code's Bash, Edit and Write
// (1.0.121, 2026-12-07).
const (
	toolBash       = "bash"
	toolEdit       = "edit"
	toolCreate     = "create"
	toolApplyPatch = "apply_patch"
)

const (
	delegationDenied = "Unreal Agent disables the Copilot CLI's own agents and workflows. Use Unreal's SubagentStart through `unreal-agent subagent start` instead."
	// workspaceReadAnswer names the CLI's own tools (1.0.121, 2026-12-07):
	// view reads, grep searches and glob lists, so all three are guided.
	workspaceReadAnswer = "Use view, grep or glob instead, and put several independent view calls in one response."
	questionDenied      = "Unreal Agent cannot show question dialogs. Ask the user in your reply instead."
	mcpDenied           = "Unreal Agent does not use MCP tools."
	policyDenied        = "Unreal Agent's permission policy denied this tool call: "
)

// questionTools are the CLI's tools that would ask the user in a dialog
// Unreal does not show; Claude Code's AskUserQuestion is denied the same way.
var questionTools = []string{"ask_user"}

// approver asks Unreal's permission mode about the Copilot CLI's tool calls,
// one at a time: parallel prompts would make an open TUI prompt stale. cli
// and contextCLI are the Host's commands the model runs without approval.
type approver struct {
	mu         sync.Mutex
	cli        string
	contextCLI string
	dir        string // the workspace, for a relative file name
	// approved is the shell request Unreal approved last, so the same call's
	// second request is not put to the person again (U8).
	approved shellApproval
}

// shellApproval is one shell request Unreal approved: the call and the
// command it runs.
type shellApproval struct{ call, command string }

func (a *approver) hostCommand(command string) bool {
	return clihost.HostCommand(command, a.cli, a.contextCLI)
}

// decide answers one permission.requested: approve once, or reject with the
// reason the model reads.
func (a *approver) decide(ctx context.Context, request permissionRequestedData) (bool, string) {
	r := request.PermissionRequest
	if r.Kind == kindMCP {
		return false, mcpDenied
	}
	if r.Kind == kindShell && a.hostCommand(r.FullCommandText) {
		return true, "" // the Host applies the Session's permissions (U17)
	}
	controller := permission.ControllerFromContext(ctx)
	if controller == nil {
		if err := policyCheck(ctx, r.Kind, r.FullCommandText, first(r.FileName, r.Path)); err != nil {
			return false, policyDenied + err.Error()
		}
		return true, ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.approvedShell(r) {
		// The CLI asked twice for one call's shell, once for the path of its
		// executable and once for its commands: the first answer stands (U8).
		return true, ""
	}
	name, scope := a.approvalSubject(r)
	readOnly := r.Kind == kindRead && a.readAllowed(r.Path) || r.Kind == kindShell && permission.ReadOnlyCommand(r.FullCommandText)
	id := "copilot:" + first(r.ToolCallID, request.RequestID, uuid.New().String())
	// Leave RememberKey empty: permission.requested folds create, edit and
	// apply_patch into "write"; a label inferred from file existence is not
	// an execution plan. Shell requests also lack the actual cwd and shell.
	// approvedShell above is local to the very same tool call.
	permit := <-controller.Request(ctx, permission.Request{ID: id, Tool: name, Scope: scope, Privileged: !readOnly, ReadOnlyCommand: readOnly})
	permit.Release()
	if permit.Denial == nil {
		if r.Kind == kindShell {
			a.approved = shellApproval{call: r.ToolCallID, command: r.FullCommandText}
		}
		return true, ""
	}
	return false, clihost.DenialMessage(permit.Decision.State)
}

// approvedShell reports the request Unreal approved last, which the caller
// compares with mu held. A request without a toolCallId never matches: there
// is no way to tell one call from another without it.
func (a *approver) approvedShell(r permissionRequest) bool {
	return r.Kind == kindShell && r.ToolCallID != "" && a.approved == (shellApproval{call: r.ToolCallID, command: r.FullCommandText})
}

// readAllowed reports a read Unreal approves without asking: a file in the
// workspace the CLI runs in, or one the user sent into ~/drop. The CLI asks
// even for a read inside its own working directory (2026-12-07), and stopping
// that would stop the person for the ordinary case; a read outside the
// workspace (~/.ssh, another project) is privileged, so the mode decides.
func (a *approver) readAllowed(path string) bool {
	return clihost.Dropped(path) || inWorkingDirectory(a.dir, path)
}

// inWorkingDirectory reports a path that is dir or below it. An empty or
// relative path is not.
func inWorkingDirectory(dir, path string) bool {
	if dir == "" || path == "" || !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// approvalSubject names the request with Unreal's own tool names, which the
// operator maximum lists, and describes it for the person in Scope (U27).
func (a *approver) approvalSubject(r permissionRequest) (string, string) {
	name, detail := tool.CopilotCLIName, ""
	switch r.Kind {
	case kindShell:
		name, detail = tool.BashName, r.FullCommandText
		if intention := strings.TrimSpace(r.Intention); intention != "" {
			detail += " (" + intention + ")"
		}
	case kindWrite:
		name, detail = tool.EditName, r.FileName
		if a.newFile(r.FileName) {
			name = tool.WriteName
		}
		if body := diffBody(r.Diff); body != "" {
			detail += ": " + body
		}
	case kindRead:
		name, detail = tool.ReadName, r.Path
	case kindURL:
		detail = r.URL
	default:
		if data, err := json.Marshal(r); err == nil {
			detail = string(data)
		}
	}
	scope := "Copilot CLI " + first(r.Kind, "tool")
	if detail != "" {
		scope += ": " + detail
	}
	return name, oneLine(scope, 512)
}

// newFile reports a write that creates its file.
func (a *approver) newFile(name string) bool {
	if name == "" {
		return false
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(a.dir, name)
	}
	_, err := os.Lstat(name)
	return os.IsNotExist(err)
}

// diffBody is a diff without its header lines, which repeat the file name:
// what the write changes.
func diffBody(diff string) string {
	var lines []string
	for line := range strings.Lines(diff) {
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "",
			strings.HasPrefix(line, "diff --git "), strings.HasPrefix(line, "index "),
			strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "),
			strings.HasPrefix(line, "new file mode"), strings.HasPrefix(line, "create file mode"):
			continue
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, " ")
}

// gate answers preToolUse, before the CLI applies its own permission rules,
// which would otherwise approve commands they allow by themselves. An empty
// output decides nothing: the CLI then asks Unreal with permission.requested.
func (a *approver) gate(ctx context.Context, in toolHookInput, mcp bool) preToolUseOutput {
	refuse := func(reason string) preToolUseOutput {
		return preToolUseOutput{PermissionDecision: "deny", PermissionDecisionReason: reason}
	}
	switch {
	case slices.Contains(excludedTools, in.ToolName):
		return refuse(delegationDenied)
	case slices.Contains(questionTools, in.ToolName):
		return refuse(questionDenied)
	case mcp:
		return refuse(mcpDenied)
	}
	command := argsFields(in.ToolArgs).Command
	if in.ToolName == toolBash {
		if a.hostCommand(command) {
			return preToolUseOutput{}
		}
		if permission.WorkspaceReadCommand(command, a.dir, in.Cwd) {
			return refuse(permission.WorkspaceReadMessage(workspaceReadAnswer))
		}
		if rewritten, ok := clihost.CurrentHostCommand(command, a.cli, a.contextCLI); ok {
			// The permission request then shows this Host's command, which
			// decide approves.
			if args, ok := withCommand(in.ToolArgs, rewritten); ok {
				return preToolUseOutput{ModifiedArgs: args}
			}
		}
	}
	if controller := permission.ControllerFromContext(ctx); controller != nil {
		if controller.Snapshot().Mode == permission.ReadOnly && writes(in.ToolName, command) {
			return refuse("Unreal Agent is in Read Only mode, so " + in.ToolName + " calls are denied.")
		}
		return preToolUseOutput{}
	}
	kind := map[string]string{toolBash: kindShell, toolEdit: kindWrite, toolCreate: kindWrite, toolApplyPatch: kindWrite, "view": kindRead}[in.ToolName]
	if err := policyCheck(ctx, kind, command, argsFields(in.ToolArgs).Path); err != nil {
		return refuse(policyDenied + err.Error())
	}
	return preToolUseOutput{}
}

// writes reports a call Read Only denies: a shell command that does not only
// read, or a file change.
func writes(name, command string) bool {
	switch name {
	case toolBash:
		return !permission.ReadOnlyCommand(command)
	case toolEdit, toolCreate, toolApplyPatch:
		return true
	}
	return false
}

// policyCheck applies a fixed session policy, used where no human mode exists.
func policyCheck(ctx context.Context, kind, command, path string) error {
	policy := permission.FromContext(ctx)
	switch kind {
	case kindShell:
		return policy.CheckProcess()
	case kindWrite:
		return policy.CheckPath(path, true)
	case kindRead:
		return policy.CheckPath(path, false)
	}
	return nil
}

type toolArgs struct {
	Command string `json:"command"`
	Path    string `json:"path"`
}

func argsFields(args jsontext.Value) toolArgs {
	var f toolArgs
	_ = json.Unmarshal(args, &f)
	return f
}

// withCommand is args with command replaced.
func withCommand(args jsontext.Value, command string) (jsontext.Value, bool) {
	var fields map[string]any
	if json.Unmarshal(args, &fields) != nil || fields == nil {
		return nil, false
	}
	fields["command"] = command
	data, err := json.Marshal(fields)
	return data, err == nil
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// oneLine keeps text on one line of at most limit bytes, as claudeagent's
// clip does for its approval scope.
func oneLine(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, "�"))
	if len(text) <= limit {
		return text
	}
	return clip(text, limit-len("…"))
}
