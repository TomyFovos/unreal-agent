package agyagent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func permissionParamsFor(toolCallID, name, kind, rawInput string) permissionParams {
	return permissionParams{ToolCall: toolCallPayload{ToolCallID: toolCallID, Name: name, Kind: kind, RawInput: jsontext.Value(rawInput)}}
}

func TestApprovalRequestMapping(t *testing.T) {
	longDetail := strings.Repeat("a", 600)
	tests := []struct {
		name       string
		params     permissionParams
		wantTool   string
		wantScope  string
		wantDetail string
		privileged bool
		readOnly   bool
	}{
		{
			name:       "run_command read-only",
			params:     permissionParamsFor("tc1", "run_command", "execute", `{"CommandLine":"git status"}`),
			wantTool:   tool.BashName,
			wantScope:  "Antigravity CLI run_command: git status",
			wantDetail: "git status",
			privileged: false,
			readOnly:   true,
		},
		{
			name:       "run_command privileged",
			params:     permissionParamsFor("tc1", "run_command", "execute", `{"CommandLine":"rm -rf build"}`),
			wantTool:   tool.BashName,
			wantScope:  "Antigravity CLI run_command: rm -rf build",
			wantDetail: "rm -rf build",
			privileged: true,
			readOnly:   false,
		},
		{
			name:       "write_file",
			params:     permissionParamsFor("tc2", "write_file", "edit", `{"Path":"/w/notes.txt"}`),
			wantTool:   tool.WriteName,
			wantScope:  "Antigravity CLI write_file: /w/notes.txt",
			wantDetail: "/w/notes.txt",
			privileged: true,
		},
		{
			name:       "edit_file",
			params:     permissionParamsFor("tc3", "edit_file", "edit", `{"Path":"/w/notes.txt"}`),
			wantTool:   tool.EditName,
			wantScope:  "Antigravity CLI edit_file: /w/notes.txt",
			wantDetail: "/w/notes.txt",
			privileged: true,
		},
		{
			name:       "kind edit",
			params:     permissionParamsFor("tc4", "apply_patch", "edit", `{"Path":"/w/a.go"}`),
			wantTool:   tool.EditName,
			wantScope:  "Antigravity CLI apply_patch: /w/a.go",
			wantDetail: "/w/a.go",
			privileged: true,
		},
		{
			name:       "kind delete",
			params:     permissionParamsFor("tc5", "delete_path", "delete", `{"Path":"/w/old"}`),
			wantTool:   tool.EditName,
			wantScope:  "Antigravity CLI delete_path: /w/old",
			wantDetail: "/w/old",
			privileged: true,
		},
		{
			name:       "kind move",
			params:     permissionParamsFor("tc6", "rename", "move", `{"Path":"/w/from"}`),
			wantTool:   tool.EditName,
			wantScope:  "Antigravity CLI rename: /w/from",
			wantDetail: "/w/from",
			privileged: true,
		},
		{
			name:       "read_file",
			params:     permissionParamsFor("tc7", "read_file", "read", `{"Path":"/w/read.txt"}`),
			wantTool:   tool.ReadName,
			wantScope:  "Antigravity CLI read_file: /w/read.txt",
			wantDetail: "/w/read.txt",
			privileged: true,
		},
		{
			name:       "unknown url first",
			params:     permissionParamsFor("tc8", "fetch", "fetch", `{"Url":"https://u.example","URL":"https://other.example","Path":"/p"}`),
			wantTool:   tool.AntigravityCLIName,
			wantScope:  "Antigravity CLI fetch: https://u.example",
			wantDetail: "https://u.example",
			privileged: true,
		},
		{
			name:       "unknown uppercase URL",
			params:     permissionParamsFor("tc8", "fetch", "fetch", `{"URL":"https://other.example"}`),
			wantTool:   tool.AntigravityCLIName,
			wantScope:  "Antigravity CLI fetch: https://other.example",
			wantDetail: "https://other.example",
			privileged: true,
		},
		{
			name:       "unknown path",
			params:     permissionParamsFor("tc9", "stat", "read", `{"Path":"/tmp/x"}`),
			wantTool:   tool.AntigravityCLIName,
			wantScope:  "Antigravity CLI stat: /tmp/x",
			wantDetail: "/tmp/x",
			privileged: true,
		},
		{
			name:       "unknown query",
			params:     permissionParamsFor("tc10", "search", "search", `{"Query":"needle"}`),
			wantTool:   tool.AntigravityCLIName,
			wantScope:  "Antigravity CLI search: needle",
			wantDetail: "needle",
			privileged: true,
		},
		{
			name:       "unknown command",
			params:     permissionParamsFor("tc11", "shell_alt", "execute", `{"CommandLine":"ls"}`),
			wantTool:   tool.AntigravityCLIName,
			wantScope:  "Antigravity CLI shell_alt: ls",
			wantDetail: "ls",
			privileged: true,
		},
		{
			name:       "unknown compact raw input",
			params:     permissionParamsFor("tc12", "mystery", "other", `{ "b": 1, "a": [2, 3] }`),
			wantTool:   tool.AntigravityCLIName,
			wantScope:  `Antigravity CLI mystery: {"b":1,"a":[2,3]}`,
			wantDetail: `{"b":1,"a":[2,3]}`,
			privileged: true,
		},
		{
			name:       "long scope clipped",
			params:     permissionParamsFor("tc13", "run_command", "execute", `{"CommandLine":"`+longDetail+`"}`),
			wantTool:   tool.BashName,
			wantDetail: longDetail,
			privileged: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request, detail := approvalRequest(tc.params)
			if request.ID != "agy:"+tc.params.ToolCall.ToolCallID {
				t.Fatalf("ID = %q, want agy:%s", request.ID, tc.params.ToolCall.ToolCallID)
			}
			if request.Tool != tc.wantTool {
				t.Fatalf("Tool = %q, want %q", request.Tool, tc.wantTool)
			}
			if detail != tc.wantDetail {
				t.Fatalf("detail = %q, want %q", detail, tc.wantDetail)
			}
			if request.Privileged != tc.privileged || request.ReadOnlyCommand != tc.readOnly {
				t.Fatalf("Privileged=%v ReadOnlyCommand=%v, want %v/%v", request.Privileged, request.ReadOnlyCommand, tc.privileged, tc.readOnly)
			}
			if tc.wantScope != "" && request.Scope != tc.wantScope {
				t.Fatalf("Scope = %q, want %q", request.Scope, tc.wantScope)
			}
			if len(request.Scope) > 512 {
				t.Fatalf("Scope length = %d, want at most 512", len(request.Scope))
			}
		})
	}
	request, _ := approvalRequest(permissionParamsFor("tc13", "run_command", "execute", `{"CommandLine":"`+longDetail+`"}`))
	if len(request.Scope) > 512 || !strings.HasSuffix(request.Scope, "…") {
		t.Fatalf("long Scope = %q (len %d), want it clipped to 512", request.Scope, len(request.Scope))
	}
}

func TestApprovalRequestUsesUUIDWithoutToolCallID(t *testing.T) {
	first, _ := approvalRequest(permissionParamsFor("", "run_command", "execute", `{"CommandLine":"ls"}`))
	second, _ := approvalRequest(permissionParamsFor("", "run_command", "execute", `{"CommandLine":"ls"}`))
	for _, request := range []permission.Request{first, second} {
		if !strings.HasPrefix(request.ID, "agy:") || len(request.ID) <= len("agy:") {
			t.Fatalf("ID = %q, want agy:<uuid>", request.ID)
		}
	}
	if first.ID == second.ID {
		t.Fatalf("two empty tool call ids got the same ID %q", first.ID)
	}
}

func TestOutcomeForNeverSelectsAlwaysOptions(t *testing.T) {
	full := []permissionOption{
		{OptionID: "allow-once", Name: "Allow once", Kind: "allow_once"},
		{OptionID: "allow-always", Name: "Allow always", Kind: "allow_always"},
		{OptionID: "reject-once", Name: "Reject", Kind: "reject_once"},
		{OptionID: "reject-always", Name: "Reject always", Kind: "reject_always"},
	}
	tests := []struct {
		name    string
		allow   bool
		options []permissionOption
		want    permissionOutcome
	}{
		{"allow picks allow_once", true, full, permissionOutcome{Outcome: "selected", OptionID: "allow-once"}},
		{"deny picks reject_once", false, full, permissionOutcome{Outcome: "selected", OptionID: "reject-once"}},
		{
			"missing allow_once falls back to reject_once",
			true,
			[]permissionOption{{OptionID: "allow-always", Kind: "allow_always"}, {OptionID: "reject-once", Kind: "reject_once"}},
			permissionOutcome{Outcome: "selected", OptionID: "reject-once"},
		},
		{
			"missing reject_once answers cancelled",
			false,
			[]permissionOption{{OptionID: "allow-always", Kind: "allow_always"}, {OptionID: "reject-always", Kind: "reject_always"}},
			permissionOutcome{Outcome: "cancelled"},
		},
		{
			"cancelled option kind is ignored",
			false,
			[]permissionOption{{OptionID: "allow-always", Kind: "allow_always"}, {OptionID: "cancel-1", Kind: "cancelled"}},
			permissionOutcome{Outcome: "cancelled"},
		},
		{"only always options answers cancelled for allow", true, []permissionOption{{OptionID: "allow-always", Kind: "allow_always"}}, permissionOutcome{Outcome: "cancelled"}},
		{"empty options answers cancelled", false, nil, permissionOutcome{Outcome: "cancelled"}},
		{"empty option id is ignored", true, []permissionOption{{OptionID: "", Kind: "allow_once"}}, permissionOutcome{Outcome: "cancelled"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := outcomeFor(tc.allow, tc.options)
			if got != tc.want {
				t.Fatalf("outcome = %+v, want %+v", got, tc.want)
			}
			if strings.Contains(got.OptionID, "always") {
				t.Fatalf("selected an always option: %+v", got)
			}
		})
	}
}

func TestApprovalWithoutControllerUsesPolicy(t *testing.T) {
	readRoot := t.TempDir()
	writeRoot := t.TempDir()
	policy, err := permission.New(permission.Config{
		Tools:      tool.StaticNames(),
		ReadRoots:  []string{readRoot},
		WriteRoots: []string{writeRoot},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = policy.Close() })
	ctx := permission.WithPolicy(context.Background(), policy)
	a := &approver{}

	decide := func(name, kind, rawInput string) (bool, string) {
		t.Helper()
		return a.decide(ctx, permissionParamsFor("tc", name, kind, rawInput))
	}

	if allowed, denial := decide("run_command", "execute", `{"CommandLine":"ls"}`); allowed || !strings.Contains(denial, "permission policy denied this tool call") {
		t.Fatalf("Bash without process permission: allowed=%v denial=%q", allowed, denial)
	}
	if allowed, denial := decide("read_file", "read", `{"Path":"`+filepath.Join(readRoot, "in.txt")+`"}`); !allowed {
		t.Fatalf("read inside a read root denied: %q", denial)
	}
	if allowed, denial := decide("read_file", "read", `{"Path":"`+filepath.Join(writeRoot, "in.txt")+`"}`); allowed || !strings.Contains(denial, "filesystem") {
		t.Fatalf("read outside read roots: allowed=%v denial=%q", allowed, denial)
	}
	if allowed, denial := decide("write_file", "edit", `{"Path":"`+filepath.Join(writeRoot, "out.txt")+`"}`); !allowed {
		t.Fatalf("write inside a write root denied: %q", denial)
	}
	if allowed, denial := decide("write_file", "edit", `{"Path":"`+filepath.Join(readRoot, "out.txt")+`"}`); allowed || !strings.Contains(denial, "filesystem") {
		t.Fatalf("write outside write roots: allowed=%v denial=%q", allowed, denial)
	}
	if allowed, denial := decide("unknown_tool", "other", `{"Path":"`+filepath.Join(writeRoot, "x")+`"}`); !allowed {
		t.Fatalf("unknown tool inside a write root denied: %q", denial)
	}

	unrestricted := &approver{}
	if allowed, denial := unrestricted.decide(permission.WithPolicy(context.Background(), permission.Unrestricted()), permissionParamsFor("tc", "run_command", "execute", `{"CommandLine":"rm -rf build"}`)); !allowed {
		t.Fatalf("unrestricted policy denied Bash: %q", denial)
	}
}

// withMode builds the permission controller claudeagent's tests build.
func withMode(t *testing.T, mode permission.Mode) (context.Context, *permission.Controller, string) {
	t.Helper()
	maximum, err := permission.New(permission.Config{Tools: tool.StaticNames(), FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = maximum.Close() })
	controller := permission.NewController(context.Background(), nil, maximum, time.Minute)
	t.Cleanup(controller.Close)
	key, release := controller.AcquireControl()
	t.Cleanup(release)
	if mode != permission.ReadOnly {
		if err := controller.SetMode(key, controller.Snapshot().Revision, mode); err != nil {
			t.Fatal(err)
		}
	}
	return permission.WithController(context.Background(), controller), controller, key
}

func permissionAnswer(t *testing.T, msg rpcMessage) permissionResult {
	t.Helper()
	var result permissionResult
	if err := json.Unmarshal(msg.Result, &result); err != nil {
		t.Fatalf("decode permission answer %s: %v", msg.Result, err)
	}
	return result
}

func TestPermissionAskAllowAndDeny(t *testing.T) {
	for _, allow := range []bool{true, false} {
		name := "deny"
		if allow {
			name = "allow"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "permission")
			ctx, controller, key := withMode(t, permission.Ask)
			done := make(chan error, 1)
			go func() {
				_, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("run it")}}, h.progressOption())
				done <- err
			}()
			var pending permission.Pending
			deadline := time.Now().Add(10 * time.Second)
			for {
				snapshot := controller.Snapshot()
				if len(snapshot.Pending) == 1 {
					pending = snapshot.Pending[0]
					if err := controller.Decide(key, snapshot.Revision, pending.ID, allow); err != nil {
						t.Fatal(err)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no approval request reached Unreal")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if pending.ID != "agy:tc-perm" || pending.Tool != tool.BashName || pending.Scope != "Antigravity CLI run_command: rm -rf build" {
				t.Fatalf("pending = %+v", pending)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			msg, ok := h.response(1, "perm-1")
			if !ok {
				t.Fatal("the client did not answer the permission request")
			}
			answer := permissionAnswer(t, msg)
			if allow {
				if answer.Outcome != (permissionOutcome{Outcome: "selected", OptionID: "allow-once"}) {
					t.Fatalf("answer = %+v, want allow_once", answer.Outcome)
				}
			} else {
				if answer.Outcome != (permissionOutcome{Outcome: "selected", OptionID: "reject-once"}) {
					t.Fatalf("answer = %+v, want reject_once", answer.Outcome)
				}
			}
			if strings.Contains(answer.Outcome.OptionID, "always") {
				t.Fatalf("answer picked an always option: %+v", answer.Outcome)
			}
			progress := h.progressText()
			if allow && strings.Contains(progress, denialMessage("denied")) {
				t.Fatalf("an allowed call showed a denial: %q", progress)
			}
			if !allow && !strings.Contains(progress, denialMessage("denied")) {
				t.Fatalf("progress = %q, want %q", progress, denialMessage("denied"))
			}
		})
	}
}

func TestPermissionAskReadFileReportsReadTool(t *testing.T) {
	h := newHarness(t, "permission",
		"AGYAGENT_TOOL_NAME=read_file", "AGYAGENT_TOOL_KIND=read", `AGYAGENT_TOOL_INPUT={"Path":"/tmp/example.txt"}`)
	ctx, controller, key := withMode(t, permission.Ask)
	done := make(chan error, 1)
	go func() {
		_, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("read it")}}, llm.RequestOptions{})
		done <- err
	}()
	var pending permission.Pending
	deadline := time.Now().Add(10 * time.Second)
	for {
		snapshot := controller.Snapshot()
		if len(snapshot.Pending) == 1 {
			pending = snapshot.Pending[0]
			if err := controller.Decide(key, snapshot.Revision, pending.ID, true); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no approval request reached Unreal")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pending.ID != "agy:tc-perm" || pending.Tool != tool.ReadName || pending.Scope != "Antigravity CLI read_file: /tmp/example.txt" {
		t.Fatalf("pending = %+v", pending)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	msg, ok := h.response(1, "perm-1")
	if !ok {
		t.Fatal("the client did not answer the permission request")
	}
	if answer := permissionAnswer(t, msg); answer.Outcome != (permissionOutcome{Outcome: "selected", OptionID: "allow-once"}) {
		t.Fatalf("answer = %+v", answer.Outcome)
	}
}

func TestPermissionReadOnlyMode(t *testing.T) {
	answerOf := func(t *testing.T, h *harness) permissionOutcome {
		t.Helper()
		msg, ok := h.response(1, "perm-1")
		if !ok {
			t.Fatal("the client did not answer the permission request")
		}
		return permissionAnswer(t, msg).Outcome
	}
	t.Run("privileged call denied", func(t *testing.T) {
		h := newHarness(t, "permission")
		ctx, controller, _ := withMode(t, permission.ReadOnly)
		if _, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("run it")}}, h.progressOption()); err != nil {
			t.Fatal(err)
		}
		if got := answerOf(t, h); got != (permissionOutcome{Outcome: "selected", OptionID: "reject-once"}) {
			t.Fatalf("answer = %+v, want reject_once", got)
		}
		if len(controller.Snapshot().Pending) != 0 {
			t.Fatal("Read Only mode asked the human")
		}
		if progress := h.progressText(); !strings.Contains(progress, denialMessage("read_only")) {
			t.Fatalf("progress = %q, want %q", progress, denialMessage("read_only"))
		}
	})
	t.Run("read-only command allowed", func(t *testing.T) {
		h := newHarness(t, "permission", `AGYAGENT_TOOL_INPUT={"CommandLine":"git status"}`)
		ctx, _, _ := withMode(t, permission.ReadOnly)
		if _, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("check it")}}, h.progressOption()); err != nil {
			t.Fatal(err)
		}
		if got := answerOf(t, h); got != (permissionOutcome{Outcome: "selected", OptionID: "allow-once"}) {
			t.Fatalf("answer = %+v, want allow_once", got)
		}
		if progress := h.progressText(); strings.Contains(progress, "denied") {
			t.Fatalf("progress = %q, want no denial", progress)
		}
	})
	t.Run("read_file denied", func(t *testing.T) {
		h := newHarness(t, "permission",
			"AGYAGENT_TOOL_NAME=read_file", "AGYAGENT_TOOL_KIND=read", `AGYAGENT_TOOL_INPUT={"Path":"/tmp/example.txt"}`)
		ctx, _, _ := withMode(t, permission.ReadOnly)
		if _, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("read it")}}, h.progressOption()); err != nil {
			t.Fatal(err)
		}
		if got := answerOf(t, h); got != (permissionOutcome{Outcome: "selected", OptionID: "reject-once"}) {
			t.Fatalf("answer = %+v, want reject_once", got)
		}
		if progress := h.progressText(); !strings.Contains(progress, denialMessage("read_only")) {
			t.Fatalf("progress = %q, want %q", progress, denialMessage("read_only"))
		}
	})
}

func TestPermissionFullAccessAllows(t *testing.T) {
	h := newHarness(t, "permission")
	ctx, controller, _ := withMode(t, permission.FullAccess)
	if _, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("run it")}}, h.progressOption()); err != nil {
		t.Fatal(err)
	}
	msg, ok := h.response(1, "perm-1")
	if !ok {
		t.Fatal("the client did not answer the permission request")
	}
	if got := permissionAnswer(t, msg).Outcome; got != (permissionOutcome{Outcome: "selected", OptionID: "allow-once"}) {
		t.Fatalf("answer = %+v, want allow_once", got)
	}
	if len(controller.Snapshot().Pending) != 0 {
		t.Fatal("Full Access mode asked the human")
	}
}

func TestPermissionOptionFallbacksEndToEnd(t *testing.T) {
	t.Run("allow falls back to reject_once", func(t *testing.T) {
		h := newHarness(t, "permission", `AGYAGENT_OPTIONS=[{"optionId":"allow-always","kind":"allow_always"},{"optionId":"reject-once","kind":"reject_once"}]`)
		ctx, _, _ := withMode(t, permission.FullAccess)
		if _, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("run it")}}, llm.RequestOptions{}); err != nil {
			t.Fatal(err)
		}
		msg, ok := h.response(1, "perm-1")
		if !ok {
			t.Fatal("the client did not answer the permission request")
		}
		got := permissionAnswer(t, msg).Outcome
		if got != (permissionOutcome{Outcome: "selected", OptionID: "reject-once"}) {
			t.Fatalf("answer = %+v, want reject_once", got)
		}
		if strings.Contains(got.OptionID, "always") {
			t.Fatalf("answer picked an always option: %+v", got)
		}
	})
	t.Run("no usable option answers cancelled", func(t *testing.T) {
		h := newHarness(t, "permission", `AGYAGENT_OPTIONS=[{"optionId":"allow-always","kind":"allow_always"},{"optionId":"reject-always","kind":"reject_always"}]`)
		ctx, _, _ := withMode(t, permission.FullAccess)
		if _, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("run it")}}, llm.RequestOptions{}); err != nil {
			t.Fatal(err)
		}
		msg, ok := h.response(1, "perm-1")
		if !ok {
			t.Fatal("the client did not answer the permission request")
		}
		got := permissionAnswer(t, msg).Outcome
		if got != (permissionOutcome{Outcome: "cancelled"}) {
			t.Fatalf("answer = %+v, want cancelled", got)
		}
	})
}

func TestCancelWithPendingPermission(t *testing.T) {
	h := newHarness(t, "cancel_perm")
	base, controller, _ := withMode(t, permission.Ask)
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("run it")}}, llm.RequestOptions{})
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for len(controller.Snapshot().Pending) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no approval request reached Unreal")
		}
		time.Sleep(10 * time.Millisecond)
	}
	pid := h.waitPID(1)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Respond did not return after the cancellation")
	}
	msg, ok := h.response(1, "perm-1")
	if !ok {
		t.Fatal("the pending permission request was never answered")
	}
	answer := permissionAnswer(t, msg)
	if answer.Outcome != (permissionOutcome{Outcome: "cancelled"}) {
		t.Fatalf("answer = %+v, want cancelled", answer.Outcome)
	}
	cancelMsg, ok := h.notification(1, methodCancel)
	if !ok {
		t.Fatal("session/cancel was not sent")
	}
	params := paramsOf[cancelParams](t, cancelMsg)
	if params.SessionID != "sess-1" {
		t.Fatalf("session/cancel params = %+v", params)
	}
	waitGone(t, pid, "agy process")
}

func TestPolicyDenialIsNeverWrittenIntoTheConversation(t *testing.T) {
	h := newHarness(t, "permission")
	policy, err := permission.New(permission.Config{Tools: tool.StaticNames()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = policy.Close() })
	ctx := permission.WithPolicy(context.Background(), policy)
	if _, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("run it")}}, h.progressOption()); err != nil {
		t.Fatal(err)
	}
	msg, ok := h.response(1, "perm-1")
	if !ok {
		t.Fatal("the client did not answer the permission request")
	}
	if got := permissionAnswer(t, msg).Outcome; got != (permissionOutcome{Outcome: "selected", OptionID: "reject-once"}) {
		t.Fatalf("answer = %+v, want reject_once", got)
	}
	if progress := h.progressText(); !strings.Contains(progress, "permission policy denied this tool call") {
		t.Fatalf("progress = %q, want the policy denial", progress)
	}
	for _, msg := range h.requests(1) {
		if msg.Method == methodPrompt {
			continue
		}
		if strings.Contains(string(msg.Params), "denied") {
			t.Fatalf("denial text leaked into %s params: %s", msg.Method, msg.Params)
		}
	}
	// The only client message after session/prompt is the permission answer,
	// and it carries an option id rather than the denial text.
	var afterPrompt []rpcMessage
	seenPrompt := false
	for _, msg := range h.journal(1) {
		if msg.Method == methodPrompt {
			seenPrompt = true
			continue
		}
		if seenPrompt {
			afterPrompt = append(afterPrompt, msg)
		}
	}
	if len(afterPrompt) != 1 {
		t.Fatalf("messages after prompt = %+v, want one permission answer", afterPrompt)
	}
	if strings.Contains(string(afterPrompt[0].Result), "denied") {
		t.Fatalf("denial text written into agy's conversation: %s", afterPrompt[0].Result)
	}
}

func TestApprovalAllowsExactSubagentCommandInEveryMode(t *testing.T) {
	const cli = "/usr/local/bin/unreal-agent"
	const contextCLI = "/opt/unreal/bin/unreal-context"
	rawCommand := func(command string) permissionParams {
		raw, err := json.Marshal(map[string]string{"CommandLine": command})
		if err != nil {
			t.Fatal(err)
		}
		return permissionParamsFor("tc", "run_command", "execute", string(raw))
	}
	exact := []string{
		cli + " subagent approve HANDLE REQUEST allow",
		cli + " subagent start --template lead <<'EOF'\ntitle\ngoal\nEOF",
		cli + " subagent list --all",
	}
	for _, mode := range []permission.Mode{permission.ReadOnly, permission.Ask, permission.FullAccess} {
		for _, command := range exact {
			ctx, _, _ := withMode(t, mode)
			a := &approver{cli: cli}
			if allowed, denial := a.decide(ctx, rawCommand(command)); !allowed {
				t.Errorf("mode %s command %q denied: %q", mode, command, denial)
			}
		}
	}

	// Any other command takes the normal decision, including in Read Only.
	for _, command := range []string{
		cli + " subagent list && rm -rf build",
		cli + " subagent list; rm -rf build",
		"/opt/other/unreal-agent subagent list",
		cli + " subagentx list",
	} {
		ctx, _, _ := withMode(t, permission.ReadOnly)
		a := &approver{cli: cli}
		allowed, denial := a.decide(ctx, rawCommand(command))
		if allowed || denial == "" {
			t.Errorf("non-exact command %q: allowed=%v denial=%q, want the normal Read Only denial", command, allowed, denial)
		}
	}

	// Context state and record commands are approved in every mode when the
	// context CLI is configured.
	contextCommands := []string{
		contextCLI + " state show",
		contextCLI + " record append session",
	}
	for _, mode := range []permission.Mode{permission.ReadOnly, permission.Ask, permission.FullAccess} {
		for _, command := range contextCommands {
			ctx, _, _ := withMode(t, mode)
			a := &approver{cli: cli, contextCLI: contextCLI}
			if allowed, denial := a.decide(ctx, rawCommand(command)); !allowed {
				t.Errorf("mode %s context command %q denied: %q", mode, command, denial)
			}
		}
	}
	for _, command := range []string{
		contextCLI + " state show && rm -rf build",
		contextCLI + " delete session",
	} {
		ctx, _, _ := withMode(t, permission.ReadOnly)
		a := &approver{cli: cli, contextCLI: contextCLI}
		allowed, denial := a.decide(ctx, rawCommand(command))
		if allowed || denial == "" {
			t.Errorf("non-exact context command %q: allowed=%v denial=%q, want the normal Read Only denial", command, allowed, denial)
		}
	}
	// Without ContextCommand configured, a context command takes the normal
	// decision.
	ctx, _, _ := withMode(t, permission.ReadOnly)
	a := &approver{cli: cli}
	if allowed, denial := a.decide(ctx, rawCommand(contextCommands[0])); allowed || denial == "" {
		t.Errorf("unconfigured context command: allowed=%v denial=%q, want the normal Read Only denial", allowed, denial)
	}

	// Without a controller the fixed policy still decides: the exact command
	// is approved, a non-exact command without process permission is denied.
	policy, err := permission.New(permission.Config{
		Tools:      tool.StaticNames(),
		ReadRoots:  []string{t.TempDir()},
		WriteRoots: []string{t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = policy.Close() })
	ctx = permission.WithPolicy(context.Background(), policy)
	a = &approver{cli: cli, contextCLI: contextCLI}
	if allowed, denial := a.decide(ctx, rawCommand(cli+" subagent approve HANDLE REQUEST allow")); !allowed {
		t.Errorf("exact command denied by fixed policy: %q", denial)
	}
	if allowed, denial := a.decide(ctx, rawCommand(contextCommands[0])); !allowed {
		t.Errorf("exact context command denied by fixed policy: %q", denial)
	}
	if allowed, denial := a.decide(ctx, rawCommand(cli+" subagent list && rm -rf build")); allowed || !strings.Contains(denial, "permission policy denied this tool call") {
		t.Errorf("non-exact command: allowed=%v denial=%q, want the fixed policy denial", allowed, denial)
	}
}
