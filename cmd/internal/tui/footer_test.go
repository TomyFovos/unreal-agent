package tui

import (
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestReplyFooterStableThroughToolsStreamingAndReattach(t *testing.T) {
	m := NewModel("s")
	selection := &sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "m", ContextWindow: 128000}
	v := host.View{Running: true, Generation: "g"}
	push := func(data any) {
		t.Helper()
		kind := sessionstore.ItemModelResponse
		if _, ok := data.(sessionstore.HostRecord); ok {
			kind = sessionstore.ItemHostRecord
		}
		v.History.NextAfter++
		v.History.Items = append(v.History.Items, host.HistoryItem{Kind: kind, Sequence: v.History.NextAfter, Data: data})
		if err := m.apply(v); err != nil {
			t.Fatal(err)
		}
	}
	push(sessionstore.HostRecord{Kind: sessionstore.HostRuntimeApplied, Selection: selection})
	response := func(input, read, output, seconds int64, tool bool) sessionstore.ModelResponse {
		r := llm.Response{Usage: llm.Usage{InputTokens: input, CachedInputTokens: read, OutputTokens: output}, Generation: &llm.GenerationStatistics{Model: "m", Tokens: llm.TokenCounts{Input: input, InputKnown: true, Output: output, OutputKnown: true}, DurationMicros: seconds * 1_000_000, Source: "provider_api"}}
		if tool {
			r.Output = []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{Name: "Read"}}}
		}
		return sessionstore.ModelResponse{Response: r}
	}
	bar := func(m *Model) string { return statisticsBar(m.Snapshot(), UIState{}, makeLayout(160, 24)).plain() }
	push(response(100, 25, 60, 2, false))
	first := bar(m)
	if !strings.Contains(first, "25.0%") || !strings.Contains(first, "30.0 tok/s") {
		t.Fatal(first)
	}
	for i := 1; i <= 20; i++ {
		m.setProgress(&host.Progress{Mode: "streaming", Epoch: uint64(i), Statistics: response(100, 100, int64(i), 1, false).Response.Generation})
		if bar(m) != first {
			t.Fatal("footer changed during streaming", bar(m))
		}
	}
	push(response(900, 810, 30, 1, true))
	if bar(m) != first {
		t.Fatal("partial tool batch was published", bar(m))
	}
	tail := NewModel("s")
	s := m.Snapshot()
	if err := tail.seedTail(host.View{Running: true, Generation: "g", History: host.HistoryPage{Older: true, Items: v.History.Items[2:]}, HistoryState: &host.HistoryState{Selection: selection, Replies: s.Replies, Generations: s.SpeedHistory}}); err != nil {
		t.Fatal(err)
	}
	if bar(tail) != first {
		t.Fatal("attach during pending reply changed the sample", bar(tail))
	}
	push(response(100, 0, 10, 3, false))
	if err := tail.apply(v); err != nil {
		t.Fatal(err)
	}
	if got := bar(m); got != bar(tail) || !strings.Contains(got, "81.0%") || !strings.Contains(got, "10.0 tok/s") || !strings.Contains(got, "100/128k") || strings.Count(got, "%") != 1 || len(m.Snapshot().SpeedHistory) != 2 {
		t.Fatal("expected token-weighted hit rate, generation-weighted speed and final request context", got, bar(tail))
	}
	push(sessionstore.HostRecord{Kind: sessionstore.HostRuntimeApplied, Selection: &sessionstore.RuntimeSelection{Provider: "another", Model: "m", ContextWindow: 256000}})
	if got := bar(m); strings.Contains(got, "81.0%") || strings.Contains(got, "10.0 tok/s") || !strings.Contains(got, "—/256k") {
		t.Fatal("previous endpoint mislabeled", got)
	}
}

func TestCursorHiddenOnlyDuringRowWrites(t *testing.T) {
	var r Renderer
	f := Frame{Width: 79, Height: 24, CursorX: 4, CursorY: 1, Lines: []string{"row", "› 猫"}}
	check := func() {
		t.Helper()
		draw := r.Draw(f)
		if !strings.HasPrefix(draw, "\x1b[?25l") || !strings.HasSuffix(draw, "\x1b[2;5H\x1b[?25h") || strings.Count(draw, "\x1b[?25h") != 1 {
			t.Fatalf("partial writes can expose a cursor away from input: %q", draw)
		}
	}
	check()
	f.Lines[0] = "changed"
	check()
	f.Width = 65
	check()
	if draw := r.Draw(f); draw != "" {
		t.Fatalf("idle visibility change: %q", draw)
	}
	f.CursorX = 2
	if draw := r.Draw(f); draw != "\x1b[2;3H" {
		t.Fatalf("unexpected cursor-only rewrite: %q", draw)
	}
	small := RenderFrame(idleSnapshot(), UIState{Input: "日本", Cursor: len("日")}, 16, 4)
	if small.CursorY != 2 || small.CursorX != 2 {
		t.Fatal("compact cursor should follow insertion point", small)
	}
}
