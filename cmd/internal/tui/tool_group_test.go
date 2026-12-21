package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func toolGroupResponse(seq sessionstore.Sequence, turn session.TurnID, text string, calls ...llm.ToolCall) host.HistoryItem {
	response := llm.Response{}
	if text != "" {
		response.Output = append(response.Output, llm.Item{Type: llm.ItemMessage, Data: llm.Message{Text: text}})
	}
	for _, call := range calls {
		response.Output = append(response.Output, llm.Item{Type: llm.ItemToolCall, Data: call})
	}
	return host.HistoryItem{Sequence: seq, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{TurnID: turn, Response: response}}
}

func toolGroupStatus(seq sessionstore.Sequence, callID, name string, status operation.Status) host.HistoryItem {
	op := operation.Operation{ID: operation.ID("op-" + callID), ToolName: name, Status: status}
	return host.HistoryItem{Sequence: seq, Kind: sessionstore.ItemToolCallStatus, Data: sessionstore.ToolCallStatus{CallID: callID, Operations: []operation.Operation{op}}}
}

func toolGroupProjection(items []host.HistoryItem) []Entry {
	var entries []Entry
	for _, item := range items {
		entries = appendEntries(entries, entriesFor(item)...)
	}
	return entries
}

func TestToolGroupProjectionConsecutiveCallOnlyResponses(t *testing.T) {
	items := []host.HistoryItem{
		toolGroupResponse(1, "turn", "", llm.ToolCall{CallID: "a", Name: "antigravity_cli"}),
		toolGroupResponse(2, "turn", "", llm.ToolCall{CallID: "b", Name: "antigravity_cli"}),
		toolGroupResponse(3, "turn", "", llm.ToolCall{CallID: "c", Name: "antigravity_cli"}),
	}
	entries := toolGroupProjection(items)
	if len(entries) != 1 || len(entries[0].Calls) != 3 {
		t.Fatalf("consecutive calls: %+v", entries)
	}
	for i, want := range []string{"a", "b", "c"} {
		if entries[0].Calls[i].CallID != want {
			t.Fatalf("call order at %d: %+v", i, entries[0].Calls)
		}
	}
}

func TestToolGroupProjectionTextBreaksRun(t *testing.T) {
	items := []host.HistoryItem{
		toolGroupResponse(1, "turn", "", llm.ToolCall{CallID: "a", Name: "antigravity_cli"}),
		toolGroupResponse(2, "turn", "between"),
		toolGroupResponse(3, "turn", "", llm.ToolCall{CallID: "b", Name: "antigravity_cli"}),
	}
	entries := toolGroupProjection(items)
	if len(entries) != 3 || len(entries[0].Calls) != 1 || entries[1].Text != "between" || len(entries[2].Calls) != 1 {
		t.Fatalf("text did not break call run: %+v", entries)
	}
}

func TestToolGroupProjectionDifferentTurnBreaksRun(t *testing.T) {
	items := []host.HistoryItem{
		toolGroupResponse(1, "turn-a", "", llm.ToolCall{CallID: "a", Name: "antigravity_cli"}),
		toolGroupResponse(2, "turn-b", "", llm.ToolCall{CallID: "b", Name: "antigravity_cli"}),
	}
	entries := toolGroupProjection(items)
	if len(entries) != 2 || len(entries[0].Calls) != 1 || len(entries[1].Calls) != 1 {
		t.Fatalf("different turn merged: %+v", entries)
	}
}

func TestToolGroupProjectionErrorBreaksRun(t *testing.T) {
	failure := host.HistoryItem{Sequence: 2, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{Failure: &llm.Failure{Message: "failed", Code: "failed"}}}}
	items := []host.HistoryItem{
		toolGroupResponse(1, "turn", "", llm.ToolCall{CallID: "a", Name: "antigravity_cli"}),
		failure,
		toolGroupResponse(3, "turn", "", llm.ToolCall{CallID: "b", Name: "antigravity_cli"}),
	}
	entries := toolGroupProjection(items)
	if len(entries) != 3 || entries[1].Role != "error" || len(entries[0].Calls) != 1 || len(entries[2].Calls) != 1 {
		t.Fatalf("error did not break call run: %+v", entries)
	}
}

func TestToolGroupLiveAppendMergesCalls(t *testing.T) {
	m := NewModel("s")
	first := toolGroupResponse(1, "turn", "working", llm.ToolCall{CallID: "a", Name: "Read"})
	view := host.View{Generation: "g", Running: true, History: host.HistoryPage{Items: []host.HistoryItem{first}}}
	if err := m.apply(view); err != nil {
		t.Fatal(err)
	}
	second := toolGroupResponse(2, "turn", "", llm.ToolCall{CallID: "b", Name: "Read"})
	view.History.Items = append(view.History.Items, second)
	view.History.NextAfter = 2
	if err := m.apply(view); err != nil {
		t.Fatal(err)
	}
	entries := m.Snapshot().Entries
	if len(entries) != 1 || len(entries[0].Calls) != 2 || entries[0].Calls[0].CallID != "a" || entries[0].Calls[1].CallID != "b" {
		t.Fatalf("live append did not merge: %+v", entries)
	}
}

func TestToolGroupRenderingCollapsesCompletedAcrossResponses(t *testing.T) {
	m := NewModel("s")
	var items []host.HistoryItem
	for i := range 5 {
		seq := sessionstore.Sequence(2*i + 1)
		id := fmt.Sprintf("call-%d", i)
		items = append(items,
			toolGroupResponse(seq, "turn", "", llm.ToolCall{CallID: id, Name: "antigravity_cli", Arguments: fmt.Sprintf(`{"command":"echo %d"}`, i)}),
			toolGroupStatus(seq+1, id, "antigravity_cli", operation.StatusCompleted),
		)
	}
	items = append(items,
		toolGroupResponse(11, "turn", "", llm.ToolCall{CallID: "running", Name: "antigravity_cli", Arguments: `{"command":"sleep 30"}`}),
		toolGroupStatus(12, "running", "antigravity_cli", operation.StatusReady),
	)
	if err := m.apply(host.View{Generation: "g", Running: true, History: host.HistoryPage{Items: items}}); err != nil {
		t.Fatal(err)
	}
	s := m.Snapshot()
	if len(s.Entries) != 1 || len(s.Entries[0].Calls) != 6 {
		t.Fatalf("responses did not group: %+v", s.Entries)
	}
	rows := toolChips(s.Entries[0], s, plainUI(), makeLayout(120, 30))
	if len(rows) != 1 {
		t.Fatalf("expected one chip row, got %d", len(rows))
	}
	text := rows[0].text.plain()
	if !strings.Contains(text, "antigravity_cli ×5") || !strings.Contains(text, "▸ antigravity_cli") || strings.Count(text, "antigravity_cli") != 2 {
		t.Fatalf("chip row: %q", text)
	}
	frame := chatText(s, plainUI(), 120)
	if !strings.Contains(frame, "裏の作業  1ターン · ツール6回") {
		t.Fatalf("frame: %s", frame)
	}
}

func TestToolGroupChipCacheUpdatesWhenCallsAdded(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.cache = &bodyCache{}
	e := Entry{Role: "agent", Sequence: 5, Calls: []Receipt{{CallID: "a", Name: "Read", Target: "one.go", Status: operation.StatusCompleted}}}
	rows, _ := u.cache.chipRows(e, s, u, makeLayout(120, 30))
	first := rows[0].text.plain()
	if !strings.Contains(first, "Read one.go") || strings.Contains(first, "Write two.go") {
		t.Fatalf("first rows: %q", first)
	}
	e.Calls = append(e.Calls, Receipt{CallID: "b", Name: "Write", Target: "two.go", Status: operation.StatusCompleted})
	rows, _ = u.cache.chipRows(e, s, u, makeLayout(120, 30))
	second := rows[0].text.plain()
	if !strings.Contains(second, "Read one.go") || !strings.Contains(second, "Write two.go") {
		t.Fatalf("stale chip rows: %q", second)
	}
	if len(u.cache.chips) != 2 {
		t.Fatalf("chip cache key did not change with call count: %d", len(u.cache.chips))
	}
}
