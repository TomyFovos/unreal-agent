//go:build linux || darwin

package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/ast"
	"github.com/unreallabsai/unreal-agent/harness/dap"
	"github.com/unreallabsai/unreal-agent/harness/lsp"
	"github.com/unreallabsai/unreal-agent/harness/mutation"
	"github.com/unreallabsai/unreal-agent/harness/native"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// mobileTestToolsBlock is one expected block of a detail (5.3, 5.4).
type mobileTestToolsBlock struct {
	title     string
	kind      string
	text      string
	truncated bool
}

func mobileTestToolsCheck(t *testing.T, got []mobileToolBlock, want []mobileTestToolsBlock) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("blocks = %v, want %d blocks %v", mobileTestToolsTitles(got), len(want), mobileTestToolsWantTitles(want))
	}
	for index := range want {
		block := got[index]
		if block.Title != want[index].title {
			t.Errorf("block %d: title = %q, want %q", index, block.Title, want[index].title)
		}
		if block.Kind != want[index].kind {
			t.Errorf("block %d: kind = %q, want %q", index, block.Kind, want[index].kind)
		}
		if block.Text != want[index].text {
			t.Errorf("block %d: text = %q, want %q", index, block.Text, want[index].text)
		}
		if block.Truncated != want[index].truncated {
			t.Errorf("block %d: truncated = %v, want %v", index, block.Truncated, want[index].truncated)
		}
	}
}

func mobileTestToolsTitles(blocks []mobileToolBlock) []string {
	titles := make([]string, len(blocks))
	for index, block := range blocks {
		titles[index] = block.Title
	}
	return titles
}

func mobileTestToolsWantTitles(want []mobileTestToolsBlock) []string {
	titles := make([]string, len(want))
	for index, block := range want {
		titles[index] = block.title
	}
	return titles
}

// mobileTestToolsRefute checks that no title or text holds one of the values.
func mobileTestToolsRefute(t *testing.T, blocks []mobileToolBlock, values ...string) {
	t.Helper()
	for _, block := range blocks {
		for _, value := range values {
			if strings.Contains(block.Title+block.Text, value) {
				t.Errorf("block %q holds %q: %q", block.Title, value, block.Text)
			}
		}
	}
}

// mobileTestToolsShell builds a shell operation with the given result (4.2).
func mobileTestToolsShell(t *testing.T, result *operation.ShellResult, outTruncated, errTruncated bool, terminalError string) operation.Operation {
	t.Helper()
	state := operation.ShellState{
		Input:         operation.ShellInput{Command: "go test ./...", Shell: "/bin/sh", Directory: "/workspace"},
		BaseDirectory: "/workspace",
		Result:        result,
		OutTruncated:  outTruncated,
		ErrTruncated:  errTruncated,
		TerminalError: terminalError,
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal shell state: %v", err)
	}
	return operation.Operation{
		ID:              "op-shell",
		Type:            operation.TypeShell,
		Version:         operation.VersionShell,
		Status:          operation.StatusCompleted,
		MaxOutputLength: operation.DefaultMaxOutputLength,
		State:           data,
		ToolName:        "Bash",
	}
}

// mobileTestToolsRemoteJob builds a remote job operation from a plan and handle.
func mobileTestToolsRemoteJob(t *testing.T, planType operation.RemoteJobPlanType, plan, handle any, terminalError, terminalResult string) operation.Operation {
	t.Helper()
	planData, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	var handleData jsontext.Value
	if handle != nil {
		encoded, err := json.Marshal(handle)
		if err != nil {
			t.Fatalf("marshal handle: %v", err)
		}
		handleData = encoded
	}
	state, err := json.Marshal(operation.RemoteJobState{
		Plan:           operation.RemoteJobPlan{Type: planType, Version: 1, Data: planData},
		Handle:         handleData,
		TerminalError:  terminalError,
		TerminalResult: terminalResult,
	})
	if err != nil {
		t.Fatalf("marshal remote job state: %v", err)
	}
	return operation.Operation{
		ID:              "op-remote",
		Type:            operation.TypeRemoteJob,
		Version:         operation.VersionRemoteJob,
		Status:          operation.StatusCompleted,
		MaxOutputLength: operation.DefaultMaxOutputLength,
		State:           state,
	}
}

// mobileTestToolsNative builds a native file operation with the given result.
func mobileTestToolsNative(t *testing.T, action string, result native.Result) operation.Operation {
	t.Helper()
	plan := native.Request{Version: native.Version, Action: action, Path: "/workspace/a.go"}
	return mobileTestToolsRemoteJob(t, native.PlanType, plan, result, "", "")
}

// J2: several operations of one call merge with the order of 5.1.
func TestMobileToolsStatusMergesOperations(t *testing.T) {
	cases := []struct {
		name     string
		statuses []operation.Status
		want     operation.Status
	}{
		{"failed wins", []operation.Status{operation.StatusCanceled, operation.StatusFailed, operation.StatusCompleted}, operation.StatusFailed},
		{"failed last", []operation.Status{operation.StatusReady, operation.StatusFailed}, operation.StatusFailed},
		{"canceled beats ready", []operation.Status{operation.StatusReady, operation.StatusCanceled}, operation.StatusCanceled},
		{"canceling beats ready", []operation.Status{operation.StatusReady, operation.StatusCanceling}, operation.StatusCanceling},
		{"canceling beats later ready", []operation.Status{operation.StatusCanceling, operation.StatusReady}, operation.StatusCanceling},
		{"ready beats awaiting", []operation.Status{operation.StatusAwaiting, operation.StatusReady}, operation.StatusReady},
		{"awaiting beats completed", []operation.Status{operation.StatusCompleted, operation.StatusAwaiting}, operation.StatusAwaiting},
		{"completed only", []operation.Status{operation.StatusCompleted, operation.StatusCompleted}, operation.StatusCompleted},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			operations := make([]operation.Operation, len(test.statuses))
			ids := make([]operation.ID, len(test.statuses))
			for index, status := range test.statuses {
				id := operation.ID("op-" + string(rune('a'+index)))
				ids[index] = id
				operations[index] = operation.Operation{ID: id, Status: status}
			}
			// An operation of another call must not change the status.
			operations = append(operations, operation.Operation{ID: "other", Status: operation.StatusFailed})
			call := tui.Receipt{Operations: ids, Status: operation.StatusCompleted}
			got := mobileToolCallStatus(call, operations, permission.ModeSnapshot{})
			if got != test.want {
				t.Errorf("status = %q, want %q", got, test.want)
			}
		})
	}
}

// J4: operations missing from the snapshot keep the recorded status.
func TestMobileToolsStatusKeepsRecordedWithoutSnapshot(t *testing.T) {
	call := tui.Receipt{Operations: []operation.ID{"op-a", "op-b"}, Status: operation.StatusFailed}
	if got := mobileToolCallStatus(call, nil, permission.ModeSnapshot{}); got != operation.StatusFailed {
		t.Errorf("without operations: status = %q, want failed", got)
	}
	operations := []operation.Operation{{ID: "op-a", Status: operation.StatusReady}}
	if got := mobileToolCallStatus(call, operations, permission.ModeSnapshot{}); got != operation.StatusReady {
		t.Errorf("with one operation: status = %q, want ready", got)
	}
}

// J3: the pending approval of one of the call's operations is approval (5.1).
func TestMobileToolsStatusApproval(t *testing.T) {
	operations := []operation.Operation{
		{ID: "op-a", Status: operation.StatusAwaiting},
		{ID: "op-b", Status: operation.StatusAwaiting},
	}
	call := tui.Receipt{Operations: []operation.ID{"op-a", "op-b"}, Status: operation.StatusAwaiting}
	pending := permission.ModeSnapshot{Pending: []permission.Pending{{ID: "op-b", Tool: "Bash"}}}
	if got := mobileToolCallStatus(call, operations, pending); got != mobileStatusApproval {
		t.Errorf("status = %q, want approval", got)
	}
	other := permission.ModeSnapshot{Pending: []permission.Pending{{ID: "op-c", Tool: "Bash"}}}
	if got := mobileToolCallStatus(call, operations, other); got != operation.StatusAwaiting {
		t.Errorf("with another pending ID: status = %q, want awaiting", got)
	}
	// The Host keeps an operation ready while it waits for the approval (5.1).
	ready := []operation.Operation{{ID: "op-a", Status: operation.StatusReady}}
	readyPending := permission.ModeSnapshot{Pending: []permission.Pending{{ID: "op-a", Tool: "Bash"}}}
	if got := mobileToolCallStatus(tui.Receipt{Operations: []operation.ID{"op-a"}}, ready, readyPending); got != mobileStatusApproval {
		t.Errorf("ready call: status = %q, want approval", got)
	}
	// A completed call keeps completed, even with a matching pending ID.
	completed := []operation.Operation{{ID: "op-a", Status: operation.StatusCompleted}}
	if got := mobileToolCallStatus(tui.Receipt{Operations: []operation.ID{"op-a"}}, completed, readyPending); got != operation.StatusCompleted {
		t.Errorf("completed call: status = %q, want completed", got)
	}
}

// J7: Bash details are the command, the output, the errors and the exit code.
func TestMobileToolsBashBlocks(t *testing.T) {
	arguments := `{"command":"go test ./..."}`
	result := &operation.ShellResult{Out: "ok  pkg\n", Err: "warning: x\n", ExitCode: 1}
	blocks := mobileToolBlocks("Bash", arguments, []operation.Operation{
		mobileTestToolsShell(t, result, true, false, ""),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"コマンド", "text", "go test ./...", false},
		{"出力", "text", "ok  pkg\n", true},
		{"エラー出力", "text", "warning: x\n", false},
		{"結果", "text", "終了コード: 1", false},
	})

	zero := &operation.ShellResult{Out: "ok  pkg\n"}
	blocks = mobileToolBlocks("Bash", arguments, []operation.Operation{
		mobileTestToolsShell(t, zero, false, true, ""),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"コマンド", "text", "go test ./...", false},
		{"出力", "text", "ok  pkg\n", false},
	})

	blocks = mobileToolBlocks("Bash", arguments, []operation.Operation{
		mobileTestToolsShell(t, nil, false, false, "shell start failed"),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"コマンド", "text", "go test ./...", false},
		{"結果", "text", "shell start failed", false},
	})
}

// J8: edit and write details, and the failure code of a refused edit.
func TestMobileToolsEditAndWriteBlocks(t *testing.T) {
	edit := `{"path":"/workspace/a.go","old_text":"old\nsecond\n","new_text":"new\n"}`
	blocks := mobileToolBlocks("edit", edit, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"変更: /workspace/a.go", "diff", "-old\n-second\n+new", false},
	})

	write := `{"path":"/workspace/a.go","content":"hello\nworld"}`
	blocks = mobileToolBlocks("write", write, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"書き込む内容", "text", "hello\nworld", false},
	})

	failed := native.Result{Version: native.Version, Code: "stale", Reason: mutation.ReasonRevisionConflict}
	blocks = mobileToolBlocks("edit", edit, []operation.Operation{
		mobileTestToolsNative(t, "edit", failed),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"変更: /workspace/a.go", "diff", "-old\n-second\n+new", false},
		{"結果", "text", "結果コード: stale (revision_conflict)", false},
	})
}

// J9: read, grep and glob details, including the truncation and the failure code.
func TestMobileToolsNativeFileBlocks(t *testing.T) {
	blocks := mobileToolBlocks("read", "", []operation.Operation{
		mobileTestToolsNative(t, "read", native.Result{Version: native.Version, Code: "ok", Content: "package main\n", Truncated: true}),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"内容", "text", "package main\n", true},
	})

	grep := native.Result{Version: native.Version, Code: "ok", Matches: []native.Match{
		{Path: "a.go", Line: 3, Text: "hit"},
		{Path: "b.go", Line: 9, Text: "other"},
	}}
	blocks = mobileToolBlocks("grep", "", []operation.Operation{mobileTestToolsNative(t, "grep", grep)}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "a.go:3: hit\nb.go:9: other", false},
	})

	glob := native.Result{Version: native.Version, Code: "ok", Matches: []native.Match{{Path: "a.go"}, {Path: "b.go"}}}
	blocks = mobileToolBlocks("glob", "", []operation.Operation{mobileTestToolsNative(t, "glob", glob)}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "a.go\nb.go", false},
	})

	missing := native.Result{Version: native.Version, Code: "not_found", Reason: mutation.ReasonTargetUnavailable}
	blocks = mobileToolBlocks("read", "", []operation.Operation{mobileTestToolsNative(t, "read", missing)}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "結果コード: not_found (target_unavailable)", false},
	})

	blocks = mobileToolBlocks("read", "", []operation.Operation{
		mobileTestToolsNative(t, "read", native.Result{Version: native.Version, Code: "binary"}),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"内容", "text", "バイナリファイルです", false},
	})

	blocks = mobileToolBlocks("grep", "", []operation.Operation{
		mobileTestToolsNative(t, "grep", native.Result{Version: native.Version, Code: "no_match"}),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, nil)
}

// J10: the reported claude_code tools, the other arguments, and the recorded error.
func TestMobileToolsClaudeCodeBlocks(t *testing.T) {
	edit := `{"tool":"Edit","input":{"file_path":"a.go","old_string":"old","new_string":"new"}}`
	blocks := mobileToolBlocks("claude_code", edit, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"変更: a.go", "diff", "-old\n+new", false},
	})

	multi := `{"tool":"MultiEdit","input":{"file_path":"a.go","edits":[{"old_string":"a","new_string":"b"},{"old_string":"c","new_string":"d"}]}}`
	blocks = mobileToolBlocks("claude_code", multi, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"変更: a.go", "diff", "@@ 1/2 @@\n-a\n+b\n@@ 2/2 @@\n-c\n+d", false},
	})

	write := `{"tool":"Write","input":{"file_path":"a.go","content":"body"}}`
	blocks = mobileToolBlocks("claude_code", write, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"書き込む内容", "text", "body", false},
	})

	notebook := `{"tool":"NotebookEdit","input":{"notebook_path":"a.ipynb","new_source":"cell"}}`
	blocks = mobileToolBlocks("claude_code", notebook, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"書き込む内容", "text", "cell", false},
	})

	bash := `{"tool":"Bash","input":{"command":"ls -la"}}`
	blocks = mobileToolBlocks("claude_code", bash, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"コマンド", "text", "ls -la", false},
	})

	other := `{"tool":"Grep","input":{"pattern":"needle"}}`
	blocks = mobileToolBlocks("claude_code", other, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"引数", "text", "{\n  \"pattern\": \"needle\"\n}", false},
	})

	spec, err := operation.NewValueSpec(jsontext.Value(`{"tool":"Bash","content":"the output"}`))
	if err != nil {
		t.Fatalf("value spec: %v", err)
	}
	value := operation.Operation{
		ID:      "op-value",
		Type:    spec.Type,
		Version: spec.Version,
		Status:  operation.StatusCompleted,
		State:   spec.State,
	}
	blocks = mobileToolBlocks("claude_code", "", []operation.Operation{value}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "the output", false},
	})

	// A failed call has no operation; its text comes from the record (5.4).
	failure := tool.CallStatus{Error: "claude_code failed: provider refused"}
	blocks = mobileToolBlocks("claude_code", bash, nil, failure)
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"コマンド", "text", "ls -la", false},
		{"結果", "text", "claude_code failed: provider refused", false},
	})
}

// J11: AST, LSP and DAP results stay JSON, SkillUse shows its content, and
// ViewImage shows the size and format without the image.
func TestMobileToolsStructuredBlocks(t *testing.T) {
	astHandle := jsontext.Value(`{"version":1,"code":"invalid_query","count":0,"truncated":true}`)
	blocks := mobileToolBlocks("ast_grep", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, ast.PlanType, map[string]any{"version": 1, "language": "go"}, astHandle, "", ""),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "{\n  \"version\": 1,\n  \"code\": \"invalid_query\",\n  \"count\": 0,\n  \"truncated\": true\n}", true},
	})

	lspHandle := jsontext.Value(`{"version":1,"code":"unsupported","message":"no server"}`)
	blocks = mobileToolBlocks("LSP", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, lsp.PlanType, map[string]any{"action": "hover", "language": "go"}, lspHandle, "", ""),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "{\n  \"version\": 1,\n  \"code\": \"unsupported\",\n  \"message\": \"no server\"\n}", false},
	})

	dapHandle := jsontext.Value(`{"version":1,"command":"stackTrace","status":"stopped","truncated":true}`)
	blocks = mobileToolBlocks("DAP", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, dap.PlanType, map[string]any{"command": "stackTrace"}, dapHandle, "", ""),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "{\n  \"version\": 1,\n  \"command\": \"stackTrace\",\n  \"status\": \"stopped\",\n  \"truncated\": true\n}", true},
	})

	// A terminal error is a second result, and the terminal result stays out.
	blocks = mobileToolBlocks("LSP", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, lsp.PlanType, map[string]any{"action": "hover"}, lspHandle, "lsp failed", "raw result"),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "{\n  \"version\": 1,\n  \"code\": \"unsupported\",\n  \"message\": \"no server\"\n}", false},
		{"結果", "text", "lsp failed", false},
	})
	mobileTestToolsRefute(t, blocks, "raw result")

	skill, err := json.Marshal(operation.SkillUseState{Path: "/skills/x/SKILL.md", Content: []byte("説明の文")})
	if err != nil {
		t.Fatalf("marshal skill state: %v", err)
	}
	blocks = mobileToolBlocks("SkillUse", "", []operation.Operation{{
		ID:      "op-skill",
		Type:    operation.TypeSkillUse,
		Version: operation.VersionSkillUse,
		Status:  operation.StatusCompleted,
		State:   skill,
	}}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"内容", "text", "説明の文", false},
	})

	image, err := json.Marshal(operation.ViewImageState{
		Path:   "/workspace/p.png",
		Config: operation.ViewImageConfig{MaxSize: 1, MaxHeight: 1, MaxWidth: 1},
		Result: &operation.ViewImageResult{
			Content:          "iVBORw0KGgoAAAANSUhEUg==",
			OriginalWidth:    640,
			OriginalHeight:   480,
			OriginalMIMEType: "image/png",
		},
	})
	if err != nil {
		t.Fatalf("marshal view-image state: %v", err)
	}
	blocks = mobileToolBlocks("ViewImage", "", []operation.Operation{{
		ID:      "op-image",
		Type:    operation.TypeViewImage,
		Version: operation.VersionViewImage,
		Status:  operation.StatusCompleted,
		State:   image,
	}}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "640×480 image/png", false},
	})
	mobileTestToolsRefute(t, blocks, "iVBORw0KGgo", "base64")
}

// J12: a child's request and finish report, a message, and the receipt text.
// Configuration and runtime members never reach a block.
func TestMobileToolsSubagentBlocks(t *testing.T) {
	secretPlan := func(action string, extra map[string]any) map[string]any {
		plan := map[string]any{
			"Version":  1,
			"Action":   action,
			"ParentID": "parent",
			"Configuration": map[string]any{
				"Workspace": "/workspace",
				"Runtime":   map[string]any{"provider": "claude-code", "marker": "configuration-marker"},
				"Policy":    map[string]any{"mode": "read-only", "marker": "policy-marker"},
			},
			"RuntimeOverride": map[string]any{"Provider": "claude-code", "Marker": "runtime-marker"},
		}
		for key, value := range extra {
			plan[key] = value
		}
		return plan
	}
	finish := map[string]any{
		"Version":     1,
		"OperationID": "child-finish",
		"Result": map[string]any{
			"Status":       "completed",
			"Summary":      "全部終わった",
			"ChangedFiles": []string{"a.go", "b.go"},
			"Tests":        []string{"go test ./..."},
			"Blockers":     []string{},
		},
	}
	handle := map[string]any{"Version": 1, "ParentID": "parent", "Finish": finish}

	blocks := mobileToolBlocks("SubagentStart", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, subagent.PlanType, secretPlan("start", map[string]any{"Text": "子に頼む文"}), handle, "", "child summary"),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"依頼", "text", "子に頼む文", false},
		{"終了報告", "text", "状態: completed\n要約: 全部終わった\n変更したファイル: a.go, b.go\nテスト: go test ./...", false},
	})
	mobileTestToolsRefute(t, blocks, "configuration-marker", "policy-marker", "runtime-marker", "Configuration", "RuntimeOverride")

	// A running child has no finish report; its summary is the result then.
	blocks = mobileToolBlocks("SubagentStart", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, subagent.PlanType, secretPlan("start", map[string]any{"Text": "子に頼む文"}), nil, "", "child summary"),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"依頼", "text", "子に頼む文", false},
		{"結果", "text", "child summary", false},
	})

	blocks = mobileToolBlocks("SubagentSend", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, subagent.PlanType, secretPlan("send", map[string]any{"Text": "メッセージです"}), nil, "", "Subagent send acknowledged"),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"メッセージ", "text", "メッセージです", false},
		{"結果", "text", "Subagent send acknowledged", false},
	})
	mobileTestToolsRefute(t, blocks, "configuration-marker", "policy-marker", "runtime-marker")

	blocks = mobileToolBlocks("SendParent", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, subagent.PlanType, secretPlan("parent", map[string]any{"Text": "親への文"}), nil, "", "Subagent parent acknowledged"),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"メッセージ", "text", "親への文", false},
		{"結果", "text", "Subagent parent acknowledged", false},
	})

	// Finish reports the plan's own result and hides the receipt text.
	finishPlan := secretPlan("finish", map[string]any{"Result": map[string]any{
		"Status": "failed", "Summary": "できなかった", "Blockers": []string{"止まった", "足りない"},
	}})
	blocks = mobileToolBlocks("Finish", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, subagent.PlanType, finishPlan, nil, "", "Finish recorded"),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"終了報告", "text", "状態: failed\n要約: できなかった\n支障: 止まった; 足りない", false},
	})

	// A send to an ended child ends in the result text.
	blocks = mobileToolBlocks("SubagentSend", "", []operation.Operation{
		mobileTestToolsRemoteJob(t, subagent.PlanType, secretPlan("send", map[string]any{"Text": "late"}), nil, "", "Child op-1 has ended; message not delivered"),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"メッセージ", "text", "late", false},
		{"結果", "text", "Child op-1 has ended; message not delivered", false},
	})
}

// J13: unknown arguments and unknown operations still answer, with no blocks.
func TestMobileToolsUnknownBlocks(t *testing.T) {
	blocks := mobileToolBlocks("Bash", "{not json", nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, nil)
	if blocks == nil {
		t.Fatal("blocks = nil, want an empty slice")
	}
	data, err := json.Marshal(blocks)
	if err != nil {
		t.Fatalf("marshal blocks: %v", err)
	}
	if string(data) != "[]" {
		t.Errorf("blocks JSON = %s, want []", data)
	}

	unknown := operation.Operation{ID: "op-unknown", Type: "mystery", Version: 1, State: jsontext.Value(`{"x":1}`)}
	blocks = mobileToolBlocks("mystery", `{"query":"x"}`, []operation.Operation{unknown}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"引数", "text", "{\n  \"query\": \"x\"\n}", false},
	})

	// A remote job with an unknown plan shows nothing, and a malformed value
	// operation does not break the answer.
	remote := mobileTestToolsRemoteJob(t, "mystery_plan", map[string]any{"x": 1}, map[string]any{"y": 2}, "", "")
	blocks = mobileToolBlocks("mystery", "", []operation.Operation{remote}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, nil)
}

// J14: titles, texts, JSON members and reasons lose credential-shaped text,
// including a secret split by color sequences.
func TestMobileToolsRedaction(t *testing.T) {
	// Credential-shaped text is built at run time so this file holds none.
	key := "api" + "_key"
	value := "abcdef123456"
	blocks := mobileToolBlocks("mystery", `{"`+key+`":"`+value+`"}`, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"引数", "text", "{\n  \"[REDACTED]\n}", false},
	})
	mobileTestToolsRefute(t, blocks, value)

	// A title loses credential-shaped text too.
	prefix := "sk" + "-"
	edit := `{"path":"/tmp/` + prefix + `abcdefghijklmno.go","old_text":"a","new_text":"b"}`
	blocks = mobileToolBlocks("edit", edit, nil, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"変更: /tmp/[REDACTED].go", "diff", "-a\n+b", false},
	})
	mobileTestToolsRefute(t, blocks, prefix+"abcdefghijklmno")

	// A color sequence splits the secret; 5.5 cleans before it redacts.
	output := "tok" + "\x1b[31m" + "en=splitvalue123\n"
	blocks = mobileToolBlocks("Bash", "", []operation.Operation{
		mobileTestToolsShell(t, &operation.ShellResult{Out: output}, false, false, ""),
	}, tool.CallStatus{})
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"出力", "text", "[REDACTED]\n", false},
	})

	// A reason is treated before it is bounded (5.3, 5.5).
	reasonText := "author" + "ization: " + "Bear" + "er " + "abcdefgh"
	reason := tool.CallStatus{Error: reasonText}
	blocks = mobileToolBlocks("mystery", "", nil, reason)
	mobileTestToolsCheck(t, blocks, []mobileTestToolsBlock{
		{"結果", "text", "[REDACTED]", false},
	})
	if got := mobileToolReason(reasonText); got != "[REDACTED]" {
		t.Errorf("reason = %q, want [REDACTED]", got)
	}
}

// J15: control characters and color sequences go, newlines and tabs stay.
func TestMobileToolsTextClean(t *testing.T) {
	text, truncated := mobileToolText("a\x00b\x1b[31mc\x1b[0m\x07d\r\n\te")
	if text != "abcd\n\te" {
		t.Errorf("text = %q, want %q", text, "abcd\n\te")
	}
	if truncated {
		t.Error("truncated = true, want false")
	}

	text, _ = mobileToolText("ok\xffnot")
	if !utf8.ValidString(text) {
		t.Errorf("text = %q, want valid UTF-8", text)
	}
	if text != "ok\uFFFDnot" {
		t.Errorf("text = %q, want %q", text, "ok\uFFFDnot")
	}
}

// J16: a text over 64 KiB keeps both ends with one omitted line, never cutting
// a character, and a reason stops at 4 KiB.
func TestMobileToolsTextLimit(t *testing.T) {
	value := strings.Repeat("あ", 30000)
	text, truncated := mobileToolText(value)
	if !truncated {
		t.Fatal("truncated = false, want true")
	}
	if !utf8.ValidString(text) {
		t.Error("text is not valid UTF-8")
	}
	if !strings.Contains(text, "… 24468 バイト省略 …") {
		t.Errorf("text does not hold the omitted line: %q", text[32700:32850])
	}
	if !strings.HasPrefix(text, value[:32766]) {
		t.Error("text does not keep the first 32766 bytes")
	}
	if !strings.HasSuffix(text, value[57234:]) {
		t.Error("text does not keep the last bytes")
	}

	short, truncated := mobileToolText(value[:99])
	if truncated || short != value[:99] {
		t.Errorf("short text = %q, truncated %v", short, truncated)
	}

	if got := mobileToolReason(strings.Repeat("a", 5000)); len(got) != 4096 {
		t.Errorf("reason length = %d, want 4096", len(got))
	}
	reason := mobileToolReason(strings.Repeat("あ", 3000))
	if len(reason) > 4096 || !utf8.ValidString(reason) || len(reason)%3 != 0 {
		t.Errorf("reason length = %d, valid %v", len(reason), utf8.ValidString(reason))
	}
}

// The operation reason reads the denial, the native reason and the terminal
// error like the TUI's operationReason (5.3).
func TestMobileToolsReason(t *testing.T) {
	denied := operation.Operation{Denial: &permission.Error{Code: permission.Denied, Capability: "filesystem", Reason: "read only"}}
	if got := mobileOperationReason(denied); got != "permission denied: filesystem: read only" {
		t.Errorf("denial reason = %q", got)
	}
	stale := mobileTestToolsNative(t, "edit", native.Result{Version: native.Version, Code: "stale", Reason: mutation.ReasonRevisionConflict})
	if got := mobileOperationReason(stale); got != "native reason=revision_conflict" {
		t.Errorf("native reason = %q", got)
	}
	failed := mobileTestToolsRemoteJob(t, lsp.PlanType, map[string]any{"action": "hover"}, nil, "lsp failed", "")
	if got := mobileOperationReason(failed); got != "lsp failed" {
		t.Errorf("terminal reason = %q", got)
	}
}
