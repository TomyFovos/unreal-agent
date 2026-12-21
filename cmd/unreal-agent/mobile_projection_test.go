//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// Driven synchronously between synctest.Wait calls. There is no real Host.
type mobileProjectionReader struct {
	items  []host.HistoryItem
	events chan host.Event
	subs   []sessionstore.Sequence
	closed int
}

func (r *mobileProjectionReader) page(start, end int) host.View {
	return host.View{Running: true, Generation: "g", Revision: uint64(len(r.items)), History: host.HistoryPage{Items: r.items[start:end], NextAfter: sessionstore.Sequence(end)}}
}
func (r *mobileProjectionReader) InspectBefore(_ context.Context, _ session.ID, before sessionstore.Sequence, limit int) (host.View, error) {
	end := len(r.items)
	if before != 0 {
		end = min(end, int(before)-1)
	}
	return r.page(max(0, end-limit), end), nil
}
func (r *mobileProjectionReader) Inspect(_ context.Context, _ session.ID, after sessionstore.Sequence, _ int) (host.View, error) {
	return r.page(int(after), len(r.items)), nil
}
func (r *mobileProjectionReader) Subscribe(_ context.Context, _ session.ID, after sessionstore.Sequence, _, _ int) (host.Subscription, error) {
	r.subs = append(r.subs, after)
	r.events = make(chan host.Event, 1)
	return host.Subscription{Initial: r.page(int(after), len(r.items)), Events: r.events, Cancel: func() { r.closed++ }}, nil
}

func TestMobileGroupedToolDetailAndStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		response := func(n sessionstore.Sequence, items ...llm.Item) host.HistoryItem {
			return host.HistoryItem{Sequence: n, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{Output: items}}}
		}
		r := &mobileProjectionReader{items: []host.HistoryItem{response(1,
			llm.Item{Type: llm.ItemMessage, Data: llm.Message{Text: "working"}},
			llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "a", Name: "Read"}},
		)}}
		v := mobileNewView(t.Context(), "state.chat", "chat", r, time.Hour)
		defer v.stop()
		synctest.Wait()
		parts, serial, _ := v.state()
		mobileTestViewCheckIDs(t, parts, []string{"m1.0", "t1.0", "status"})
		stream := mobileStream{view: v, last: serial, live: []string{mobileStatusID}}
		r.items = append(r.items, response(2,
			llm.Item{Type: llm.ItemToolCall, ParentCallID: "a", Data: llm.ToolCall{CallID: "nested", Name: "Hidden"}},
			llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "b", Name: "antigravity_cli", Arguments: `{"tool":"Edit","input":{"Path":"file.go"}}`}},
		))
		r.events <- host.Event{Kind: "item", Generation: "g", Revision: 2}
		synctest.Wait()
		parts, _, _ = v.state()
		mobileTestViewCheckIDs(t, parts, []string{"m1.0", "t1.0", "status"})
		var tools mobileToolsData
		if err := json.Unmarshal(parts[1].Data, &tools); err != nil || len(tools.Calls) != 2 {
			t.Fatalf("projection %s %v", parts[1].Data, err)
		}
		for i, want := range []string{"Read", "Edit"} {
			detail, err := mobileToolDetail(t.Context(), v, fmt.Sprintf("t1.0/%d", i))
			if err != nil || tools.Calls[i].Name != want || detail.Name != want || detail.Target != tools.Calls[i].Target {
				t.Fatalf("call %d: display %+v detail %+v err %v", i, tools.Calls[i], detail, err)
			}
		}
		if _, err := mobileToolDetail(t.Context(), v, "t1.0/2"); err == nil {
			t.Fatal("nested call appeared in visible group")
		}
		events, _ := stream.batch()
		if len(events) != 1 || events[0].Event != "replace" || !slices.Equal(events[0].Data, parts[1].Data) {
			t.Fatalf("expected one group replacement, got %+v", events)
		}
	})
}

func TestMobileObservationIdleAndResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &mobileProjectionReader{items: []host.HistoryItem{mobileNotifyMessage(1, "first")}}
		v := mobileNewView(t.Context(), "state.chat", "chat", r, time.Hour)
		defer v.stop()
		epoch := v.epoch
		chat, chat2, panel := v.subscribe(), v.subscribe(), v.subscribePanel()
		synctest.Wait()
		chat()
		chat()
		chat2()
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if r.closed != 0 || len(r.subs) != 1 {
			t.Fatal("chat disconnect stopped the panel")
		}
		panel()
		panel()
		time.Sleep(time.Minute)
		release := v.subscribe()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if r.closed != 0 || len(r.subs) != 1 {
			t.Fatal("short reconnect restarted the watch")
		}
		release()
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if r.closed != 1 {
			t.Fatalf("idle closed %d subscriptions", r.closed)
		}
		r.items = append(r.items, mobileNotifyMessage(2, "while idle"))
		v.touch()
		synctest.Wait()
		if !slices.Equal(r.subs, []sessionstore.Sequence{1, 1}) || v.epoch != epoch || v.take().After != 2 {
			t.Fatalf("cursor after resume %+v, snapshot %+v", r.subs, v.take())
		}
		v.stop()
		synctest.Wait()
		if r.closed != 2 {
			t.Fatalf("shutdown closed %d subscriptions", r.closed)
		}
	})
}

func TestMobileDraftAndStatsHoldThroughTool(t *testing.T) {
	current := &llm.GenerationStatistics{Model: "m", Source: "provider_api", DurationMicros: 1_000_000, Tokens: llm.TokenCounts{Input: 1000, InputKnown: true, Output: 35, OutputKnown: true}}
	s := tui.Snapshot{Running: true, Connected: true, Selection: &sessionstore.RuntimeSelection{Model: "m", ContextWindow: 10000}, Progress: &host.Progress{Mode: "streaming", Text: "typing"}, LastGeneration: current, Replies: host.ReplyMeter{Input: 100, Read: 80}}
	v := mobileNewView(t.Context(), "state.chat", "chat", nil, 0)
	defer v.stop()
	v.take = func() tui.Snapshot { return s }
	v.refresh()
	parts, serial, _ := v.state()
	mobileTestViewCheckIDs(t, parts, []string{"status", "draft"})
	status, _ := mobileContractStatus(t, parts)
	if status.Stats == nil || status.Stats.OutputTPS == nil || *status.Stats.OutputTPS != 35 || status.Stats.CacheRatio == nil || *status.Stats.CacheRatio != .8 {
		t.Fatalf("wrong completed sample %+v", status.Stats)
	}
	s.Progress.Mode = llm.PhaseRunningTools
	s.Progress.Statistics = &llm.GenerationStatistics{Model: "m"}
	v.refresh()
	parts, next, _ := v.state()
	mobileTestViewCheckIDs(t, parts, []string{"status", "draft"})
	if serial != next {
		t.Fatal("tool transition changed the draft or displayed statistics")
	}
	s.Progress = nil
	s.Replies = host.ReplyMeter{Pending: host.ReplySample{Input: 100}}
	s.CacheTotal = viewer.Usage{Known: true, Input: 100, CachedInput: 50}
	if pending := mobileStatusStatsData(s, mobileLiveState{}, time.Now()); pending == nil || pending.CacheRatio != nil {
		t.Fatalf("published tentative cache statistics: %+v", pending)
	}
	v.refresh()
	parts, _, _ = v.state()
	mobileTestViewCheckIDs(t, parts, []string{"status"})
	if mobileStatsDisplayKey(&mobileStatusStats{ContextWindow: 100}) == mobileStatsDisplayKey(&mobileStatusStats{ContextWindow: 200}) {
		t.Fatal("model window change hidden when input unknown")
	}
}

func TestMobileNestedOrderAndMainDisplay(t *testing.T) {
	rows := []viewer.Row{{ID: "b", ParentID: "main"}, {ID: "a1", ParentID: "a"}, {ID: "a", ParentID: "main"}, {ID: "b1", ParentID: "b"}, {ID: "a2", ParentID: "a"}}
	agents := map[session.ID]mobileOrchestrationAgent{}
	for _, row := range rows {
		agents[row.ID] = mobileOrchestrationAgent{ID: string(row.ID), Status: "running"}
	}
	if order := mobileOrchestrationOrder(rows, agents); !slices.Equal(order, []string{"main", "b", "b1", "a", "a1", "a2"}) {
		t.Fatalf("split nested agents %v", order)
	}
	model := mobileOrchestrationModelFor(tui.OrchestrationNode{Model: "model", Provider: "provider"}, viewer.Row{}, mobileDisplay{ModelNames: map[string]string{"model": "local name"}, RouteMarks: map[string]string{"provider": "AG"}})
	if model == nil || model.DisplayName != "local name" || model.RouteMark != "AG" {
		t.Fatalf("display before panel loaded: %+v", model)
	}
	if name, target := mobileOrchestrationOperationName("antigravity_cli", "", "Read file.go"); name != "Read" || target != "file.go" {
		t.Fatalf("wrapped operation %q %q", name, target)
	}
	parts := mobileParts(tui.Snapshot{Generation: "current"}, permission.ModeSnapshot{Revision: 6, Pending: []permission.Pending{{ID: "operation"}}})
	var approval mobileApprovalData
	if err := json.Unmarshal(parts[1].Data, &approval); err != nil || approval.Generation != "current" || approval.Revision != 6 {
		t.Fatalf("approval version %+v, %v", approval, err)
	}
}
