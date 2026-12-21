//go:build linux || darwin

package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/ast"
	"github.com/unreallabsai/unreal-agent/harness/dap"
	"github.com/unreallabsai/unreal-agent/harness/lsp"
	"github.com/unreallabsai/unreal-agent/harness/mutation"
	"github.com/unreallabsai/unreal-agent/harness/native"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
	"github.com/unreallabsai/unreal-agent/internal/displaytext"
	"github.com/unreallabsai/unreal-agent/internal/secretguard"
)

// mobileToolBlock is one block of a tool call detail (5.3, 5.4).
type mobileToolBlock struct {
	Title     string `json:"title"`
	Kind      string `json:"kind"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

const (
	mobileToolBlockText = "text"
	mobileToolBlockDiff = "diff"

	// mobileStatusApproval is the 5.1 status of a call whose operation waits for
	// the user's approval. It is not an operation status; 5.3 reports the word.
	mobileStatusApproval operation.Status = "approval"

	// mobileToolTextBytes bounds one block or reason before it keeps both ends.
	mobileToolTextBytes   = 64 << 10
	mobileToolTextKeep    = 32 << 10
	mobileToolReasonBytes = 4 << 10
)

// mobileToolCallStatus merges the given operations of one call so the bridge
// follows the Host instead of the recorded status (5.1).
func mobileToolCallStatus(call tui.Receipt, operations []operation.Operation, permissions permission.ModeSnapshot) operation.Status {
	latest := mobileToolOperations(call, operations)
	status := call.Status
	if len(latest) > 0 {
		status = mobileToolStatus(latest)
	}
	// The Host keeps an operation ready while it waits for the approval, and
	// awaiting while it runs (5.1).
	if status != operation.StatusReady && status != operation.StatusAwaiting {
		return status
	}
	for _, id := range call.Operations {
		for _, pending := range permissions.Pending {
			if string(id) == pending.ID {
				return mobileStatusApproval
			}
		}
	}
	return status
}

// mobileToolOperations returns the operations of one call in the order of its
// receipt, the set the TUI merges for the call.
func mobileToolOperations(call tui.Receipt, operations []operation.Operation) []operation.Operation {
	if len(call.Operations) == 0 || len(operations) == 0 {
		return nil
	}
	index := make(map[operation.ID]operation.Operation, len(operations))
	for _, op := range operations {
		if _, ok := index[op.ID]; !ok {
			index[op.ID] = op
		}
	}
	latest := make([]operation.Operation, 0, len(call.Operations))
	for _, id := range call.Operations {
		if op, ok := index[id]; ok {
			latest = append(latest, op)
		}
	}
	return latest
}

// mobileToolStatus merges operation states like the TUI's receiptStatus (5.1).
func mobileToolStatus(operations []operation.Operation) operation.Status {
	status := operation.StatusCompleted
	for _, op := range operations {
		switch op.Status {
		case operation.StatusFailed:
			return operation.StatusFailed
		case operation.StatusCanceled:
			status = operation.StatusCanceled
		case operation.StatusReady:
			if status != operation.StatusCanceled && status != operation.StatusCanceling {
				status = operation.StatusReady
			}
		case operation.StatusCanceling:
			if status != operation.StatusCanceled {
				status = operation.StatusCanceling
			}
		case operation.StatusAwaiting:
			if status == operation.StatusCompleted {
				status = operation.StatusAwaiting
			}
		}
	}
	return status
}

// mobileOperationReason reads the reason of one operation the way the TUI's
// operationReason does. The caller bounds it with mobileToolReason (5.3).
func mobileOperationReason(op operation.Operation) string {
	if op.Denial != nil {
		return op.Denial.Error()
	}
	state, err := operation.DecodeRemoteJobState(op)
	if err == nil && state.Plan.Type == native.PlanType && state.Plan.Version == native.Version {
		var result struct {
			Reason mutation.Reason `json:"reason"`
		}
		if json.Unmarshal(state.Handle, &result) == nil && result.Reason.Valid() {
			return "native reason=" + string(result.Reason)
		}
	}
	// Known terminal-error field only. Tool output and opaque state stay out.
	var value struct{ TerminalError string }
	if json.Unmarshal(op.State, &value) == nil {
		return value.TerminalError
	}
	return ""
}

// mobileToolReason applies 5.5 to a reason and bounds it to 4 KiB (5.3).
func mobileToolReason(value string) string {
	text, _ := mobileToolText(value)
	if len(text) <= mobileToolReasonBytes {
		return text
	}
	return text[:mobileToolCut(text, mobileToolReasonBytes)]
}

// mobileToolText applies 5.5 to one title, block text or reason.
func mobileToolText(value string) (string, bool) {
	value = strings.ToValidUTF8(value, "\uFFFD")
	value = displaytext.Clean(value)
	value = secretguard.RedactSensitive(value)
	if len(value) <= mobileToolTextBytes {
		return value, false
	}
	head := mobileToolCut(value, mobileToolTextKeep)
	tail := mobileToolSkip(value, len(value)-mobileToolTextKeep)
	omitted := tail - head
	return value[:head] + "\n… " + strconv.Itoa(omitted) + " バイト省略 …\n" + value[tail:], true
}

// mobileToolCut returns the last rune start at or before limit.
func mobileToolCut(value string, limit int) int {
	if limit > len(value) {
		return len(value)
	}
	for limit > 0 && limit < len(value) && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return limit
}

// mobileToolSkip returns the first rune start at or after start.
func mobileToolSkip(value string, start int) int {
	if start < 0 {
		return 0
	}
	for start < len(value) && !utf8.RuneStart(value[start]) {
		start++
	}
	return start
}

// mobileToolBlocks builds the detail blocks of one call in the order of 5.4.
func mobileToolBlocks(name, arguments string, operations []operation.Operation, recorded tool.CallStatus) []mobileToolBlock {
	blocks := make([]mobileToolBlock, 0, len(operations)+2)
	blocks = mobileToolArgumentBlocks(blocks, name, arguments)
	for _, op := range operations {
		blocks = mobileToolOperationBlocks(blocks, op)
	}
	// A refused or failed call reports one result. The denial overrides the
	// error like the TUI's updateReceipts does for a reason.
	if recorded.Denial != nil {
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, recorded.Denial.Error(), false)
	} else if recorded.Error != "" {
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, recorded.Error, false)
	}
	return blocks
}

// mobileToolAppend adds one block after 5.5, and drops it when its text is empty.
func mobileToolAppend(blocks []mobileToolBlock, title, kind, text string, truncated bool) []mobileToolBlock {
	value, clipped := mobileToolText(text)
	if value == "" {
		return blocks
	}
	title, titleClipped := mobileToolText(title)
	return append(blocks, mobileToolBlock{
		Title:     title,
		Kind:      kind,
		Text:      value,
		Truncated: truncated || clipped || titleClipped,
	})
}

// mobileToolArgumentBlocks builds the blocks of the call arguments, which come
// first and belong to a model call only.
func mobileToolArgumentBlocks(blocks []mobileToolBlock, name, arguments string) []mobileToolBlock {
	raw := jsontext.Value(arguments)
	if len(raw) == 0 || !raw.IsValid() {
		return blocks
	}
	switch name {
	case "Bash":
		var args struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(raw, &args) != nil {
			return blocks
		}
		return mobileToolAppend(blocks, "コマンド", mobileToolBlockText, args.Command, false)
	case "edit":
		var args struct {
			Path    string `json:"path"`
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		}
		if json.Unmarshal(raw, &args) != nil {
			return blocks
		}
		return mobileToolAppend(blocks, "変更: "+args.Path, mobileToolBlockDiff, mobileToolDiff(args.OldText, args.NewText), false)
	case "write":
		var args struct {
			Content string `json:"content"`
		}
		if json.Unmarshal(raw, &args) != nil {
			return blocks
		}
		return mobileToolAppend(blocks, "書き込む内容", mobileToolBlockText, args.Content, false)
	case "claude_code":
		return mobileToolClaudeCodeBlocks(blocks, raw)
	case "read", "grep", "glob", "SkillUse", "ViewImage", "SubagentStart", "SubagentSend",
		"SendParent", "Finish", "SubagentCancel", "SubagentApprove":
		return blocks
	}
	if text, ok := mobileToolJSON(raw); ok {
		blocks = mobileToolAppend(blocks, "引数", mobileToolBlockText, text, false)
	}
	return blocks
}

// mobileToolClaudeCodeBlocks builds the argument blocks of a claude_code call
// from its reported input.
func mobileToolClaudeCodeBlocks(blocks []mobileToolBlock, raw jsontext.Value) []mobileToolBlock {
	var args observed.Arguments
	if json.Unmarshal(raw, &args) != nil {
		return blocks
	}
	switch args.Tool {
	case "Edit":
		var input struct {
			FilePath  string `json:"file_path"`
			OldString string `json:"old_string"`
			NewString string `json:"new_string"`
		}
		if json.Unmarshal(args.Input, &input) != nil {
			return blocks
		}
		return mobileToolAppend(blocks, "変更: "+input.FilePath, mobileToolBlockDiff, mobileToolDiff(input.OldString, input.NewString), false)
	case "MultiEdit":
		var input struct {
			FilePath string `json:"file_path"`
			Edits    []struct {
				OldString string `json:"old_string"`
				NewString string `json:"new_string"`
			} `json:"edits"`
		}
		if json.Unmarshal(args.Input, &input) != nil {
			return blocks
		}
		var lines []string
		for index, edit := range input.Edits {
			lines = append(lines, fmt.Sprintf("@@ %d/%d @@", index+1, len(input.Edits)))
			lines = append(lines, mobileToolDiffLines(edit.OldString, edit.NewString)...)
		}
		return mobileToolAppend(blocks, "変更: "+input.FilePath, mobileToolBlockDiff, strings.Join(lines, "\n"), false)
	case "Write":
		var input struct {
			Content string `json:"content"`
		}
		if json.Unmarshal(args.Input, &input) != nil {
			return blocks
		}
		return mobileToolAppend(blocks, "書き込む内容", mobileToolBlockText, input.Content, false)
	case "NotebookEdit":
		var input struct {
			NewSource string `json:"new_source"`
		}
		if json.Unmarshal(args.Input, &input) != nil {
			return blocks
		}
		return mobileToolAppend(blocks, "書き込む内容", mobileToolBlockText, input.NewSource, false)
	case "Bash":
		var input struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(args.Input, &input) != nil {
			return blocks
		}
		return mobileToolAppend(blocks, "コマンド", mobileToolBlockText, input.Command, false)
	}
	// Another reported tool shows its input alone, never the whole call.
	if text, ok := mobileToolJSON(args.Input); ok {
		blocks = mobileToolAppend(blocks, "引数", mobileToolBlockText, text, false)
	}
	return blocks
}

// mobileToolDiff renders old lines with "-" and new lines with "+".
func mobileToolDiff(oldText, newText string) string {
	return strings.Join(mobileToolDiffLines(oldText, newText), "\n")
}

func mobileToolDiffLines(oldText, newText string) []string {
	lines := mobileToolSignedLines('-', oldText)
	return append(lines, mobileToolSignedLines('+', newText)...)
}

func mobileToolSignedLines(sign byte, text string) []string {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	out := make([]string, len(lines))
	for index, line := range lines {
		out[index] = string(sign) + line
	}
	return out
}

// mobileToolJSON re-indents one raw JSON value without changing its members.
func mobileToolJSON(value jsontext.Value) (string, bool) {
	if len(value) == 0 || !value.IsValid() {
		return "", false
	}
	indented := value.Clone()
	if err := indented.Indent(jsontext.WithIndent("  ")); err != nil {
		return "", false
	}
	return string(indented), true
}

// mobileToolOperationBlocks builds the blocks of one operation, which come
// after the argument blocks.
func mobileToolOperationBlocks(blocks []mobileToolBlock, op operation.Operation) []mobileToolBlock {
	switch op.Type {
	case operation.TypeShell:
		blocks = mobileToolShellBlocks(blocks, op)
	case operation.TypeRemoteJob:
		blocks = mobileToolRemoteJobBlocks(blocks, op)
	case operation.TypeValue:
		blocks = mobileToolValueBlocks(blocks, op)
	case operation.TypeSkillUse:
		blocks = mobileToolSkillUseBlocks(blocks, op)
	case operation.TypeViewImage:
		blocks = mobileToolViewImageBlocks(blocks, op)
	}
	if op.Denial != nil {
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, op.Denial.Error(), false)
	}
	return blocks
}

// mobileToolShellBlocks shows captured output and a non-zero exit code.
func mobileToolShellBlocks(blocks []mobileToolBlock, op operation.Operation) []mobileToolBlock {
	state, err := operation.DecodeShellState(op)
	if err != nil {
		var value struct{ TerminalError string }
		if json.Unmarshal(op.State, &value) == nil && value.TerminalError != "" {
			blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, value.TerminalError, false)
		}
		return blocks
	}
	if state.Result != nil {
		blocks = mobileToolAppend(blocks, "出力", mobileToolBlockText, state.Result.Out, state.OutTruncated)
		blocks = mobileToolAppend(blocks, "エラー出力", mobileToolBlockText, state.Result.Err, state.ErrTruncated)
		if state.Result.ExitCode != 0 {
			blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, "終了コード: "+strconv.Itoa(state.Result.ExitCode), false)
		}
		return blocks
	}
	if state.TerminalError != "" {
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, state.TerminalError, false)
	}
	return blocks
}

// mobileToolRemoteJobBlocks picks the blocks of one remote job by its plan.
func mobileToolRemoteJobBlocks(blocks []mobileToolBlock, op operation.Operation) []mobileToolBlock {
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return blocks
	}
	switch state.Plan.Type {
	case native.PlanType:
		return mobileToolNativeBlocks(blocks, state)
	case subagent.PlanType:
		return mobileToolSubagentBlocks(blocks, state)
	case ast.PlanType, lsp.PlanType, dap.PlanType:
		return mobileToolHandleBlocks(blocks, state)
	}
	return blocks
}

// mobileToolNativeBlocks shows file contents and matches, and the failure code.
func mobileToolNativeBlocks(blocks []mobileToolBlock, state operation.RemoteJobState) []mobileToolBlock {
	var request native.Request
	if json.Unmarshal(state.Plan.Data, &request) != nil {
		return blocks
	}
	var result native.Result
	if len(state.Handle) == 0 || json.Unmarshal(state.Handle, &result) != nil {
		return blocks
	}
	switch request.Action {
	case "read":
		if result.Code == "binary" {
			blocks = mobileToolAppend(blocks, "内容", mobileToolBlockText, "バイナリファイルです", false)
		} else {
			blocks = mobileToolAppend(blocks, "内容", mobileToolBlockText, result.Content, result.Truncated)
		}
	case "grep", "glob":
		lines := make([]string, 0, len(result.Matches))
		for _, match := range result.Matches {
			if request.Action == "glob" {
				lines = append(lines, match.Path)
			} else {
				lines = append(lines, fmt.Sprintf("%s:%d: %s", match.Path, match.Line, match.Text))
			}
		}
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, strings.Join(lines, "\n"), result.Truncated)
	}
	switch result.Code {
	case "", "ok", "applied", "binary", "no_match":
	default:
		text := "結果コード: " + result.Code
		if result.Reason != "" {
			text += " (" + string(result.Reason) + ")"
		}
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, text, false)
	}
	return blocks
}

// mobileToolSubagentBlocks shows the plan text and the finish report of a
// child. It never reads configuration, runtime or any other plan member.
func mobileToolSubagentBlocks(blocks []mobileToolBlock, state operation.RemoteJobState) []mobileToolBlock {
	var plan struct {
		Action string
		Text   string
		Result *sessionstore.FinishResult
	}
	readPlan := len(state.Plan.Data) > 0 && json.Unmarshal(state.Plan.Data, &plan) == nil
	reported := false
	if readPlan {
		switch plan.Action {
		case "start":
			blocks = mobileToolAppend(blocks, "依頼", mobileToolBlockText, plan.Text, false)
			if result, ok := mobileToolFinish(state.Handle); ok {
				blocks = mobileToolAppend(blocks, "終了報告", mobileToolBlockText, mobileToolFinishText(result), false)
				reported = true
			}
		case "send", "parent":
			blocks = mobileToolAppend(blocks, "メッセージ", mobileToolBlockText, plan.Text, false)
		case "finish":
			if plan.Result != nil {
				blocks = mobileToolAppend(blocks, "終了報告", mobileToolBlockText, mobileToolFinishText(plan.Result), false)
				reported = true
			}
		}
	}
	if state.TerminalError != "" {
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, state.TerminalError, false)
	} else if !reported {
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, state.TerminalResult, false)
	}
	return blocks
}

// mobileToolFinish reads the finish report of a child handle and nothing else.
func mobileToolFinish(handle jsontext.Value) (*sessionstore.FinishResult, bool) {
	if len(handle) == 0 {
		return nil, false
	}
	var value struct {
		Finish *sessionstore.FinishRecord
	}
	if json.Unmarshal(handle, &value) != nil || value.Finish == nil {
		return nil, false
	}
	return &value.Finish.Result, true
}

// mobileToolFinishText writes a finish report as one line per member.
func mobileToolFinishText(result *sessionstore.FinishResult) string {
	lines := []string{"状態: " + result.Status, "要約: " + result.Summary}
	if len(result.ChangedFiles) > 0 {
		lines = append(lines, "変更したファイル: "+strings.Join(result.ChangedFiles, ", "))
	}
	if len(result.Tests) > 0 {
		lines = append(lines, "テスト: "+strings.Join(result.Tests, "; "))
	}
	if len(result.Blockers) > 0 {
		lines = append(lines, "支障: "+strings.Join(result.Blockers, "; "))
	}
	return strings.Join(lines, "\n")
}

// mobileToolHandleBlocks shows a typed AST, LSP or DAP result as JSON. The Host
// does not truncate it, so 5.5 bounds it.
func mobileToolHandleBlocks(blocks []mobileToolBlock, state operation.RemoteJobState) []mobileToolBlock {
	if len(state.Handle) > 0 {
		if text, ok := mobileToolJSON(state.Handle); ok {
			var value struct {
				Truncated bool `json:"truncated"`
			}
			_ = json.Unmarshal(state.Handle, &value)
			blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, text, value.Truncated)
		}
	}
	if state.TerminalError != "" {
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, state.TerminalError, false)
	}
	return blocks
}

// mobileToolValueBlocks shows the content a bridge tool reported.
func mobileToolValueBlocks(blocks []mobileToolBlock, op operation.Operation) []mobileToolBlock {
	value, err := operation.DecodeValue(op)
	if err != nil {
		return blocks
	}
	var result struct {
		Content string `json:"content"`
	}
	if json.Unmarshal(value, &result) != nil {
		return blocks
	}
	return mobileToolAppend(blocks, "結果", mobileToolBlockText, result.Content, false)
}

// mobileToolSkillUseBlocks shows the instructions a skill read.
func mobileToolSkillUseBlocks(blocks []mobileToolBlock, op operation.Operation) []mobileToolBlock {
	state, err := operation.DecodeSkillUse(op)
	if err != nil {
		return blocks
	}
	blocks = mobileToolAppend(blocks, "内容", mobileToolBlockText, string(state.Content), false)
	if state.TerminalError != "" {
		blocks = mobileToolAppend(blocks, "結果", mobileToolBlockText, state.TerminalError, false)
	}
	return blocks
}

// mobileToolViewImageBlocks shows the size and format, never the image.
func mobileToolViewImageBlocks(blocks []mobileToolBlock, op operation.Operation) []mobileToolBlock {
	state, err := operation.DecodeViewImageState(op)
	if err != nil || state.Result == nil {
		return blocks
	}
	if state.Result.Error != "" {
		return mobileToolAppend(blocks, "結果", mobileToolBlockText, state.Result.Error, false)
	}
	text := fmt.Sprintf("%d×%d %s", state.Result.OriginalWidth, state.Result.OriginalHeight, state.Result.OriginalMIMEType)
	return mobileToolAppend(blocks, "結果", mobileToolBlockText, text, false)
}
