package contextbuilder

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRepeatedReadKeepsFullPage(t *testing.T) {
	for _, tc := range []struct {
		name, args string
	}{
		{name: "RecordShow", args: `{"locator":"rec:fixture/1"}`},
		{name: "RecordFind", args: `{"text":"evidence"}`},
	} {
		for _, rebuild := range []bool{false, true} {
			mode := "derive"
			if rebuild {
				mode = "rebuild"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				f := newContextFixture(t, "openai-codex", contextengine.Config{
					WindowThresholdTokens: 10_000, L2TargetTokens: 1_000, InputBudget: 50_000,
				})
				f.b.SetWindowSource("fixture", nil)
				if rebuild {
					f.turn(t, "old", "Earlier work", strings.Repeat("old work ", 5_000))
				}
				f.user(t, "start", "Review the evidence.")
				page := strings.Repeat("a full page of evidence ", 100)
				add := func(id string) {
					t.Helper()
					tid := session.TurnID(id)
					f.item(t, sessionstore.ItemTurn, session.Turn{ID: tid, Type: session.TurnRegular})
					f.item(t, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: tid, Response: llm.Response{Output: []llm.Item{fixtureCall(id, tc.name, tc.args)}}})
					f.sequence++
					f.b.SetHistoryItem(sessionstore.Item{Sequence: f.sequence, Kind: sessionstore.ItemToolCallStatus, Data: sessionstore.ToolCallStatus{TurnID: tid, CallID: id, Operations: []operation.Operation{{Status: operation.StatusCompleted}}}})
					f.b.AddTypedToolResult(llm.ToolResult{CallID: id, State: llm.ToolResultSucceeded, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: page}}}, false)
				}
				add("first")
				add("second")
				items := f.b.deriveItems()
				if rebuild {
					var records []sessionstore.ContextRecord
					if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), false); err != nil {
						t.Fatal(err)
					}
					if len(records) != 1 || records[0].Kind != sessionstore.ContextWindowBoundary || !slices.Contains(records[0].Window.Causes, "threshold") {
						t.Fatalf("expected a threshold-triggered window rebuild, got %+v", records)
					}
					built, err := f.b.Build()
					if err != nil {
						t.Fatal(err)
					}
					items = built.Request.Input
				}
				got := map[string][]string{}
				for _, item := range items {
					if result, ok := item.Data.(llm.ToolResult); ok {
						for _, output := range result.Output {
							got[result.CallID] = append(got[result.CallID], output.Value)
						}
					}
				}
				for _, id := range []string{"first", "second"} {
					if len(got[id]) != 1 || got[id][0] != page || strings.Contains(strings.Join(got[id], ""), "Identical page already") {
						t.Errorf("%s %s: receipt %s does not retain its full page: %q", tc.name, mode, id, got[id])
					}
				}
			})
		}
	}
}

func TestCompactWindowRetainsUnreadAndIndexedSettledChildren(t *testing.T) {
	f := newContextFixture(t, "openai-codex", contextengine.Config{})
	var s contextstate.State
	s.Children.Settled = map[string]contextstate.ChildSummary{"old": {State: contextstate.ChildFinished}, "pending": {State: contextstate.ChildFinished, ReviewedBy: "harness"}}
	for i := range 160 {
		s.Children.Settled[fmt.Sprint("old-", i)] = contextstate.ChildSummary{Title: strings.Repeat("old report", 10), State: contextstate.ChildFinished, LastEvent: record.Item("fixture", uint64(i+2))}
	}
	s.Children.Processed.Count = 162
	s.DoneWhileIdle.Current = map[string]contextstate.IdleDone{"pending": {Handle: "pending"}}
	s.Children.Current = map[string]contextstate.Child{"active": {State: contextstate.ChildRunning}}
	s.Decisions = map[string]contextstate.Decision{"latest": {Decision: "keep source", Locator: record.Item("fixture", 1)}}
	f.b.SetWindowSource("fixture", func(context.Context) (contextstate.State, sessionstore.Sequence, error) { return s, 1, nil })
	w, _, err := f.b.windowState(t.Context(), f.b.contextConfig.ForRole(f.b.provider, f.b.contextRole))
	if err != nil {
		t.Fatal(err)
	}
	item, _, err := f.b.fitWindowState(w, "session", 2000)
	if err != nil {
		t.Fatal(err)
	}
	_, data, _ := strings.Cut(contextengine.Text(item), "\n")
	w = contextstate.State{}
	if err = json.Unmarshal([]byte(data), &w); err != nil {
		t.Fatal(err)
	}
	if len(w.Children.Current) < 3 || len(w.Children.Current) >= 163 || w.Children.Current["pending"].ReviewedBy != "harness" || w.Children.Current["active"].State != contextstate.ChildRunning || w.Children.Processed.Locator != "rec:fixture/context/children" || w.Decisions["latest"].Decision != "keep source" || len(s.Children.Settled) != 162 {
		t.Fatal(err, w.Children)
	}
}

func TestIdleRebuildOnNextRequestOnly(t *testing.T) {
	for _, minutes := range []int{0, 30, 90} {
		f := newContextFixture(t, "openai-codex", contextengine.Config{WindowThresholdTokens: 10000, L2TargetTokens: 1000, CacheRewarmMinutes: minutes})
		f.b.SetWindowSource("fixture", nil)
		var records []sessionstore.ContextRecord
		persist := windowRecorder(t, f, &records)
		f.user(t, "start", "First")
		if err := f.b.PrepareContext(t.Context(), persist, false); err != nil {
			t.Fatal(err)
		}
		f.turn(t, "work", "work", strings.Repeat("x", 27000))
		f.user(t, "next", "Next request")
		f.b.source.RecordedAt = f.b.lastResponseAt.Add(44 * time.Minute)
		for range 2 {
			if err := f.b.PrepareContext(t.Context(), persist, false); err != nil {
				t.Fatal(err)
			}
		}
		n := 1
		if minutes == 30 {
			n++
		}
		if len(records) != n || n == 2 && (!slices.Contains(records[1].Window.Causes, "after_idle") || records[1].Window.AfterTokens >= records[1].Window.BeforeTokens) {
			t.Fatalf("interval %d: %d windows", minutes, len(records))
		}
	}
}
