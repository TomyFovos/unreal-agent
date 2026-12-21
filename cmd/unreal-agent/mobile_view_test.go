//go:build linux || darwin

package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// mobileTestViewIDs is the ID of every part, in the order the parts come in.
func mobileTestViewIDs(parts []mobilePart) []string {
	ids := make([]string, len(parts))
	for index, part := range parts {
		ids[index] = part.ID
	}
	return ids
}

// mobileTestViewCheckIDs checks the parts and their order.
func mobileTestViewCheckIDs(t *testing.T, parts []mobilePart, want []string) {
	t.Helper()
	got := mobileTestViewIDs(parts)
	if len(got) != len(want) {
		t.Fatalf("parts = %v, want %v", got, want)
	}
	for index, id := range want {
		if got[index] != id {
			t.Fatalf("parts = %v, want %v", got, want)
		}
	}
}

// mobileTestViewJSON decodes one part and checks what every part carries: JSON
// of 8章 with its id and kind, and the change numbers a rebuild assigns (9.3).
func mobileTestViewJSON(t *testing.T, part mobilePart) map[string]any {
	t.Helper()
	if !jsontext.Value(part.Data).IsValid() {
		t.Fatalf("part %q: the data is not JSON: %q", part.ID, part.Data)
	}
	if part.Created != 0 || part.Changed != 0 {
		t.Errorf("part %q: created=%d changed=%d, want 0 from mobileParts", part.ID, part.Created, part.Changed)
	}
	var object map[string]any
	if err := json.Unmarshal(part.Data, &object); err != nil {
		t.Fatalf("part %q: %v", part.ID, err)
	}
	if object["id"] != part.ID {
		t.Fatalf("part %q: id in the JSON is %v", part.ID, object["id"])
	}
	if object["kind"] != part.Kind {
		t.Fatalf("part %q: kind in the JSON is %v, want %q", part.ID, object["kind"], part.Kind)
	}
	return object
}

// mobileTestViewPart returns the part with id, decoded.
func mobileTestViewPart(t *testing.T, parts []mobilePart, id string) map[string]any {
	t.Helper()
	for _, part := range parts {
		if part.ID == id {
			return mobileTestViewJSON(t, part)
		}
	}
	t.Fatalf("no part %q in %v", id, mobileTestViewIDs(parts))
	return nil
}

// mobileTestViewStatus returns the status part of a snapshot (8.5).
func mobileTestViewStatus(t *testing.T, snapshot tui.Snapshot, permissions permission.ModeSnapshot) map[string]any {
	t.Helper()
	return mobileTestViewPart(t, mobileParts(snapshot, permissions), mobileStatusID)
}

// mobileTestViewValue returns a field a part must carry.
func mobileTestViewValue(t *testing.T, object map[string]any, key string) any {
	t.Helper()
	value, ok := object[key]
	if !ok {
		t.Fatalf("no %q in %v", key, object)
	}
	return value
}

func mobileTestViewString(t *testing.T, object map[string]any, key string) string {
	t.Helper()
	text, ok := mobileTestViewValue(t, object, key).(string)
	if !ok {
		t.Fatalf("%q is not a string in %v", key, object)
	}
	return text
}

func mobileTestViewBool(t *testing.T, object map[string]any, key string) bool {
	t.Helper()
	flag, ok := mobileTestViewValue(t, object, key).(bool)
	if !ok {
		t.Fatalf("%q is not a boolean in %v", key, object)
	}
	return flag
}

func mobileTestViewObject(t *testing.T, object map[string]any, key string) map[string]any {
	t.Helper()
	value, ok := mobileTestViewValue(t, object, key).(map[string]any)
	if !ok {
		t.Fatalf("%q is not an object in %v", key, object)
	}
	return value
}

func mobileTestViewList(t *testing.T, object map[string]any, key string) []any {
	t.Helper()
	value, ok := mobileTestViewValue(t, object, key).([]any)
	if !ok {
		t.Fatalf("%q is not an array in %v", key, object)
	}
	return value
}

// mobileTestViewAbsent checks that fields a part may leave out are left out.
func mobileTestViewAbsent(t *testing.T, object map[string]any, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if value, ok := object[key]; ok {
			t.Errorf("%q = %v, want it left out of %v", key, value, object)
		}
	}
}

// V1: a message part per role, and the order inside one sequence number (8.2,
// 8.3).
func TestMobileViewV1MessageRoles(t *testing.T) {
	at := time.Date(2026, 11, 16, 3, 21, 45, 0, time.UTC)
	// A time in another zone and with nanoseconds checks the UTC seconds of 8.3.
	later := time.Date(2026, 11, 16, 12, 21, 45, 900_000_000, time.FixedZone("JST", 9*60*60))
	snapshot := tui.Snapshot{Entries: []tui.Entry{
		{Role: "you", Text: "hello", At: at, Sequence: 1},
		{Role: "agent", Text: "hi", At: later, Sequence: 2},
		{Role: "peer", Text: "a child reports", PeerID: "peer-7", PeerKind: "claude", At: at, Sequence: 3},
		{Role: "host", Text: "停止要求", At: at, Sequence: 4},
		{Role: "error", Text: "the provider refused", Code: "provider_failed", At: at, Sequence: 5},
		{Role: "agent", Text: "first entry of one item", At: at, Sequence: 6},
		{Role: "agent", Text: "second entry of one item", At: at, Sequence: 6},
	}}
	parts := mobileParts(snapshot, permission.ModeSnapshot{})
	mobileTestViewCheckIDs(t, parts, []string{"m1.0", "m2.0", "m3.0", "m4.0", "m5.0", "m6.0", "m6.1", "status"})

	for _, want := range []struct{ id, role, text string }{
		{"m1.0", "you", "hello"},
		{"m2.0", "agent", "hi"},
		{"m3.0", "peer", "a child reports"},
		{"m4.0", "host", "停止要求"},
		{"m5.0", "error", "the provider refused"},
		{"m6.0", "agent", "first entry of one item"},
		{"m6.1", "agent", "second entry of one item"},
	} {
		object := mobileTestViewPart(t, parts, want.id)
		if kind := mobileTestViewString(t, object, "kind"); kind != "message" {
			t.Errorf("%s: kind = %q, want message", want.id, kind)
		}
		if got := mobileTestViewString(t, object, "role"); got != want.role {
			t.Errorf("%s: role = %q, want %q", want.id, got, want.role)
		}
		if got := mobileTestViewString(t, object, "text"); got != want.text {
			t.Errorf("%s: text = %q, want %q", want.id, got, want.text)
		}
		if got := mobileTestViewString(t, object, "at"); got != "2026-11-16T03:21:45Z" {
			t.Errorf("%s: at = %q, want 2026-11-16T03:21:45Z", want.id, got)
		}
		if want.role != "peer" {
			mobileTestViewAbsent(t, object, "peerId", "peerKind")
		}
	}

	peer := mobileTestViewPart(t, parts, "m3.0")
	if got := mobileTestViewString(t, peer, "peerId"); got != "peer-7" {
		t.Errorf("m3.0: peerId = %q, want peer-7", got)
	}
	if got := mobileTestViewString(t, peer, "peerKind"); got != "claude" {
		t.Errorf("m3.0: peerKind = %q, want claude", got)
	}
	if code := mobileTestViewString(t, mobileTestViewPart(t, parts, "m5.0"), "code"); code != "provider_failed" {
		t.Errorf("m5.0: code = %q, want provider_failed", code)
	}
	mobileTestViewAbsent(t, mobileTestViewPart(t, parts, "m5.0"), "peerId", "peerKind")
	mobileTestViewAbsent(t, mobileTestViewPart(t, parts, "m1.0"), "code")
}

// V2: tools come from the calls of an entry, a body is not needed for them, and
// the message comes first when an entry yields both (8.4).
func TestMobileViewV2Tools(t *testing.T) {
	at := time.Date(2026, 11, 16, 3, 21, 45, 0, time.UTC)
	snapshot := tui.Snapshot{Entries: []tui.Entry{
		{Role: "agent", Text: "running the tests", At: at, Sequence: 12, Calls: []tui.Receipt{
			{Name: "Bash", Target: "go test ./...", Status: operation.StatusReady},
			{Name: "read", Target: "harness/stream.go", Status: operation.StatusFailed},
		}},
		{Role: "agent", At: at, Sequence: 13, Calls: []tui.Receipt{
			{Name: "unknown", Status: operation.StatusAwaiting},
		}},
	}}
	parts := mobileParts(snapshot, permission.ModeSnapshot{})
	mobileTestViewCheckIDs(t, parts, []string{"m12.0", "t12.0", "t13.0", "status"})

	tools := mobileTestViewPart(t, parts, "t12.0")
	if kind := mobileTestViewString(t, tools, "kind"); kind != "tools" {
		t.Errorf("t12.0: kind = %q, want tools", kind)
	}
	calls := mobileTestViewList(t, tools, "calls")
	if len(calls) != 2 {
		t.Fatalf("t12.0: %d calls, want 2", len(calls))
	}
	for index, want := range []struct{ name, target, status string }{
		{"Bash", "go test ./...", "ready"},
		{"read", "harness/stream.go", "failed"},
	} {
		call, ok := calls[index].(map[string]any)
		if !ok {
			t.Fatalf("t12.0: call %d is not an object", index)
		}
		if got := mobileTestViewString(t, call, "name"); got != want.name {
			t.Errorf("t12.0 call %d: name = %q, want %q", index, got, want.name)
		}
		if got := mobileTestViewString(t, call, "target"); got != want.target {
			t.Errorf("t12.0 call %d: target = %q, want %q", index, got, want.target)
		}
		if got := mobileTestViewString(t, call, "status"); got != want.status {
			t.Errorf("t12.0 call %d: status = %q, want %q", index, got, want.status)
		}
	}

	// The entry without a body has no message part, only its tools.
	awaiting := mobileTestViewList(t, mobileTestViewPart(t, parts, "t13.0"), "calls")
	if len(awaiting) != 1 {
		t.Fatalf("t13.0: %d calls, want 1", len(awaiting))
	}
	call, ok := awaiting[0].(map[string]any)
	if !ok {
		t.Fatalf("t13.0: the call is not an object")
	}
	if got := mobileTestViewString(t, call, "status"); got != "awaiting" {
		t.Errorf("t13.0: status = %q, want awaiting", got)
	}
	mobileTestViewAbsent(t, call, "target")
}

// V3: the items of status (8.5), including the busy rule of 8.5.
func TestMobileViewV3Status(t *testing.T) {
	object := mobileTestViewStatus(t, tui.Snapshot{Connected: true, Running: true}, permission.ModeSnapshot{})
	if got := mobileTestViewBool(t, object, "connected"); !got {
		t.Errorf("connected = false, want true")
	}
	if got := mobileTestViewBool(t, object, "running"); !got {
		t.Errorf("running = false, want true")
	}
	if got := mobileTestViewBool(t, object, "busy"); got {
		t.Errorf("busy = true, want false")
	}
	if got := mobileTestViewBool(t, object, "olderHistory"); got {
		t.Errorf("olderHistory = true, want false")
	}
	mobileTestViewAbsent(t, object, "failure", "model", "permissionMode")

	if got := mobileTestViewBool(t, mobileTestViewStatus(t, tui.Snapshot{OlderDropped: true}, permission.ModeSnapshot{}), "olderHistory"); !got {
		t.Errorf("olderHistory = false for OlderDropped, want true")
	}
	if got := mobileTestViewString(t, mobileTestViewStatus(t, tui.Snapshot{Failure: "the provider failed"}, permission.ModeSnapshot{}), "failure"); got != "the provider failed" {
		t.Errorf("failure = %q, want the provider failed", got)
	}

	selected := mobileTestViewStatus(t, tui.Snapshot{Selection: &sessionstore.RuntimeSelection{
		Provider: "anthropic",
		Model:    "claude-sonnet-4-5",
		Name:     "Sonnet",
		Effort:   llm.ReasoningEffortHigh,
	}}, permission.ModeSnapshot{})
	model := mobileTestViewObject(t, selected, "model")
	for key, want := range map[string]string{
		"provider": "anthropic",
		"model":    "claude-sonnet-4-5",
		"name":     "Sonnet",
		"effort":   "high",
	} {
		if got := mobileTestViewString(t, model, key); got != want {
			t.Errorf("model.%s = %q, want %q", key, got, want)
		}
	}
	mobileTestViewAbsent(t, mobileTestViewStatus(t, tui.Snapshot{}, permission.ModeSnapshot{}), "model")

	for _, want := range []struct {
		mode permission.Mode
		text string
	}{
		{permission.ReadOnly, "read_only"},
		{permission.Ask, "ask"},
		{permission.FullAccess, "full_access"},
	} {
		enabled := permission.ModeSnapshot{Enabled: true, Mode: want.mode}
		if got := mobileTestViewString(t, mobileTestViewStatus(t, tui.Snapshot{}, enabled), "permissionMode"); got != want.text {
			t.Errorf("permissionMode = %q, want %q", got, want.text)
		}
	}
	// Permissions that are not managed leave the mode out.
	mobileTestViewAbsent(t, mobileTestViewStatus(t, tui.Snapshot{}, permission.ModeSnapshot{Mode: permission.FullAccess}), "permissionMode")

	for _, want := range []struct {
		name     string
		snapshot tui.Snapshot
		busy     bool
	}{
		{"nothing yet", tui.Snapshot{}, false},
		{"progress", tui.Snapshot{Progress: &host.Progress{Mode: "streaming", Text: "writing"}}, true},
		{"waiting for the model", tui.Snapshot{WaitingForModel: true}, true},
		{"operation awaiting", tui.Snapshot{Operations: []operation.Operation{{ToolName: "Bash", Status: operation.StatusAwaiting}}}, true},
		{"operation ready", tui.Snapshot{Operations: []operation.Operation{{ToolName: "Bash", Status: operation.StatusReady}}}, true},
		{"operation canceling", tui.Snapshot{Operations: []operation.Operation{{ToolName: "Bash", Status: operation.StatusCanceling}}}, true},
		{"operation completed", tui.Snapshot{Operations: []operation.Operation{{ToolName: "Bash", Status: operation.StatusCompleted}}}, false},
		{"operation failed", tui.Snapshot{Operations: []operation.Operation{{ToolName: "Bash", Status: operation.StatusFailed}}}, false},
		{"operation canceled", tui.Snapshot{Operations: []operation.Operation{{ToolName: "Bash", Status: operation.StatusCanceled}}}, false},
		{"subagent start only", tui.Snapshot{Operations: []operation.Operation{{ToolName: "SubagentStart", Status: operation.StatusAwaiting}}}, false},
		{"subagent start beside a finished call", tui.Snapshot{Operations: []operation.Operation{
			{ToolName: "SubagentStart", Status: operation.StatusAwaiting},
			{ToolName: "Bash", Status: operation.StatusCompleted},
		}}, false},
	} {
		if got := want.snapshot.MainBusy(); got != want.busy {
			t.Errorf("%s: MainBusy = %v, want %v", want.name, got, want.busy)
		}
		if got := mobileTestViewBool(t, mobileTestViewStatus(t, want.snapshot, permission.ModeSnapshot{}), "busy"); got != want.busy {
			t.Errorf("%s: status.busy = %v, want %v", want.name, got, want.busy)
		}
	}
}

// V4: one approval part per pending operation, in the order the host returns
// them, and no deadline when none is set (8.6).
func TestMobileViewV4Approvals(t *testing.T) {
	deadline := time.Date(2026, 11, 16, 3, 31, 45, 0, time.UTC)
	permissions := permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 4, Pending: []permission.Pending{
		{ID: "op-2", Tool: "Bash", Scope: "workspace"},
		{ID: "op-1", Tool: "edit", Scope: "harness/stream.go", Deadline: deadline},
	}}
	parts := mobileParts(tui.Snapshot{Connected: true, Running: true}, permissions)
	mobileTestViewCheckIDs(t, parts, []string{"status", "a.op-2", "a.op-1"})

	first := mobileTestViewPart(t, parts, "a.op-2")
	if kind := mobileTestViewString(t, first, "kind"); kind != "approval" {
		t.Errorf("a.op-2: kind = %q, want approval", kind)
	}
	if got := mobileTestViewString(t, first, "operation"); got != "op-2" {
		t.Errorf("a.op-2: operation = %q, want op-2", got)
	}
	if got := mobileTestViewString(t, first, "tool"); got != "Bash" {
		t.Errorf("a.op-2: tool = %q, want Bash", got)
	}
	if got := mobileTestViewString(t, first, "scope"); got != "workspace" {
		t.Errorf("a.op-2: scope = %q, want workspace", got)
	}
	mobileTestViewAbsent(t, first, "deadline")

	second := mobileTestViewPart(t, parts, "a.op-1")
	if got := mobileTestViewString(t, second, "operation"); got != "op-1" {
		t.Errorf("a.op-1: operation = %q, want op-1", got)
	}
	if got := mobileTestViewString(t, second, "deadline"); got != "2026-11-16T03:31:45Z" {
		t.Errorf("a.op-1: deadline = %q, want 2026-11-16T03:31:45Z", got)
	}

	// A session with nothing pending has no approval part.
	mobileTestViewCheckIDs(t, mobileParts(tui.Snapshot{}, permission.ModeSnapshot{Enabled: true, Mode: permission.Ask}), []string{"status"})
}

// K15: only a Bash approval card carries the caution that the tool runs with
// the user's own permissions and no OS isolation (8.1).
func TestMobileViewK15Caution(t *testing.T) {
	permissions := permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 1, Pending: []permission.Pending{
		{ID: "op-bash", Tool: "Bash", Scope: "workspace"},
		{ID: "op-read", Tool: "read", Scope: "harness/stream.go"},
	}}
	parts := mobileParts(tui.Snapshot{Connected: true, Running: true}, permissions)

	bash := mobileTestViewPart(t, parts, "a.op-bash")
	if got, want := mobileTestViewString(t, bash, "caution"), "あなたの権限で、ファイル、ネットワーク、ログイン情報を使って動きます。OS の隔離はありません"; got != want {
		t.Errorf("a.op-bash: caution = %q, want %q", got, want)
	}

	read := mobileTestViewPart(t, parts, "a.op-read")
	mobileTestViewAbsent(t, read, "caution")
}

// V5: the draft part appears only when every condition of 8.7 holds (8.7).
func TestMobileViewV5Draft(t *testing.T) {
	base := tui.Snapshot{Connected: true, Running: true, Progress: &host.Progress{Mode: "streaming", Text: "writing the answer"}}
	parts := mobileParts(base, permission.ModeSnapshot{})
	mobileTestViewCheckIDs(t, parts, []string{"status", "draft"})
	draft := mobileTestViewPart(t, parts, "draft")
	if kind := mobileTestViewString(t, draft, "kind"); kind != "draft" {
		t.Errorf("draft: kind = %q, want draft", kind)
	}
	if got := mobileTestViewString(t, draft, "text"); got != "writing the answer" {
		t.Errorf("draft: text = %q, want writing the answer", got)
	}

	for _, want := range []struct {
		name   string
		change func(*tui.Snapshot)
	}{
		{"not connected", func(snapshot *tui.Snapshot) { snapshot.Connected = false }},
		{"not running", func(snapshot *tui.Snapshot) { snapshot.Running = false }},
		{"no progress", func(snapshot *tui.Snapshot) { snapshot.Progress = nil }},
		{"not streaming", func(snapshot *tui.Snapshot) {
			snapshot.Progress = &host.Progress{Mode: "thinking", Text: "writing the answer"}
		}},
		{"empty text", func(snapshot *tui.Snapshot) {
			snapshot.Progress = &host.Progress{Mode: "streaming"}
		}},
	} {
		snapshot := base
		want.change(&snapshot)
		mobileTestViewCheckIDs(t, mobileParts(snapshot, permission.ModeSnapshot{}), []string{"status"})
	}
}

// V6: clipped and unsafeLinks follow the entry (8.3).
func TestMobileViewV6ClippedAndUnsafeLinks(t *testing.T) {
	at := time.Date(2026, 11, 16, 3, 21, 45, 0, time.UTC)
	snapshot := tui.Snapshot{Entries: []tui.Entry{
		{Role: "agent", Text: "a long body", At: at, Sequence: 1, Clipped: true, UnsafeLinks: true},
		{Role: "agent", Text: "a plain body", At: at, Sequence: 2},
	}}
	parts := mobileParts(snapshot, permission.ModeSnapshot{})
	clipped := mobileTestViewPart(t, parts, "m1.0")
	if got := mobileTestViewBool(t, clipped, "clipped"); !got {
		t.Errorf("m1.0: clipped = false, want true")
	}
	if got := mobileTestViewBool(t, clipped, "unsafeLinks"); !got {
		t.Errorf("m1.0: unsafeLinks = false, want true")
	}
	plain := mobileTestViewPart(t, parts, "m2.0")
	if got := mobileTestViewBool(t, plain, "clipped"); got {
		t.Errorf("m2.0: clipped = true, want false")
	}
	if got := mobileTestViewBool(t, plain, "unsafeLinks"); got {
		t.Errorf("m2.0: unsafeLinks = true, want false")
	}
}

// V7: text that is not valid UTF-8 still yields a part that is JSON (8.8).
func TestMobileViewV7InvalidUTF8(t *testing.T) {
	at := time.Date(2026, 11, 16, 3, 21, 45, 0, time.UTC)
	snapshot := tui.Snapshot{Entries: []tui.Entry{
		{Role: "agent", Text: "bad \xff bytes", Code: "\xfe", PeerID: "\xfd", PeerKind: "\xfc", At: at, Sequence: 1,
			Calls: []tui.Receipt{{Name: "\xfb", Target: "\xfa", Status: operation.StatusReady}}},
	}}
	permissions := permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Pending: []permission.Pending{{ID: "op-\xf9", Tool: "\xf8", Scope: "\xf7"}}}
	parts := mobileParts(snapshot, permissions)
	mobileTestViewCheckIDs(t, parts, []string{"m1.0", "t1.0", "status", "a.op-\uFFFD"})

	message := mobileTestViewPart(t, parts, "m1.0")
	for key, want := range map[string]string{
		"text":     "bad \uFFFD bytes",
		"code":     "\uFFFD",
		"peerId":   "\uFFFD",
		"peerKind": "\uFFFD",
		"role":     "agent",
	} {
		if got := mobileTestViewString(t, message, key); got != want {
			t.Errorf("m1.0: %s = %q, want %q", key, got, want)
		}
	}

	calls := mobileTestViewList(t, mobileTestViewPart(t, parts, "t1.0"), "calls")
	if len(calls) != 1 {
		t.Fatalf("t1.0: %d calls, want 1", len(calls))
	}
	call, ok := calls[0].(map[string]any)
	if !ok {
		t.Fatalf("t1.0: the call is not an object")
	}
	if got := mobileTestViewString(t, call, "name"); got != "\uFFFD" {
		t.Errorf("t1.0: name = %q, want U+FFFD", got)
	}
	if got := mobileTestViewString(t, call, "target"); got != "\uFFFD" {
		t.Errorf("t1.0: target = %q, want U+FFFD", got)
	}

	approval := mobileTestViewPart(t, parts, "a.op-\uFFFD")
	if got := mobileTestViewString(t, approval, "operation"); got != "op-\uFFFD" {
		t.Errorf("approval: operation = %q, want op-U+FFFD", got)
	}
	if got := mobileTestViewString(t, approval, "tool"); got != "\uFFFD" {
		t.Errorf("approval: tool = %q, want U+FFFD", got)
	}
}

// V8: the permission state of a reply is used only for the same generation and
// a newer revision (7.4).
func TestMobileViewV8Adopts(t *testing.T) {
	view := host.View{Generation: "gen-1", Permissions: permission.ModeSnapshot{Revision: 5}}
	for _, want := range []struct {
		name     string
		view     host.View
		snapshot tui.Snapshot
		adopts   bool
	}{
		{"same generation, newer answer", view, tui.Snapshot{Generation: "gen-1", Permissions: permission.ModeSnapshot{Revision: 4}}, true},
		{"same generation, same revision", view, tui.Snapshot{Generation: "gen-1", Permissions: permission.ModeSnapshot{Revision: 5}}, false},
		{"same generation, older answer", view, tui.Snapshot{Generation: "gen-1", Permissions: permission.ModeSnapshot{Revision: 6}}, false},
		{"other generation, newer answer", view, tui.Snapshot{Generation: "gen-2", Permissions: permission.ModeSnapshot{Revision: 1}}, false},
		{"other generation, older answer", view, tui.Snapshot{Generation: "gen-2", Permissions: permission.ModeSnapshot{Revision: 9}}, false},
	} {
		if got := mobileAdopts(want.view, want.snapshot); got != want.adopts {
			t.Errorf("%s: mobileAdopts = %v, want %v", want.name, got, want.adopts)
		}
	}
}

// The order of the history parts (8.2): the sequence, then the order inside it,
// then the message of an entry before its tools.
func TestMobileViewHistoryOrder(t *testing.T) {
	for _, want := range []struct {
		a, b   string
		before bool
	}{
		{"m2.0", "m10.0", true},
		{"m10.0", "m2.0", false},
		{"m1.0", "m1.10", true},
		{"m12.0", "t12.0", true},
		{"t12.0", "m12.0", false},
		{"t12.0", "t12.1", true},
		{"t12.0", "m12.1", true},
		{"m12.1", "t12.0", false},
		{"m12.1", "m12.2", true},
		{"m12.0", "m12.0", false},
		{"t3.0", "m3.0", false},
	} {
		if got := mobileHistoryBefore(want.a, want.b); got != want.before {
			t.Errorf("mobileHistoryBefore(%q, %q) = %v, want %v", want.a, want.b, got, want.before)
		}
	}
	for _, want := range []struct{ a, b string }{
		{"m1.0", "status"},
		{"status", "m1.0"},
		{"", "m1.0"},
		{"a.op-1", "m1.0"},
		{"m1", "m2.0"},
	} {
		if mobileHistoryBefore(want.a, want.b) || mobileHistoryBefore(want.b, want.a) {
			t.Errorf("%q and %q sort against each other, want no place in the order", want.a, want.b)
		}
	}

	// The parts are in that order even when the entries are not.
	at := time.Date(2026, 11, 16, 3, 21, 45, 0, time.UTC)
	snapshot := tui.Snapshot{Entries: []tui.Entry{
		{Role: "agent", Text: "ten", At: at, Sequence: 10},
		{Role: "agent", Text: "two", At: at, Sequence: 2},
	}}
	mobileTestViewCheckIDs(t, mobileParts(snapshot, permission.ModeSnapshot{}), []string{"m2.0", "m10.0", "status"})
}

// mobileHistoryKey takes the two forms of a history part ID and nothing else
// (8.2).
func TestMobileViewHistoryKey(t *testing.T) {
	for _, want := range []struct {
		id       string
		kind     string
		sequence int64
		order    int
		ok       bool
	}{
		{"m12.0", "message", 12, 0, true},
		{"t12.1", "tools", 12, 1, true},
		{"m0.0", "message", 0, 0, true},
		{"t7.03", "tools", 7, 3, true},
		{"m9223372036854775807.0", "message", 9223372036854775807, 0, true},
		{"", "", 0, 0, false},
		{"m", "", 0, 0, false},
		{"m1", "", 0, 0, false},
		{"m1.", "", 0, 0, false},
		{"m.0", "", 0, 0, false},
		{"m1.0.0", "", 0, 0, false},
		{"m1.0 ", "", 0, 0, false},
		{" m1.0", "", 0, 0, false},
		{"x1.0", "", 0, 0, false},
		{"status", "", 0, 0, false},
		{"a.op-1", "", 0, 0, false},
		{"1.0", "", 0, 0, false},
		{"m-1.0", "", 0, 0, false},
		{"m+1.0", "", 0, 0, false},
		{"m1.-1", "", 0, 0, false},
		{"m1.1x", "", 0, 0, false},
		{"m9223372036854775808.0", "", 0, 0, false},
	} {
		kind, sequence, order, ok := mobileHistoryKey(want.id)
		if ok != want.ok || kind != want.kind || sequence != want.sequence || order != want.order {
			t.Errorf("mobileHistoryKey(%q) = %q, %d, %d, %v; want %q, %d, %d, %v",
				want.id, kind, sequence, order, ok, want.kind, want.sequence, want.order, want.ok)
		}
	}
}

// The JSON of the parts: id and kind always, the optional fields left out
// (8章), in the order of the tables.
func TestMobileViewPartJSON(t *testing.T) {
	at := time.Date(2026, 11, 16, 3, 21, 45, 0, time.UTC)
	snapshot := tui.Snapshot{Connected: true, Running: true, Entries: []tui.Entry{
		{Role: "you", Text: "hello", At: at, Sequence: 1},
	}}
	parts := mobileParts(snapshot, permission.ModeSnapshot{})
	mobileTestViewCheckIDs(t, parts, []string{"m1.0", "status"})
	for _, part := range parts {
		mobileTestViewJSON(t, part)
	}
	if got, want := string(parts[0].Data), `{"id":"m1.0","kind":"message","role":"you","text":"hello","at":"2026-11-16T03:21:45Z","clipped":false,"unsafeLinks":false}`; got != want {
		t.Errorf("message part = %s, want %s", got, want)
	}
	if got, want := string(parts[1].Data), `{"id":"status","kind":"status","connected":true,"running":true,"busy":false,"olderHistory":false}`; got != want {
		t.Errorf("status part = %s, want %s", got, want)
	}
	if strings.Contains(string(parts[0].Data), "code") {
		t.Errorf("message part carries code: %s", parts[0].Data)
	}
}
