//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/secretguard"
)

// mobileTestOrchestrationNow is a fixed clock for every assembly test.
func mobileTestOrchestrationNow() time.Time {
	return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
}

func mobileTestOrchestrationAt(minute int) time.Time {
	return time.Date(2026, 11, 30, 2, minute, 0, 0, time.UTC)
}

// mobileTestOrchestrationSnapshot is one connected, running parent session.
func mobileTestOrchestrationSnapshot() tui.Snapshot {
	return tui.Snapshot{
		ID:        "main",
		TurnID:    "turn-1",
		Connected: true,
		Running:   true,
		Selection: &sessionstore.RuntimeSelection{Version: 1, Revision: 4, Provider: "claude-code", Model: "opus", Name: "Claude Opus", Effort: "high"},
	}
}

func mobileTestOrchestrationPanel(rows ...viewer.Row) viewer.PanelSnapshot {
	return viewer.PanelSnapshot{ParentID: "main", Selected: "main", Rows: rows}
}

func mobileTestOrchestrationChildRow(id string, ops ...viewer.OperationRow) viewer.Row {
	return viewer.Row{ID: session.ID(id), ParentID: "main", Depth: 1, Generation: id + "-generation", ParentRuntime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusReady, Operations: ops}
}

// mobileTestOrchestrationJSON encodes the round the way the stream layer will
// and decodes it into generic values, so assertions check the wire shape.
func mobileTestOrchestrationJSON(t *testing.T, update mobileOrchestrationUpdate) map[string]any {
	t.Helper()
	data, err := json.Marshal(update)
	if err != nil {
		t.Fatalf("marshal update: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode update %s: %v", data, err)
	}
	return decoded
}

func mobileTestOrchestrationObject(t *testing.T, value any, at string) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s is not an object: %#v", at, value)
	}
	return object
}

func mobileTestOrchestrationKeys(t *testing.T, object map[string]any, at string, want ...string) {
	t.Helper()
	got := make([]string, 0, len(object))
	for key := range object {
		got = append(got, key)
	}
	sort.Strings(got)
	sorted := append([]string(nil), want...)
	sort.Strings(sorted)
	if !slices.Equal(got, sorted) {
		t.Fatalf("%s keys = %v, want %v", at, got, sorted)
	}
}

func mobileTestOrchestrationString(t *testing.T, object map[string]any, key, at string) string {
	t.Helper()
	value, ok := object[key].(string)
	if !ok {
		t.Fatalf("%s.%s is not a string: %#v", at, key, object[key])
	}
	return value
}

func mobileTestOrchestrationAbsent(t *testing.T, object map[string]any, key, at string) {
	t.Helper()
	if value, ok := object[key]; ok {
		t.Fatalf("%s.%s should be omitted, got %#v", at, key, value)
	}
}

func mobileTestOrchestrationAgents(t *testing.T, update map[string]any) []map[string]any {
	t.Helper()
	values, ok := update["agents"].([]any)
	if !ok {
		t.Fatalf("update.agents is not a list: %#v", update["agents"])
	}
	agents := make([]map[string]any, 0, len(values))
	for i, value := range values {
		agents = append(agents, mobileTestOrchestrationObject(t, value, fmt.Sprintf("agents[%d]", i)))
	}
	return agents
}

func mobileTestOrchestrationAgent(t *testing.T, update map[string]any, id string) map[string]any {
	t.Helper()
	for _, agent := range mobileTestOrchestrationAgents(t, update) {
		if agent["id"] == id {
			return agent
		}
	}
	t.Fatalf("agent %q missing from %v", id, update["agents"])
	return nil
}

func mobileTestOrchestrationOrder(t *testing.T, update map[string]any) []string {
	t.Helper()
	values, ok := update["order"].([]any)
	if !ok {
		t.Fatalf("update.order is not a list: %#v", update["order"])
	}
	order := make([]string, 0, len(values))
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			t.Fatalf("update.order has a non-string: %#v", value)
		}
		order = append(order, text)
	}
	return order
}

func mobileTestOrchestrationTexts(t *testing.T, object map[string]any, key, at string) []string {
	t.Helper()
	values, ok := object[key].([]any)
	if !ok {
		t.Fatalf("%s.%s is not a list: %#v", at, key, object[key])
	}
	texts := make([]string, 0, len(values))
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			t.Fatalf("%s.%s has a non-string: %#v", at, key, value)
		}
		texts = append(texts, text)
	}
	return texts
}

func mobileTestOrchestrationOperations(t *testing.T, agent map[string]any, at string) []map[string]any {
	t.Helper()
	values, ok := agent["operations"].([]any)
	if !ok {
		t.Fatalf("%s.operations is not a list: %#v", at, agent["operations"])
	}
	ops := make([]map[string]any, 0, len(values))
	for i, value := range values {
		ops = append(ops, mobileTestOrchestrationObject(t, value, fmt.Sprintf("%s.operations[%d]", at, i)))
	}
	return ops
}

// N1: a main agent, a child, and a grandchild have the 5.2 shape; zero times
// and empty fields are omitted.
func TestMobileOrchestrationN1Shape(t *testing.T) {
	now := mobileTestOrchestrationNow()
	mainRow := viewer.Row{ID: "main", CreatedAt: time.Date(2026, 11, 30, 2, 30, 0, 0, time.UTC)}
	child := viewer.Row{
		ID: "child-a", ParentID: "main", Depth: 1, Generation: "child-a-generation",
		ParentRuntime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusReady,
		Label: "調査をまとめる", CreatedAt: time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC),
		LastActivityAt: time.Date(2026, 11, 30, 3, 11, 40, 0, time.UTC),
		Selection:      &sessionstore.RuntimeSelection{Version: 1, Provider: "openai-codex", Model: "gpt-6.1-sol", Effort: "max"},
		Operations: []viewer.OperationRow{
			{ID: "read", Tool: "read", Target: "harness/viewer/panel.go", Status: operation.StatusCompleted, Sequence: 1},
			{ID: "grep", Tool: "grep", Target: `"Panel" harness/viewer`, Status: operation.StatusReady, Sequence: 2},
		},
	}
	grandchild := viewer.Row{
		ID: "child-a1", ParentID: "child-a", Depth: 2, Generation: "child-a1-generation",
		ParentRuntime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusReady,
	}
	update := mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(mainRow, child, grandchild), now)
	decoded := mobileTestOrchestrationJSON(t, update)

	mobileTestOrchestrationKeys(t, decoded, "update", "agents", "hidden", "loaded", "order")
	if decoded["loaded"] != true {
		t.Fatalf("loaded = %#v, want true", decoded["loaded"])
	}
	if decoded["hidden"] != float64(0) {
		t.Fatalf("hidden = %#v, want 0", decoded["hidden"])
	}
	if order := mobileTestOrchestrationOrder(t, decoded); !slices.Equal(order, []string{"main", "child-a", "child-a1"}) {
		t.Fatalf("order = %v", order)
	}
	if agents := mobileTestOrchestrationAgents(t, decoded); len(agents) != 3 {
		t.Fatalf("agents = %d, want 3", len(agents))
	}

	main := mobileTestOrchestrationAgent(t, decoded, "main")
	mobileTestOrchestrationKeys(t, main, "main", "id", "depth", "label", "status", "model", "startedAt", "activity")
	if main["depth"] != float64(0) || main["label"] != "メイン" || main["status"] != "waiting" {
		t.Fatalf("main = %#v", main)
	}
	if got := mobileTestOrchestrationString(t, main, "startedAt", "main"); got != "2026-11-30T02:30:00Z" {
		t.Fatalf("main.startedAt = %q", got)
	}
	if got := mobileTestOrchestrationString(t, main, "activity", "main"); got != "子 2件 作業中" {
		t.Fatalf("main.activity = %q", got)
	}
	mainModel := mobileTestOrchestrationObject(t, main["model"], "main.model")
	mobileTestOrchestrationKeys(t, mainModel, "main.model", "provider", "model", "name", "effort")
	if mainModel["provider"] != "claude-code" || mainModel["model"] != "opus" || mainModel["name"] != "Claude Opus" || mainModel["effort"] != "high" {
		t.Fatalf("main.model = %#v", mainModel)
	}

	gotChild := mobileTestOrchestrationAgent(t, decoded, "child-a")
	mobileTestOrchestrationKeys(t, gotChild, "child-a", "id", "parentId", "depth", "label", "status", "model", "startedAt", "lastActivityAt", "activity", "operations")
	if gotChild["parentId"] != "main" || gotChild["depth"] != float64(1) || gotChild["label"] != "調査をまとめる" || gotChild["status"] != "running" {
		t.Fatalf("child = %#v", gotChild)
	}
	if got := mobileTestOrchestrationString(t, gotChild, "startedAt", "child-a"); got != "2026-11-30T03:00:00Z" {
		t.Fatalf("child.startedAt = %q", got)
	}
	if got := mobileTestOrchestrationString(t, gotChild, "lastActivityAt", "child-a"); got != "2026-11-30T03:11:40Z" {
		t.Fatalf("child.lastActivityAt = %q", got)
	}
	if got := mobileTestOrchestrationString(t, gotChild, "activity", "child-a"); got != `grep "Panel" harness/viewer` {
		t.Fatalf("child.activity = %q", got)
	}
	childModel := mobileTestOrchestrationObject(t, gotChild["model"], "child-a.model")
	mobileTestOrchestrationKeys(t, childModel, "child-a.model", "provider", "model", "effort")
	if childModel["provider"] != "openai-codex" || childModel["model"] != "gpt-6.1-sol" || childModel["effort"] != "max" {
		t.Fatalf("child.model = %#v", childModel)
	}
	ops := mobileTestOrchestrationOperations(t, gotChild, "child-a")
	if len(ops) != 2 {
		t.Fatalf("child.operations = %d, want 2", len(ops))
	}
	if ops[0]["name"] != "grep" || ops[0]["target"] != `"Panel" harness/viewer` || ops[0]["status"] != "ready" {
		t.Fatalf("child.operations[0] = %#v", ops[0])
	}
	if ops[1]["name"] != "read" || ops[1]["target"] != "harness/viewer/panel.go" || ops[1]["status"] != "completed" {
		t.Fatalf("child.operations[1] = %#v", ops[1])
	}

	grand := mobileTestOrchestrationAgent(t, decoded, "child-a1")
	mobileTestOrchestrationKeys(t, grand, "child-a1", "id", "parentId", "depth", "label", "status")
	if grand["parentId"] != "child-a" || grand["depth"] != float64(2) || grand["label"] != "子エージェント" || grand["status"] != "running" {
		t.Fatalf("grandchild = %#v", grand)
	}
}

// N2: the main words, the child words (stopped becomes ended), and all unknown
// while disconnected.
func TestMobileOrchestrationN2Status(t *testing.T) {
	now := mobileTestOrchestrationNow()
	mainRow := viewer.Row{ID: "main"}
	for _, tc := range []struct {
		name string
		edit func(*tui.Snapshot)
		want string
	}{
		{"running", func(s *tui.Snapshot) { s.WaitingForModel = true }, "running"},
		{"waiting", func(s *tui.Snapshot) {}, "waiting"},
		{"stopped", func(s *tui.Snapshot) { s.Running = false }, "stopped"},
		{"failed", func(s *tui.Snapshot) { s.Failure = "boom" }, "failed"},
		{"unknown", func(s *tui.Snapshot) { s.Connected = false }, "unknown"},
	} {
		s := mobileTestOrchestrationSnapshot()
		tc.edit(&s)
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(s, mobileTestOrchestrationPanel(mainRow), now))
		if got := mobileTestOrchestrationString(t, mobileTestOrchestrationAgent(t, decoded, "main"), "status", "main"); got != tc.want {
			t.Errorf("%s: main status = %q, want %q", tc.name, got, tc.want)
		}
	}

	children := []viewer.Row{
		{ID: "child-running", ParentID: "main", Depth: 1, Generation: "g", ParentRuntime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusReady},
		{ID: "child-canceling", ParentID: "main", Depth: 1, Generation: "g", ParentRuntime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusCanceling},
		{ID: "child-done", ParentID: "main", Depth: 1, Generation: "g", Finish: &viewer.Finish{Status: "success", RecordedAt: mobileTestOrchestrationAt(10)}},
		{ID: "child-failed", ParentID: "main", Depth: 1, Generation: "g", Finish: &viewer.Finish{Status: "failure", RecordedAt: mobileTestOrchestrationAt(20)}},
		{ID: "child-canceled", ParentID: "main", Depth: 1, Generation: "g", ParentRuntime: viewer.RuntimeStopped, ParentOperationStatus: operation.StatusCanceled},
		{ID: "child-ended", ParentID: "main", Depth: 1, Generation: "g", ParentRuntime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusCompleted},
		{ID: "child-unknown", ParentID: "main", Depth: 1, Generation: "g", Finish: &viewer.Finish{Status: "pending"}},
	}
	want := map[string]string{
		"child-running":   "running",
		"child-canceling": "canceling",
		"child-done":      "done",
		"child-failed":    "failed",
		"child-canceled":  "canceled",
		"child-ended":     "ended",
		"child-unknown":   "unknown",
	}
	rows := append([]viewer.Row{mainRow}, children...)
	decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(rows...), now))
	for id, status := range want {
		if got := mobileTestOrchestrationString(t, mobileTestOrchestrationAgent(t, decoded, id), "status", id); got != status {
			t.Errorf("child %s status = %q, want %q", id, got, status)
		}
	}

	disconnected := mobileTestOrchestrationSnapshot()
	disconnected.Connected = false
	decoded = mobileTestOrchestrationJSON(t, mobileBuildOrchestration(disconnected, mobileTestOrchestrationPanel(rows...), now))
	for _, agent := range mobileTestOrchestrationAgents(t, decoded) {
		if agent["status"] != "unknown" {
			t.Errorf("disconnected agent %v status = %#v, want unknown", agent["id"], agent["status"])
		}
	}
}

// N3: every row of 5.3's activity rules, including the tool/input prefixes and
// the claude_code name expansion.
func TestMobileOrchestrationN3Activity(t *testing.T) {
	now := mobileTestOrchestrationNow()
	t.Run("operation", func(t *testing.T) {
		mainRow := viewer.Row{ID: "main", Operations: []viewer.OperationRow{
			{ID: "op-read", Tool: "read", Target: "a.go", Status: operation.StatusReady, Sequence: 3},
			{ID: "op-bash", Tool: "Bash", Target: "make test", Status: operation.StatusReady, Sequence: 4},
			{ID: "op-spawn", Tool: "SubagentStart", Target: "do work", Status: operation.StatusReady, Sequence: 9},
			{ID: "op-done", Tool: "read", Target: "done.go", Status: operation.StatusCompleted, Sequence: 8},
		}}
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(mainRow), now))
		main := mobileTestOrchestrationAgent(t, decoded, "main")
		if got := mobileTestOrchestrationString(t, main, "status", "main"); got != "waiting" {
			t.Fatalf("main status = %q", got)
		}
		if got := mobileTestOrchestrationString(t, main, "activity", "main"); got != "Bash make test" {
			t.Fatalf("main activity = %q", got)
		}
	})
	t.Run("thinking", func(t *testing.T) {
		s := mobileTestOrchestrationSnapshot()
		s.WaitingForModel = true
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(s, mobileTestOrchestrationPanel(viewer.Row{ID: "main"}), now))
		if got := mobileTestOrchestrationString(t, mobileTestOrchestrationAgent(t, decoded, "main"), "activity", "main"); got != "考え中" {
			t.Fatalf("main activity = %q", got)
		}
	})
	t.Run("children", func(t *testing.T) {
		child := mobileTestOrchestrationChildRow("child-a")
		grandchild := viewer.Row{ID: "child-a1", ParentID: "child-a", Depth: 2, Generation: "g", ParentRuntime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusCanceling}
		rows := []viewer.Row{{ID: "main"}, child, grandchild}
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(rows...), now))
		if got := mobileTestOrchestrationString(t, mobileTestOrchestrationAgent(t, decoded, "main"), "activity", "main"); got != "子 2件 作業中" {
			t.Fatalf("main activity = %q", got)
		}
	})
	t.Run("tool", func(t *testing.T) {
		child := mobileTestOrchestrationChildRow("child-a")
		child.Activity = "tool: Bash go test ./..."
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(viewer.Row{ID: "main"}, child), now))
		if got := mobileTestOrchestrationString(t, mobileTestOrchestrationAgent(t, decoded, "child-a"), "activity", "child-a"); got != "Bash go test ./..." {
			t.Fatalf("child activity = %q", got)
		}
	})
	t.Run("input", func(t *testing.T) {
		child := mobileTestOrchestrationChildRow("child-a")
		child.Activity = "input: 直して"
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(viewer.Row{ID: "main"}, child), now))
		if got := mobileTestOrchestrationString(t, mobileTestOrchestrationAgent(t, decoded, "child-a"), "activity", "child-a"); got != "受信: 直して" {
			t.Fatalf("child activity = %q", got)
		}
	})
	t.Run("claude_code", func(t *testing.T) {
		child := mobileTestOrchestrationChildRow("child-a", viewer.OperationRow{ID: "cc", Tool: "claude_code", Target: `grep "Panel" harness/viewer`, Status: operation.StatusReady, Sequence: 1})
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(viewer.Row{ID: "main"}, child), now))
		agent := mobileTestOrchestrationAgent(t, decoded, "child-a")
		if got := mobileTestOrchestrationString(t, agent, "activity", "child-a"); got != `grep "Panel" harness/viewer` {
			t.Fatalf("child activity = %q", got)
		}
		ops := mobileTestOrchestrationOperations(t, agent, "child-a")
		if len(ops) != 1 || ops[0]["name"] != "grep" || ops[0]["target"] != `"Panel" harness/viewer` {
			t.Fatalf("child operations = %#v", ops)
		}
	})
	t.Run("operation-wins", func(t *testing.T) {
		child := mobileTestOrchestrationChildRow("child-a", viewer.OperationRow{ID: "op", Tool: "read", Target: "a.go", Status: operation.StatusReady, Sequence: 1})
		child.Activity = "tool: old"
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(viewer.Row{ID: "main"}, child), now))
		if got := mobileTestOrchestrationString(t, mobileTestOrchestrationAgent(t, decoded, "child-a"), "activity", "child-a"); got != "read a.go" {
			t.Fatalf("child activity = %q", got)
		}
	})
}

// N4: every unfinished operation and the newest ten finished ones, spawn
// operations left out, a 160-character target cut, and no operations for a
// finished child.
func TestMobileOrchestrationN4Operations(t *testing.T) {
	now := mobileTestOrchestrationNow()
	ops := []viewer.OperationRow{
		{ID: "u1", Tool: "read", Target: "u1.go", Status: operation.StatusReady, Sequence: 1},
		{ID: "u4", Tool: "read", Target: "u4.go", Status: operation.StatusAwaiting, Sequence: 1},
		{ID: "u3", Tool: "read", Target: "u3.go", Status: operation.StatusCanceling, Sequence: 2},
		{ID: "u2", Tool: "read", Target: "u2.go", Status: operation.StatusReady, Sequence: 3},
		{ID: "spawn", Tool: "SubagentStart", Target: "task body", Status: operation.StatusReady, Sequence: 99},
	}
	for i := 12; i <= 21; i++ {
		ops = append(ops, viewer.OperationRow{ID: operation.ID(fmt.Sprintf("f%d", i)), Tool: "read", Target: fmt.Sprintf("f%d.go", i), Status: operation.StatusCompleted, Sequence: sessionstore.Sequence(i)})
	}
	child := mobileTestOrchestrationChildRow("child-ops", ops...)
	long := mobileTestOrchestrationChildRow("child-long", viewer.OperationRow{ID: "long", Tool: "read", Target: strings.Repeat("あ", 200), Status: operation.StatusReady, Sequence: 1})
	exact := mobileTestOrchestrationChildRow("child-exact", viewer.OperationRow{ID: "exact", Tool: "read", Target: strings.Repeat("b", 160), Status: operation.StatusReady, Sequence: 1})
	done := mobileTestOrchestrationChildRow("child-done", viewer.OperationRow{ID: "done", Tool: "read", Target: "a.go", Status: operation.StatusCompleted, Sequence: 1})
	done.Finish = &viewer.Finish{Status: "success", RecordedAt: mobileTestOrchestrationAt(30)}
	unknown := mobileTestOrchestrationChildRow("child-unknown", viewer.OperationRow{ID: "pending", Tool: "read", Target: "p.go", Status: operation.StatusReady, Sequence: 1})
	unknown.Finish = &viewer.Finish{Status: "pending"}

	rows := []viewer.Row{{ID: "main"}, child, long, exact, done, unknown}
	decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(rows...), now))

	gotAgent := mobileTestOrchestrationAgent(t, decoded, "child-ops")
	gotOps := mobileTestOrchestrationOperations(t, gotAgent, "child-ops")
	want := []string{"u2.go", "u3.go", "u1.go", "u4.go", "f21.go", "f20.go", "f19.go", "f18.go", "f17.go", "f16.go", "f15.go", "f14.go", "f13.go", "f12.go"}
	if len(gotOps) != len(want) {
		t.Fatalf("child-ops operations = %d, want %d", len(gotOps), len(want))
	}
	for i, op := range gotOps {
		if op["name"] == "SubagentStart" {
			t.Fatalf("child-ops %d is a spawn operation: %#v", i, op)
		}
		if op["target"] != want[i] {
			t.Fatalf("child-ops %d target = %#v, want %q", i, op["target"], want[i])
		}
	}
	if gotOps[0]["status"] != "ready" || gotOps[1]["status"] != "canceling" || gotOps[2]["status"] != "ready" || gotOps[3]["status"] != "awaiting" {
		t.Fatalf("child-ops statuses = %#v", gotOps)
	}
	if gotOps[4]["status"] != "completed" {
		t.Fatalf("child-ops finished status = %#v", gotOps[4])
	}
	if got := mobileTestOrchestrationString(t, gotAgent, "activity", "child-ops"); got != "read u2.go" {
		t.Fatalf("child-ops activity = %q", got)
	}

	longOps := mobileTestOrchestrationOperations(t, mobileTestOrchestrationAgent(t, decoded, "child-long"), "child-long")
	if len(longOps) != 1 {
		t.Fatalf("child-long operations = %d", len(longOps))
	}
	longTarget := mobileTestOrchestrationString(t, longOps[0], "target", "child-long")
	if longTarget != strings.Repeat("あ", 160)+"…" || len([]rune(longTarget)) != 161 {
		t.Fatalf("child-long target = %q (runes %d)", longTarget, len([]rune(longTarget)))
	}

	exactOps := mobileTestOrchestrationOperations(t, mobileTestOrchestrationAgent(t, decoded, "child-exact"), "child-exact")
	if got := mobileTestOrchestrationString(t, exactOps[0], "target", "child-exact"); got != strings.Repeat("b", 160) {
		t.Fatalf("child-exact target cut at %d runes", len([]rune(got)))
	}

	mobileTestOrchestrationAbsent(t, mobileTestOrchestrationAgent(t, decoded, "child-done"), "operations", "child-done")
	if ops := mobileTestOrchestrationOperations(t, mobileTestOrchestrationAgent(t, decoded, "child-unknown"), "child-unknown"); len(ops) != 1 {
		t.Fatalf("child-unknown operations = %d, want 1", len(ops))
	}
}

// A secret-looking target becomes [protected] in both the operation list and
// the current-operation activity, as PC's topologyText hides it.
func TestMobileOrchestrationProtectedTarget(t *testing.T) {
	const target = "token=abc123"
	if !secretguard.Sensitive(target) {
		t.Fatalf("fixture %q does not look secret to the guard", target)
	}
	child := mobileTestOrchestrationChildRow("child-secret", viewer.OperationRow{ID: "secret", Tool: "read", Target: target, Status: operation.StatusReady, Sequence: 1})
	decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(viewer.Row{ID: "main"}, child), mobileTestOrchestrationNow()))
	agent := mobileTestOrchestrationAgent(t, decoded, "child-secret")
	if got := mobileTestOrchestrationString(t, agent, "activity", "child-secret"); got != "read [protected]" {
		t.Fatalf("child activity = %q", got)
	}
	ops := mobileTestOrchestrationOperations(t, agent, "child-secret")
	if len(ops) != 1 || ops[0]["name"] != "read" || ops[0]["target"] != "[protected]" {
		t.Fatalf("child operations = %#v", ops)
	}
}

// N5: finish text is redacted, keeps newlines, drops control characters, and
// still encodes when the input is not valid UTF-8.
func TestMobileOrchestrationN5Finish(t *testing.T) {
	now := mobileTestOrchestrationNow()
	finish := &viewer.Finish{
		Status:       "success",
		RecordedAt:   mobileTestOrchestrationAt(48),
		Summary:      "done api_key=supersecret\nsecond line\x01 tail",
		ChangedFiles: []string{"main.go", "password=hunter2"},
		Tests:        []string{"go test ./..."},
	}
	row := viewer.Row{ID: "child-a", ParentID: "main", Depth: 1, Finish: finish}
	update := mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(viewer.Row{ID: "main"}, row), now)
	decoded := mobileTestOrchestrationJSON(t, update)
	agent := mobileTestOrchestrationAgent(t, decoded, "child-a")
	if got := mobileTestOrchestrationString(t, agent, "status", "child-a"); got != "done" {
		t.Fatalf("status = %q", got)
	}
	if got := mobileTestOrchestrationString(t, agent, "endedAt", "child-a"); got != "2026-11-30T02:48:00Z" {
		t.Fatalf("endedAt = %q", got)
	}
	report := mobileTestOrchestrationObject(t, agent["finish"], "child-a.finish")
	mobileTestOrchestrationKeys(t, report, "child-a.finish", "summary", "changedFiles", "tests", "blockers")
	summary := mobileTestOrchestrationString(t, report, "summary", "child-a.finish")
	if summary != "done [REDACTED]\nsecond line tail" {
		t.Fatalf("summary = %q", summary)
	}
	if changed := mobileTestOrchestrationTexts(t, report, "changedFiles", "child-a.finish"); !slices.Equal(changed, []string{"main.go", "[REDACTED]"}) {
		t.Fatalf("changedFiles = %v", changed)
	}
	if tests := mobileTestOrchestrationTexts(t, report, "tests", "child-a.finish"); !slices.Equal(tests, []string{"go test ./..."}) {
		t.Fatalf("tests = %v", tests)
	}
	if blockers := mobileTestOrchestrationTexts(t, report, "blockers", "child-a.finish"); len(blockers) != 0 {
		t.Fatalf("blockers = %v", blockers)
	}
	data, err := json.Marshal(update)
	if err != nil {
		t.Fatalf("marshal update: %v", err)
	}
	if !strings.Contains(string(data), `"blockers":[]`) {
		t.Fatalf("empty blockers are not an empty array: %s", data)
	}

	broken := &viewer.Finish{Status: "success", Summary: "bad \xff byte"}
	brokenRow := viewer.Row{ID: "child-b", ParentID: "main", Depth: 1, Finish: broken}
	decoded = mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(viewer.Row{ID: "main"}, brokenRow), now))
	brokenReport := mobileTestOrchestrationObject(t, mobileTestOrchestrationAgent(t, decoded, "child-b")["finish"], "child-b.finish")
	if got := mobileTestOrchestrationString(t, brokenReport, "summary", "child-b.finish"); got != "bad \uFFFD byte" {
		t.Fatalf("invalid UTF-8 summary = %q", got)
	}
}

// N6: more than 170 children put the extra count in hidden and keep moving
// children first; 600 parent operations hide no child.
func TestMobileOrchestrationN6OrderHidden(t *testing.T) {
	now := mobileTestOrchestrationNow()
	t.Run("hidden", func(t *testing.T) {
		rows := make([]viewer.Row, 0, 172)
		rows = append(rows, viewer.Row{ID: "main"})
		for i := 0; i < 171; i++ {
			rows = append(rows, mobileTestOrchestrationChildRow(fmt.Sprintf("child-%03d", i)))
		}
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(rows...), now))
		if decoded["hidden"] != float64(1) {
			t.Fatalf("hidden = %#v, want 1", decoded["hidden"])
		}
		want := make([]string, 0, 171)
		want = append(want, "main")
		for i := 0; i < 170; i++ {
			want = append(want, fmt.Sprintf("child-%03d", i))
		}
		if order := mobileTestOrchestrationOrder(t, decoded); !slices.Equal(order, want) {
			t.Fatalf("order = %v", order)
		}
		if agents := mobileTestOrchestrationAgents(t, decoded); len(agents) != 171 {
			t.Fatalf("agents = %d, want 171", len(agents))
		}
	})

	t.Run("order", func(t *testing.T) {
		rows := []viewer.Row{
			{ID: "main"},
			{ID: "done-old", ParentID: "main", Depth: 1, Finish: &viewer.Finish{Status: "success", RecordedAt: mobileTestOrchestrationAt(48)}},
			{ID: "canceled", ParentID: "main", Depth: 1, Generation: "g", ParentRuntime: viewer.RuntimeStopped, ParentOperationStatus: operation.StatusCanceled},
			mobileTestOrchestrationChildRow("run-a"),
			{ID: "done-new", ParentID: "main", Depth: 1, Finish: &viewer.Finish{Status: "success", RecordedAt: mobileTestOrchestrationAt(55)}},
			{ID: "run-b", ParentID: "main", Depth: 1, Generation: "g", ParentRuntime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusCanceling},
			{ID: "ended", ParentID: "main", Depth: 1, Generation: "g", ParentRuntime: viewer.RuntimeRunning, ParentOperationStatus: operation.StatusCompleted},
		}
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(rows...), now))
		want := []string{"main", "run-a", "run-b", "done-new", "done-old", "canceled", "ended"}
		if order := mobileTestOrchestrationOrder(t, decoded); !slices.Equal(order, want) {
			t.Fatalf("order = %v, want %v", order, want)
		}
	})

	t.Run("operations", func(t *testing.T) {
		s := mobileTestOrchestrationSnapshot()
		parentRow := viewer.Row{ID: "main"}
		for i := 0; i < 600; i++ {
			id := operation.ID(fmt.Sprintf("op-%03d", i))
			s.Operations = append(s.Operations, operation.Operation{ID: id, Type: "tool", Status: operation.StatusCompleted})
			parentRow.Operations = append(parentRow.Operations, viewer.OperationRow{ID: id, Tool: "read", Target: "a.go", Status: operation.StatusCompleted, Sequence: sessionstore.Sequence(i)})
		}
		done := mobileTestOrchestrationChildRow("child-done")
		done.Finish = &viewer.Finish{Status: "success", RecordedAt: mobileTestOrchestrationAt(30)}
		rows := []viewer.Row{parentRow, mobileTestOrchestrationChildRow("child-run"), done}
		decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(s, mobileTestOrchestrationPanel(rows...), now))
		if decoded["hidden"] != float64(0) {
			t.Fatalf("hidden = %#v, want 0", decoded["hidden"])
		}
		if agents := mobileTestOrchestrationAgents(t, decoded); len(agents) != 3 {
			t.Fatalf("agents = %d, want 3", len(agents))
		}
		ops := mobileTestOrchestrationOperations(t, mobileTestOrchestrationAgent(t, decoded, "main"), "main")
		if len(ops) != 600 {
			t.Fatalf("main operations = %d, want 600", len(ops))
		}
	})
}

// N6b: the Host snapshot wins over the parent row's old status, receipts fill
// missing targets, and names pass through SafeText.
func TestMobileOrchestrationN6bMainOperations(t *testing.T) {
	now := mobileTestOrchestrationNow()
	s := mobileTestOrchestrationSnapshot()
	s.Operations = []operation.Operation{
		{ID: "op-a", ToolName: "grep", Type: "shell", Status: operation.StatusCompleted},
		{ID: "op-b", ToolName: "read", Type: "fs", Status: operation.StatusCompleted},
		{ID: "op-c", ToolName: "Bash", Type: "shell", Status: operation.StatusCanceled},
		{ID: "op-d", ToolName: "bad\x1bname", Status: operation.StatusReady},
		{ID: "op-e", Type: "shell", Status: operation.StatusAwaiting},
		{ID: "op-f", Status: operation.StatusReady},
	}
	s.Entries = []tui.Entry{
		{
			Sequence: 7,
			Calls: []tui.Receipt{
				{Target: "wrong/a.go", Operations: []operation.ID{"op-a"}},
				{Target: "filled/b.go", Operations: []operation.ID{"op-b"}},
			},
		},
		{Sequence: 9, Calls: []tui.Receipt{{Target: "filled/c.go", Operations: []operation.ID{"op-c"}}}},
	}
	mainRow := viewer.Row{ID: "main", Operations: []viewer.OperationRow{
		{ID: "op-a", Tool: "grep", Target: "old.go", Status: operation.StatusReady, Sequence: 1},
		{ID: "op-b", Tool: "read", Status: operation.StatusReady},
	}}
	decoded := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(s, mobileTestOrchestrationPanel(mainRow), now))
	ops := mobileTestOrchestrationOperations(t, mobileTestOrchestrationAgent(t, decoded, "main"), "main")
	want := []struct{ name, target, status string }{
		{"Bash", "filled/c.go", "canceled"},
		{"read", "filled/b.go", "completed"},
		{"grep", "old.go", "completed"},
		{"badname", "", "ready"},
		{"shell", "", "awaiting"},
		{"operation", "", "ready"},
	}
	if len(ops) != len(want) {
		t.Fatalf("main operations = %d, want %d: %#v", len(ops), len(want), ops)
	}
	for i, item := range want {
		op := ops[i]
		if op["name"] != item.name || op["target"] != item.target || op["status"] != item.status {
			t.Fatalf("main operations[%d] = %#v, want %+v", i, op, item)
		}
	}
}

// N7: loaded follows the parent row's presence, and startedAt follows its time.
func TestMobileOrchestrationN7Loaded(t *testing.T) {
	now := mobileTestOrchestrationNow()
	child := mobileTestOrchestrationChildRow("child-a")
	missing := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(child), now))
	if missing["loaded"] != false {
		t.Fatalf("loaded without parent row = %#v, want false", missing["loaded"])
	}
	mobileTestOrchestrationAbsent(t, mobileTestOrchestrationAgent(t, missing, "main"), "startedAt", "main")

	mainRow := viewer.Row{ID: "main", CreatedAt: time.Date(2026, 11, 30, 2, 30, 0, 0, time.UTC)}
	present := mobileTestOrchestrationJSON(t, mobileBuildOrchestration(mobileTestOrchestrationSnapshot(), mobileTestOrchestrationPanel(mainRow, child), now))
	if present["loaded"] != true {
		t.Fatalf("loaded with parent row = %#v, want true", present["loaded"])
	}
	if got := mobileTestOrchestrationString(t, mobileTestOrchestrationAgent(t, present, "main"), "startedAt", "main"); got != "2026-11-30T02:30:00Z" {
		t.Fatalf("main.startedAt = %q", got)
	}
}

func TestMobileNamedSessionParentIDs(t *testing.T) {
	s := mobileTestOrchestrationSnapshot()
	s.ID = "project"
	panel := viewer.PanelSnapshot{ParentID: s.ID, Selected: s.ID, Rows: []viewer.Row{{ID: s.ID}}}
	want := map[string]string{"main": ""}
	for _, lead := range []string{"lead-a", "lead-b", "lead-c", "lead-d"} {
		row := mobileTestOrchestrationChildRow(lead)
		row.ParentID = s.ID
		panel.Rows = append(panel.Rows, row)
		want[lead] = "main"
		for _, suffix := range []string{"-1", "-2", "-3"} {
			worker := mobileTestOrchestrationChildRow(lead + suffix)
			worker.Depth, worker.ParentID = 2, row.ID
			panel.Rows = append(panel.Rows, worker)
			want[string(worker.ID)] = lead
		}
	}
	update := mobileBuildOrchestrationDisplaying(s, panel, time.Now(), mobileDisplay{})
	for _, agent := range update.Agents {
		if parent, ok := want[agent.ID]; !ok || parent != agent.ParentID {
			t.Fatalf("agent %s got parent %q, want %q", agent.ID, agent.ParentID, parent)
		}
		delete(want, agent.ID)
	}
	if len(want) > 0 {
		t.Fatalf("missing agents: %v", want)
	}
}
