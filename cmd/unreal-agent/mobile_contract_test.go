package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	hostpkg "github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/usage"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func mobileContractFloat(v float64) *float64 { return &v }

func mobileContractWait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func mobileContractStatus(t *testing.T, parts []mobilePart) (mobileStatusData, map[string]any) {
	t.Helper()
	for _, part := range parts {
		if part.Kind != mobileKindStatus {
			continue
		}
		var status mobileStatusData
		if err := json.Unmarshal(part.Data, &status); err != nil {
			t.Fatalf("decode status %s: %v", part.Data, err)
		}
		var object map[string]any
		if err := json.Unmarshal(part.Data, &object); err != nil {
			t.Fatalf("decode status object %s: %v", part.Data, err)
		}
		return status, object
	}
	t.Fatalf("no status part in %#v", parts)
	return mobileStatusData{}, nil
}

func mobileContractStatsObject(t *testing.T, status map[string]any) map[string]any {
	t.Helper()
	stats, ok := status["stats"].(map[string]any)
	if !ok {
		t.Fatalf("status has no stats object: %#v", status)
	}
	return stats
}

func TestMobileStatusStatisticsAndSubscriptions(t *testing.T) {
	now := time.Date(2026, 12, 17, 3, 4, 5, 0, time.UTC)
	snapshot := tui.Snapshot{
		ID: "main", Connected: true, Running: true,
		Selection: &sessionstore.RuntimeSelection{Provider: "claude-code", Model: "m", Effort: "high", ContextWindow: 2000, Fast: true},
		LastGeneration: &llm.GenerationStatistics{
			Model: "m", Source: "provider_api", DurationMicros: 2_000_000,
			Tokens: llm.TokenCounts{Input: 1234, InputKnown: true, Output: 1000, OutputKnown: true},
		},
		CacheTotal: viewer.Usage{Known: true, Input: 1000, CachedInput: 250},
		SubscriptionUsage: llm.SubscriptionObservations{
			{Provider: "claude", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "five_hour", UsedPercent: mobileContractFloat(58)}},
			{Provider: "claude", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day_opus", UsedPercent: mobileContractFloat(100), Status: llm.SubscriptionOverageAllowed}},
			{Provider: "claude", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day_haiku", UsedPercent: mobileContractFloat(20)}},
		},
		PendingSelection: &sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "gpt-5", Effort: "high", Fast: true},
	}
	live := mobileLiveState{spend: []usage.Spend{{
		Provider: "claude", Currency: "USD",
		Today: mobileContractFloat(1.5), Hourly: mobileContractFloat(0.5),
		TodayPartial: true, RatePartial: true,
	}}}
	parts := mobilePartsAt(snapshot, permission.ModeSnapshot{}, live, now)
	status, statusObject := mobileContractStatus(t, parts)
	if status.Model == nil || !status.Model.Fast {
		t.Errorf("status.model = %#v, want fast true", status.Model)
	}
	if status.PendingModel == nil || !status.PendingModel.Fast {
		t.Errorf("status.pendingModel = %#v, want fast true", status.PendingModel)
	}
	stats := mobileContractStatsObject(t, statusObject)
	if got := stats["contextInput"]; got != float64(1234) {
		t.Errorf("stats.contextInput = %#v, want 1234", got)
	}
	if got := stats["contextWindow"]; got != float64(2000) {
		t.Errorf("stats.contextWindow = %#v, want 2000", got)
	}
	if got := stats["outputTPS"]; got != float64(500) {
		t.Errorf("stats.outputTPS = %#v, want 500", got)
	}
	if _, ok := stats["outputTPSApprox"]; ok {
		t.Errorf("stats.outputTPSApprox should be omitted for provider API: %#v", stats)
	}
	if got := stats["cacheRatio"]; got != float64(0.25) {
		t.Errorf("stats.cacheRatio = %#v, want 0.25", got)
	}
	var subscriptions []mobileSubscriptionData
	data, _ := json.Marshal(stats["subscriptions"])
	if err := json.Unmarshal(data, &subscriptions); err != nil {
		t.Fatalf("decode subscriptions %s: %v", data, err)
	}
	wantSubscriptions := []mobileSubscriptionData{
		{Provider: "Claude", Window: "5h", Text: "5h 残り42%", RemainingPercent: mobilePercentValue{Value: 42, Set: true}},
		{Provider: "Claude", Window: "Haiku週", Text: "Haiku週 残り80%", RemainingPercent: mobilePercentValue{Value: 80, Set: true}},
		{Provider: "Claude", Window: "Opus週", Text: "Opus週 残り0% 超過可", RemainingPercent: mobilePercentValue{Value: 0, Set: true}},
	}
	if !reflect.DeepEqual(subscriptions, wantSubscriptions) {
		t.Errorf("subscriptions = %#v, want %#v", subscriptions, wantSubscriptions)
	}
	var spend []mobileSpendData
	data, _ = json.Marshal(stats["spend"])
	if err := json.Unmarshal(data, &spend); err != nil {
		t.Fatalf("decode spend %s: %v", data, err)
	}
	wantSpend := []mobileSpendData{{Provider: "Claude", Text: "今日 $1.5+ · ~$0.5/h"}}
	if !reflect.DeepEqual(spend, wantSpend) {
		t.Errorf("spend = %#v, want %#v", spend, wantSpend)
	}

	// Unknown source makes the speed approximate, and unknown subscription
	// fields are omitted rather than guessed.
	approx := snapshot
	approx.SubscriptionUsage = nil
	approx.LastGeneration = &llm.GenerationStatistics{
		Model: "m", Source: "client_clock", DurationMicros: 2_000_000,
		Tokens: llm.TokenCounts{Output: 1000, OutputKnown: true},
	}
	status, statusObject = mobileContractStatus(t, mobilePartsAt(approx, permission.ModeSnapshot{}, mobileLiveState{}, now))
	stats = mobileContractStatsObject(t, statusObject)
	if stats["outputTPSApprox"] != true {
		t.Errorf("stats.outputTPSApprox = %#v, want true", stats["outputTPSApprox"])
	}
	if _, ok := stats["contextInput"]; ok {
		t.Errorf("unknown context input should be omitted: %#v", stats)
	}

	// Nothing known and no window means no stats object at all.
	empty := tui.Snapshot{ID: "main", Connected: true, Running: true}
	_, emptyObject := mobileContractStatus(t, mobilePartsAt(empty, permission.ModeSnapshot{}, mobileLiveState{}, now))
	if _, ok := emptyObject["stats"]; ok {
		t.Errorf("empty snapshot should have no stats: %#v", emptyObject)
	}

	// A context window alone is a known configured window and is kept.
	windowOnly := tui.Snapshot{ID: "main", Connected: true, Running: true, Selection: &sessionstore.RuntimeSelection{Provider: "claude-code", Model: "m", ContextWindow: 200000}}
	_, windowObject := mobileContractStatus(t, mobilePartsAt(windowOnly, permission.ModeSnapshot{}, mobileLiveState{}, now))
	if got := mobileContractStatsObject(t, windowObject)["contextWindow"]; got != float64(200000) {
		t.Errorf("contextWindow = %#v, want 200000", got)
	}
}

func TestMobileStatusWaits(t *testing.T) {
	retry := time.Date(2026, 12, 17, 5, 6, 7, 0, time.FixedZone("JST", 9*3600))
	snapshot := tui.Snapshot{ID: "main", Connected: true, Running: true, Progress: &hostpkg.Progress{Mode: "usage_limit_wait", RetryAt: retry}}
	status, _ := mobileContractStatus(t, mobilePartsAt(snapshot, permission.ModeSnapshot{}, mobileLiveState{}, retry))
	if status.Wait == nil || status.Wait.Kind != "usage_limit" || status.Wait.Until != "2026-12-16T20:06:07Z" {
		t.Errorf("wait = %#v, want usage_limit at UTC", status.Wait)
	}
	snapshot.Progress = &hostpkg.Progress{Mode: "claude_code_update_wait"}
	status, _ = mobileContractStatus(t, mobilePartsAt(snapshot, permission.ModeSnapshot{}, mobileLiveState{}, retry))
	if status.Wait == nil || status.Wait.Kind != "claude_code_update" || status.Wait.Until != "" {
		t.Errorf("wait = %#v, want claude_code_update", status.Wait)
	}
	snapshot.Progress.Done = true
	status, _ = mobileContractStatus(t, mobilePartsAt(snapshot, permission.ModeSnapshot{}, mobileLiveState{}, retry))
	if status.Wait != nil {
		t.Errorf("done progress wait = %#v, want omitted", status.Wait)
	}
	snapshot.Progress = &hostpkg.Progress{Mode: "something_else"}
	status, _ = mobileContractStatus(t, mobilePartsAt(snapshot, permission.ModeSnapshot{}, mobileLiveState{}, retry))
	if status.Wait != nil {
		t.Errorf("other progress wait = %#v, want omitted", status.Wait)
	}
}

func TestMobileStatusRebuildSuppressesDisplayPrecisionChanges(t *testing.T) {
	snapshot := tui.Snapshot{
		ID: "main", Connected: true, Running: true,
		Selection: &sessionstore.RuntimeSelection{Provider: "claude-code", Model: "m", ContextWindow: 10000},
		LastGeneration: &llm.GenerationStatistics{
			Model: "m", Source: "provider_api", DurationMicros: 2_000_000,
			Tokens: llm.TokenCounts{Input: 1000, InputKnown: true, Output: 1000, OutputKnown: true},
		},
		CacheTotal: viewer.Usage{Known: true, Input: 1000, CachedInput: 250},
	}
	snapshots := &mobileTestSnapshots{snapshot: snapshot}
	view := &mobileView{
		id: "r-0123456789abcdef.main", epoch: "epoch", ctx: t.Context(), stopFunc: func() {},
		wake: make(chan struct{}), mark: make(chan struct{}, 8), take: snapshots.take,
	}
	view.refresh()
	parts := func() []mobilePart {
		view.mu.Lock()
		defer view.mu.Unlock()
		return slices.Clone(view.parts)
	}
	before := parts()
	oldStatus, _ := mobileContractStatus(t, before)

	// 1000 -> 1001 input changes only below the displayed precision
	// (1k, 10%, gauge 1.2). The status part keeps its old data and version.
	next := snapshot
	next.LastGeneration = &llm.GenerationStatistics{
		Model: "m", Source: "provider_api", DurationMicros: 2_000_000,
		Tokens: llm.TokenCounts{Input: 1001, InputKnown: true, Output: 1000, OutputKnown: true},
	}
	snapshots.set(next)
	view.rebuildParts(false)
	unchanged := parts()
	newStatus, _ := mobileContractStatus(t, unchanged)
	for i := range before {
		if before[i].Kind == mobileKindStatus {
			if !reflect.DeepEqual(before[i], unchanged[i]) {
				t.Errorf("status part changed for sub-display change: before %#v after %#v", before[i], unchanged[i])
			}
		}
	}
	if newStatus.Stats == nil || newStatus.Stats.ContextInput == nil || *newStatus.Stats.ContextInput != 1000 {
		t.Errorf("preserved status input = %#v, want old 1000", newStatus.Stats)
	}

	// A displayed change (1000 -> 9000 input: 9k, 90%) updates the part.
	changed := snapshot
	changed.LastGeneration = &llm.GenerationStatistics{
		Model: "m", Source: "provider_api", DurationMicros: 2_000_000,
		Tokens: llm.TokenCounts{Input: 9000, InputKnown: true, Output: 1000, OutputKnown: true},
	}
	snapshots.set(changed)
	view.rebuildParts(false)
	updated := parts()
	updatedStatus, _ := mobileContractStatus(t, updated)
	if updatedStatus.Stats == nil || updatedStatus.Stats.ContextInput == nil || *updatedStatus.Stats.ContextInput != 9000 {
		t.Errorf("updated status input = %#v, want 9000", updatedStatus.Stats)
	}
	if oldStatus.Stats == nil {
		t.Fatal("initial status has no stats")
	}
}

type mobileContractHost struct {
	mu        sync.Mutex
	extension func(context.Context, jsontext.Value) (jsontext.Value, error)
	calls     []string
}

func (h *mobileContractHost) Submit(context.Context, session.ID, string, inbox.Input) (hostpkg.Receipt, error) {
	return hostpkg.Receipt{}, nil
}
func (h *mobileContractHost) Open(context.Context, hostpkg.Mode, session.ID) (hostpkg.View, error) {
	return hostpkg.View{}, nil
}
func (h *mobileContractHost) Extension(ctx context.Context, value jsontext.Value) (jsontext.Value, error) {
	var request struct {
		Action   string
		ParentID session.ID
	}
	if err := json.Unmarshal(value, &request); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.calls = append(h.calls, request.Action)
	fn := h.extension
	h.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("unexpected extension %q", request.Action)
	}
	return fn(ctx, value)
}

type mobileContractPagesHost struct {
	mobileContractHost
	pages func(context.Context, jsontext.Value, func(jsontext.Value) error) error
}

func (h *mobileContractPagesHost) ExtensionPages(ctx context.Context, value jsontext.Value, emit func(jsontext.Value) error) error {
	if h.pages != nil {
		return h.pages(ctx, value, emit)
	}
	return nil
}

func (h *mobileContractHost) count(action string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, got := range h.calls {
		if got == action {
			n++
		}
	}
	return n
}

func TestMobileLiveSpendWatch(t *testing.T) {
	var mu sync.Mutex
	spends := 0
	value := 1.0
	fail := false
	host := &mobileContractHost{}
	host.extension = func(_ context.Context, raw jsontext.Value) (jsontext.Value, error) {
		var request struct{ Action string }
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		if request.Action != "spend" {
			return json.Marshal(map[string]string{"Error": "not_used"})
		}
		mu.Lock()
		defer mu.Unlock()
		spends++
		if fail {
			return nil, fmt.Errorf("spend failed")
		}
		rows := []usage.Spend{{Provider: "claude", Currency: "USD", Today: &value, Hourly: mobileContractFloat(0.5)}}
		return json.Marshal(struct{ Spend *[]usage.Spend }{&rows})
	}
	snapshots := &mobileTestSnapshots{snapshot: tui.Snapshot{ID: "main", Connected: true, Running: true}}
	view := &mobileView{
		id: "r-0123456789abcdef.main", name: "main", epoch: "epoch", ctx: t.Context(), stopFunc: func() {},
		wake: make(chan struct{}), mark: make(chan struct{}, 8), take: snapshots.take,
		spendInterval: 15 * time.Millisecond,
	}
	view.host = host
	release := view.subscribe()
	defer release()
	mobileContractWait(t, "first spend", func() bool { return len(view.liveState().spend) == 1 })
	select {
	case <-view.mark:
	case <-time.After(time.Second):
		t.Fatal("first spend did not wake the view")
	}
	mu.Lock()
	value = 2.0
	mu.Unlock()
	mobileContractWait(t, "polled spend", func() bool {
		state := view.liveState()
		return len(state.spend) == 1 && state.spend[0].Today != nil && *state.spend[0].Today == 2.0
	})
	select {
	case <-view.mark:
	case <-time.After(time.Second):
		t.Fatal("polled spend did not wake the view")
	}
	mu.Lock()
	fail = true
	beforeFailure := spends
	mu.Unlock()
	mobileContractWait(t, "failed poll", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return spends >= beforeFailure+2
	})
	if got := view.liveState().spend; len(got) != 1 || got[0].Today == nil || *got[0].Today != 2.0 {
		t.Errorf("spend after failure = %#v, want last value 2.0", got)
	}
	release()
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	settled := spends
	mu.Unlock()
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	after := spends
	mu.Unlock()
	if after != settled {
		t.Errorf("spend requests continued after release: %d -> %d", settled, after)
	}
}

func TestMobileLiveChildSubscriptionWatch(t *testing.T) {
	version := hostpkg.ObservationVersion{Generation: "g1", Revision: 4}
	afterSecond := make(chan hostpkg.ObservationVersion, 1)
	canceled := make(chan struct{})
	var calls int
	var watchMu sync.Mutex
	var actions []string
	host := &mobileContractHost{}
	host.extension = func(ctx context.Context, value jsontext.Value) (jsontext.Value, error) {
		var request struct {
			Action            string
			ParentID          session.ID
			SubscriptionAfter *hostpkg.ObservationVersion
		}
		if err := json.Unmarshal(value, &request); err != nil {
			return nil, err
		}
		watchMu.Lock()
		actions = append(actions, request.Action)
		watchMu.Unlock()
		switch request.Action {
		case "spend":
			rows := []usage.Spend{}
			return json.Marshal(struct{ Spend *[]usage.Spend }{&rows})
		case "watch_subscription":
			watchMu.Lock()
			calls++
			call := calls
			watchMu.Unlock()
			if request.ParentID != "child" {
				return nil, fmt.Errorf("ParentID = %q, want child", request.ParentID)
			}
			if call == 1 {
				if request.SubscriptionAfter == nil || request.SubscriptionAfter.Generation != "" || request.SubscriptionAfter.Revision != 0 {
					return nil, fmt.Errorf("first after = %#v, want zero version", request.SubscriptionAfter)
				}
				now := time.Now().UTC()
				usageObs := llm.SubscriptionObservations{
					{Provider: "claude", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "five_hour", UsedPercent: mobileContractFloat(40)}},
				}
				return json.Marshal(struct {
					SubscriptionVersion *hostpkg.ObservationVersion
					SubscriptionUsage   llm.SubscriptionObservations
				}{&version, usageObs})
			}
			afterSecond <- *request.SubscriptionAfter
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("unexpected action %q", request.Action)
	}
	snapshots := &mobileTestSnapshots{snapshot: tui.Snapshot{ID: "child", Connected: true, Running: true,
		Selection: &sessionstore.RuntimeSelection{Provider: "claude-code", Model: "m"},
		SubscriptionUsage: llm.SubscriptionObservations{
			{Provider: "claude", ObservedAt: time.Now().UTC(), SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day", UsedPercent: mobileContractFloat(80)}},
		},
	}}
	view := &mobileView{
		id: "r-0123456789abcdef.child", name: "child", epoch: "epoch", ctx: t.Context(), stopFunc: func() {},
		wake: make(chan struct{}), mark: make(chan struct{}, 8), take: snapshots.take,
		spendInterval: time.Hour,
	}
	view.host = host
	release := view.subscribe()
	defer release()
	mobileContractWait(t, "subscription observation", func() bool {
		return len(view.liveState().childUsage) > 0
	})
	select {
	case got := <-afterSecond:
		if got.Generation != version.Generation || got.Revision != version.Revision {
			t.Errorf("second after = %#v, want %#v", got, version)
		}
	case <-time.After(time.Second):
		t.Fatal("second watch_subscription was not sent")
	}
	now := time.Now().UTC()
	parts := mobilePartsAt(view.take(), permission.ModeSnapshot{}, view.liveState(), now)
	_, statusObject := mobileContractStatus(t, parts)
	stats := mobileContractStatsObject(t, statusObject)
	var subscriptions []mobileSubscriptionData
	data, _ := json.Marshal(stats["subscriptions"])
	if err := json.Unmarshal(data, &subscriptions); err != nil {
		t.Fatalf("decode subscriptions: %v", err)
	}
	if !slices.Contains(subscriptions, mobileSubscriptionData{Provider: "Claude", Window: "5h", Text: "5h 残り60%", RemainingPercent: mobilePercentValue{Value: 60, Set: true}}) {
		t.Errorf("live child subscription missing from %#v", subscriptions)
	}
	if !slices.Contains(subscriptions, mobileSubscriptionData{Provider: "Claude", Window: "週", Text: "週 残り20%", RemainingPercent: mobilePercentValue{Value: 20, Set: true}}) {
		t.Errorf("own snapshot subscription missing from %#v", subscriptions)
	}
	watchMu.Lock()
	requests := append([]string(nil), actions...)
	watchMu.Unlock()
	if slices.Index(requests, "watch_subscription") < 0 {
		t.Errorf("actions = %#v, want watch_subscription", requests)
	}
	release()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("watch_subscription context was not canceled on release")
	}
}

// TestMobilePanelGrandchildPagesAndActivity drives the panel's actual page
// transport: Mobile's host gateway extension serves child_scope and
// child_view, a depth-2 row comes through the page projection, and a later
// activity change reaches both the panel snapshot and orchestration stream.
func TestMobilePanelGrandchildPagesAndActivity(t *testing.T) {
	now := time.Now().UTC()
	parentView := hostpkg.View{
		Session:    sessionstore.Snapshot{Session: session.Session{ID: "main", CreatedAt: now}},
		Generation: "parent-gen", Revision: 1, Running: true,
	}
	start := mobileOrchestrationTestStart(t, "main", t.TempDir(), "child-start")
	plan, err := subagent.DecodePlan(start)
	if err != nil {
		t.Fatalf("decode child start: %v", err)
	}
	childID := plan.ChildID
	parentView.Operations = []operation.Operation{start}

	type observedState struct {
		mu        sync.Mutex
		grandText string
		childView map[session.ID]int
		visible   [][]session.ID
		scopes    int
	}
	state := &observedState{grandText: "grand working", childView: map[session.ID]int{}}
	host := &mobileContractPagesHost{}
	host.extension = func(_ context.Context, raw jsontext.Value) (jsontext.Value, error) {
		var request struct {
			Action  string
			ID      session.ID
			Visible []session.ID
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		switch request.Action {
		case "observe":
			return json.Marshal(struct {
				View hostpkg.View `json:",omitzero"`
			}{View: parentView})
		case "child_scope.set":
			state.mu.Lock()
			state.visible = append(state.visible, append([]session.ID(nil), request.Visible...))
			state.mu.Unlock()
			return []byte(`{}`), nil
		case "child_view":
			state.mu.Lock()
			state.childView[request.ID]++
			activity := state.grandText
			state.mu.Unlock()
			selection := map[string]any{"Provider": "openai-codex", "Model": "gpt-5", "Effort": "high"}
			row := map[string]any{
				"ID": request.ID, "Depth": 2,
				"Generation": string(request.ID) + "-gen", "Runtime": viewer.RuntimeRunning,
				"ParentRuntime": viewer.RuntimeRunning, "ParentOperationStatus": operation.StatusAwaiting,
				"Selection": selection, "Activity": activity, "ActivityIsModel": true,
				"CreatedAt": now, "LastActivityAt": now, "RecentActivity": []time.Time{now}, "Cursor": 1,
			}
			if request.ID == childID {
				row["Depth"] = 1
				row["Selection"] = map[string]any{"Provider": "claude-code", "Model": "opus", "Effort": "high"}
				row["Activity"] = "child reading"
				child := map[string]any{
					"Row": row,
					"Edges": []map[string]any{{
						"Handle": operation.ID("grand-start"),
						"Status": operation.StatusAwaiting,
						"Child": map[string]any{
							"ID": "grand", "Label": "grand label", "Selection": selection,
						},
					}},
				}
				return json.Marshal(map[string]any{"Child": child})
			}
			if request.ID != "grand" {
				return json.Marshal(map[string]string{"Error": "not_found"})
			}
			return json.Marshal(map[string]any{"Child": map[string]any{"Row": row}})
		default:
			return nil, fmt.Errorf("unexpected extension action %q", request.Action)
		}
	}
	host.pages = func(ctx context.Context, raw jsontext.Value, emit func(jsontext.Value) error) error {
		var request struct {
			Action   string
			ParentID session.ID
			Scope    string
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			return err
		}
		if (request.Action != "child_scope.watch" && request.Action != "child_scope") || request.ParentID != "main" || request.Scope == "" {
			return fmt.Errorf("page request = %#v, want main child_scope", request)
		}
		state.mu.Lock()
		state.scopes++
		state.mu.Unlock()
		if err := emit([]byte(`{"ScopeReady":true}`)); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}

	reader := newMobileOrchestrationTestReader()
	reader.set(parentView)
	view := &mobileView{id: "test.main", name: "main", ctx: t.Context(), stopFunc: func() {}}
	view.reader = reader
	view.host = host
	view.mobileNewViewer()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	panel := viewer.NewPanel(ctx, "main", view.viewer)
	defer panel.Close()
	panel.SetTopologyVisible(true)

	findRow := func(id session.ID) (viewer.Row, bool) {
		for _, row := range panel.Snapshot(time.Now()).Rows {
			if row.ID == id {
				return row, true
			}
		}
		return viewer.Row{}, false
	}
	mobileContractWait(t, "grandchild page row", func() bool {
		grand, ok := findRow("grand")
		child, childOK := findRow(childID)
		return ok && childOK && grand.Depth == 2 && grand.Activity == "grand working" && grand.Generation != "" &&
			child.Depth == 1 && child.Activity == "child reading"
	})
	grand, _ := findRow("grand")
	if grand.ParentID != childID || grand.Runtime != viewer.RuntimeRunning || grand.Selection == nil || grand.Selection.Model != "gpt-5" {
		t.Fatalf("grand row after page = %#v", grand)
	}
	state.mu.Lock()
	if state.scopes != 1 || len(state.visible) == 0 || !slices.Contains(state.visible[len(state.visible)-1], "grand") || !slices.Contains(state.visible[len(state.visible)-1], childID) {
		t.Fatalf("page scopes=%d visible=%v, want child and grand in visible", state.scopes, state.visible)
	}
	firstGrandViews := state.childView["grand"]
	state.grandText = "grand updated"
	state.mu.Unlock()
	if firstGrandViews < 1 {
		t.Fatal("grand was not read through child_view pages")
	}
	mobileContractWait(t, "grandchild activity page refresh", func() bool {
		updated, ok := findRow("grand")
		return ok && updated.Activity == "grand updated"
	})
	state.mu.Lock()
	secondGrandViews := state.childView["grand"]
	state.mu.Unlock()
	if secondGrandViews <= firstGrandViews {
		t.Fatalf("child_view grand requests = %d -> %d, want a refreshed page", firstGrandViews, secondGrandViews)
	}

	snapshot := mobileTestOrchestrationSnapshot()
	display := mobileDisplay{
		ModelNames: map[string]string{"opus": "OpusShort", "gpt-5": "GPT5Short"},
		RouteMarks: map[string]string{"claude-code": "CC", "openai-codex": "OC"},
	}
	update := mobileBuildOrchestrationDisplaying(snapshot, panel.Snapshot(time.Now()), time.Now(), display)
	agents := mobileTestOrchestrationAgents(t, mobileTestOrchestrationJSON(t, update))
	var grandAgent map[string]any
	for _, agent := range agents {
		if agent["id"] == "grand" {
			grandAgent = agent
		}
	}
	if grandAgent == nil {
		t.Fatalf("agents = %#v, want depth-2 grand agent", agents)
	}
	if grandAgent["activity"] != "grand updated" || grandAgent["depth"] != float64(2) {
		t.Errorf("grand agent = %#v, want updated activity at depth 2", grandAgent)
	}
	grandModel := mobileTestOrchestrationObject(t, grandAgent["model"], "grand.model")
	if grandModel["displayName"] != "GPT5Short" || grandModel["routeMark"] != "OC" {
		t.Errorf("grand model display = %#v, want display.json fields", grandModel)
	}
}

func TestMobileOrchestrationDisplayAndStatistics(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "display.json")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"Version":2,"ModelNames":{"opus":"OpusShort","gpt-5":"GPT5Short"},"RouteMarks":{"claude-code":"CC","openai-codex":"OC"}}`)
	display := mobileLoadDisplay(path)
	if display.ModelNames["opus"] != "OpusShort" || display.RouteMarks["openai-codex"] != "OC" {
		t.Fatalf("display = %#v", display)
	}
	write(`{"Version":2,"ModelNames":{"opus":"Changed"}}`)
	if changed := mobileLoadDisplay(path); changed.ModelNames["opus"] != "Changed" || len(changed.ModelNames) != 1 {
		t.Errorf("fresh display = %#v, want changed file", changed)
	}
	for _, text := range []string{
		`not json`,
		`{"Version":1,"Unknown":true}`,
		`{"Version":1,"RouteMarks":{"claude-code":"CC"}}`,
		`{"Version":3,"ModelNames":{"opus":"X"}}`,
		`{"Version":2,"ModelNames":{"opus":"bad\nname"}}`,
		`{"Version":2,"WorkPaneColumns":1}`,
	} {
		write(text)
		if invalid := mobileLoadDisplay(path); len(invalid.ModelNames) != 0 || len(invalid.RouteMarks) != 0 {
			t.Errorf("invalid display %q loaded as %#v", text, invalid)
		}
	}
	if empty := mobileLoadDisplay(""); len(empty.ModelNames) != 0 || len(empty.RouteMarks) != 0 {
		t.Errorf("empty path display = %#v", empty)
	}

	write(`{"Version":2,"ModelNames":{"opus":"OpusShort","gpt-5":"GPT5Short"},"RouteMarks":{"claude-code":"CC","openai-codex":"OC"}}`)
	display = mobileLoadDisplay(path)
	snapshot := mobileTestOrchestrationSnapshot()
	snapshot.Selection.Fast = true
	waitAt := time.Date(2026, 12, 17, 6, 7, 8, 0, time.FixedZone("JST", 9*3600))
	parent := viewer.Row{
		ID: "main", Depth: 0, ParentRuntime: viewer.RuntimeRunning,
		Selection: &sessionstore.RuntimeSelection{Provider: "claude-code", Model: "opus", Effort: "high"},
		LastUsage: viewer.Usage{Known: true, Input: 120, Output: 30, CachedInput: 30},
		Usage:     viewer.Usage{Known: true, Input: 120, Output: 30, CachedInput: 30}, OutputTPS: 25, OutputTPSKnown: true,
		UsageWaitUntil: waitAt,
	}
	child := viewer.Row{
		ID: "child", ParentID: "main", Depth: 1, Generation: "child-generation", ParentRuntime: viewer.RuntimeRunning,
		Selection:      &sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "gpt-5", Effort: "high", Fast: true},
		LastUsage:      viewer.Usage{Known: true, Input: 80, Output: 20, CachedInput: 20},
		OutputTPSKnown: true, OldModel: true,
	}
	unknown := viewer.Row{
		ID: "unknown", ParentID: "main", Depth: 1, Generation: "unknown-generation", ParentRuntime: viewer.RuntimeRunning,
		LastUsage:      viewer.Usage{Known: true, Input: 90, Unknown: []llm.UsageField{llm.UsageInput}},
		OutputTPSKnown: true, OldModel: false,
	}
	panel := mobileTestOrchestrationPanel(parent, child, unknown)
	update := mobileBuildOrchestrationDisplaying(snapshot, panel, mobileTestOrchestrationNow(), display)
	decoded := mobileTestOrchestrationJSON(t, update)
	agents := mobileTestOrchestrationAgents(t, decoded)
	byID := map[string]map[string]any{}
	for _, agent := range agents {
		byID[agent["id"].(string)] = agent
	}
	mainAgent := byID["main"]
	childAgent := byID["child"]
	unknownAgent := byID["unknown"]
	if mainAgent == nil || childAgent == nil || unknownAgent == nil {
		t.Fatalf("agents = %#v", agents)
	}
	mainModel := mobileTestOrchestrationObject(t, mainAgent["model"], "main.model")
	if mainModel["displayName"] != "OpusShort" || mainModel["routeMark"] != "CC" {
		t.Errorf("main model display = %#v", mainModel)
	}
	if _, ok := mainModel["fast"]; ok {
		t.Errorf("main model should not carry fast: %#v", mainModel)
	}
	childModel := mobileTestOrchestrationObject(t, childAgent["model"], "child.model")
	if childModel["displayName"] != "GPT5Short" || childModel["routeMark"] != "OC" {
		t.Errorf("child model display = %#v", childModel)
	}
	if _, ok := childModel["fast"]; ok {
		t.Errorf("child model should not carry fast: %#v", childModel)
	}
	mainStats := mobileTestOrchestrationObject(t, mainAgent["stats"], "main.stats")
	if mainStats["input"] != float64(120) || mainStats["outputTPS"] != float64(25) || mainStats["outputTPSKnown"] != true || math.Abs(mainStats["cacheRatio"].(float64)-0.25) > 1e-9 {
		t.Errorf("main stats = %#v", mainStats)
	}
	if childAgent["usageWaitUntil"] != nil {
		t.Errorf("child usageWaitUntil = %#v, want omitted", childAgent["usageWaitUntil"])
	}
	if mainAgent["usageWaitUntil"] != "2026-12-16T21:07:08Z" {
		t.Errorf("main usageWaitUntil = %#v", mainAgent["usageWaitUntil"])
	}
	if childAgent["oldModel"] != true {
		t.Errorf("child oldModel = %#v, want true", childAgent["oldModel"])
	}
	childStats := mobileTestOrchestrationObject(t, childAgent["stats"], "child.stats")
	if childStats["input"] != float64(80) || childStats["outputTPSKnown"] != true {
		t.Errorf("child stats = %#v", childStats)
	}
	unknownStats := mobileTestOrchestrationObject(t, unknownAgent["stats"], "unknown.stats")
	if _, ok := unknownStats["input"]; ok {
		t.Errorf("unknown input should be omitted: %#v", unknownStats)
	}
	if unknownStats["outputTPSKnown"] != true {
		t.Errorf("unknown stats = %#v, want outputTPSKnown known flag", unknownStats)
	}
}

func TestMobileDisplayFileFromTargetDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "display.json")
	if err := os.WriteFile(path, []byte(`{"Version":1,"ModelNames":{"m":"Named"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	display := mobileLoadDisplay(path)
	if display.ModelNames["m"] != "Named" {
		t.Errorf("display = %#v", display)
	}
}

func TestMobileViewerCallPagesWiring(t *testing.T) {
	snapshot := tui.Snapshot{ID: "main", Connected: true, Running: true, Selection: &sessionstore.RuntimeSelection{Provider: "claude-code", Model: "m"}}
	view := mobileTestPickerView(t, &mobileContractPagesHost{}, func() tui.Snapshot { return snapshot })
	view.mobileNewViewer()
	remote, ok := view.viewer.Reader.(viewer.Remote)
	if !ok {
		t.Fatalf("viewer reader = %T, want viewer.Remote", view.viewer.Reader)
	}
	if remote.CallPages == nil {
		t.Fatal("Remote.CallPages is nil, want host ExtensionPages wired")
	}
	plain := mobileTestPickerView(t, &mobileContractHost{}, func() tui.Snapshot { return snapshot })
	plain.mobileNewViewer()
	plainRemote, ok := plain.viewer.Reader.(viewer.Remote)
	if !ok {
		t.Fatalf("plain viewer reader = %T, want viewer.Remote", plain.viewer.Reader)
	}
	if plainRemote.CallPages != nil {
		t.Fatal("Remote.CallPages should remain nil when host lacks ExtensionPages")
	}
}

func TestMobilePickerFastFlow(t *testing.T) {
	catalog := mobileTestPickerCodexCatalog()
	catalog.Models[0].FastMode = mobileTestPickerBool(true)
	host := &mobileTestPickerHost{
		catalogs:  map[string]modelcatalog.Catalog{"": catalog},
		providers: []modelcatalog.Provider{{ID: "openai-codex", Name: "OpenAI Codex", Availability: "available"}},
	}
	snapshot := mobileTestPickerSnapshot(mobileTestPickerSelection())
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return snapshot })
	_, modelState := mobileTestPickerTake(t, view, mobileStartModel(t.Context(), view, false))
	efforts, effortState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, modelState, 0, false))
	if efforts.Title != "gpt-5 · 推論の深さ" {
		t.Errorf("effort title = %q", efforts.Title)
	}
	fast, fastState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, effortState, 1, false))
	if fast.Title != "gpt-5 · Fast mode" || fast.Back != true || fast.Selection != 0 {
		t.Fatalf("fast picker = %#v", fast)
	}
	if want := []string{"Off (Standard)", "On (higher usage)"}; !slices.Equal(fast.Options, want) {
		t.Errorf("fast options = %#v, want %#v", fast.Options, want)
	}
	if fast.Hint != "" {
		t.Errorf("fast hint = %q, want empty", fast.Hint)
	}

	// Back from Fast returns to the effort picker with the chosen row kept.
	back, backState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, fastState, 0, true))
	if back.Title != "gpt-5 · 推論の深さ" || back.Selection != 1 {
		t.Errorf("fast back = %#v, want effort picker selection 1", back)
	}

	// Re-open Fast and commit On.
	_, fastState = mobileTestPickerTake(t, view, mobilePick(t.Context(), view, backState, 1, false))
	part := mobilePick(t.Context(), view, fastState, 1, false)
	notice, ok := part.(mobileNoticeReply)
	if !ok {
		t.Fatalf("fast commit part = %#v, want notice", part)
	}
	if notice.Level != mobileLevelInfo || notice.Text != "モデルを変更しました: gpt-5 · medium · fast on（次の区切りから）" {
		t.Errorf("notice = %#v, want fast on", notice)
	}
	requests := host.recorded()
	last := requests[len(requests)-1]
	if last.Action != "model.select" || !last.Selection.Fast {
		t.Errorf("last request = %#v, want model.select fast true", last)
	}

	// A model that does not allow Fast commits immediately with off.
	catalog.Models[0].FastMode = mobileTestPickerBool(false)
	host2 := &mobileTestPickerHost{
		catalogs:  map[string]modelcatalog.Catalog{"": catalog},
		providers: []modelcatalog.Provider{{ID: "openai-codex", Name: "OpenAI Codex", Availability: "available"}},
	}
	view2 := mobileTestPickerView(t, host2, func() tui.Snapshot { return snapshot })
	_, modelState = mobileTestPickerTake(t, view2, mobileStartModel(t.Context(), view2, false))
	_, effortState = mobileTestPickerTake(t, view2, mobilePick(t.Context(), view2, modelState, 0, false))
	part = mobilePick(t.Context(), view2, effortState, 0, false)
	notice, ok = part.(mobileNoticeReply)
	if !ok || notice.Text != "モデルを変更しました: gpt-5 · low（次の区切りから）" {
		t.Fatalf("no-fast part = %#v, want notice without fast on", part)
	}
	last = host2.recorded()[len(host2.recorded())-1]
	if last.Selection.Fast {
		t.Errorf("no-fast selection = %#v, want fast false", last.Selection)
	}

	// EffortUnknown skips the effort picker and opens Fast directly.
	unknownCatalog := mobileTestPickerCodexCatalog()
	unknownCatalog.Models[0].EffortUnknown = true
	unknownCatalog.Models[0].FastMode = mobileTestPickerBool(true)
	host3 := &mobileTestPickerHost{
		catalogs:  map[string]modelcatalog.Catalog{"": unknownCatalog},
		providers: []modelcatalog.Provider{{ID: "openai-codex", Name: "OpenAI Codex", Availability: "available"}},
	}
	snapshot3 := mobileTestPickerSnapshot(mobileTestPickerSelection())
	snapshot3.Selection.Fast = true
	view3 := mobileTestPickerView(t, host3, func() tui.Snapshot { return snapshot3 })
	_, modelState = mobileTestPickerTake(t, view3, mobileStartModel(t.Context(), view3, false))
	fast, fastState = mobileTestPickerTake(t, view3, mobilePick(t.Context(), view3, modelState, 0, false))
	if fast.Title != "gpt-5 · Fast mode" || fast.Selection != 1 {
		t.Fatalf("effort-unknown fast picker = %#v, want selection 1 from current Fast", fast)
	}
	back, _ = mobileTestPickerTake(t, view3, mobilePick(t.Context(), view3, fastState, 0, true))
	if back.Title != "OpenAI Codex · モデル" || back.Selection != 0 {
		t.Errorf("effort-unknown fast back = %#v, want model picker selection 0", back)
	}
}

func TestMobileModelVersionsCommand(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{"/model versions", ""},
		{"/model versions latest", "latest"},
		{"/model versions all", "all"},
	} {
		host := &mobileTestPickerHost{versionsReply: modelReply{ModelVersions: "latest"}}
		view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
		part := mobileRunCommand(t.Context(), view, "input-1", tc.line)
		notice, ok := part.(mobileNoticeReply)
		if !ok || notice.Level != mobileLevelInfo || notice.Text != "モデルの版: latest" {
			t.Errorf("%s notice = %#v, want info モデルの版: latest", tc.line, part)
		}
		requests := host.recorded()
		if len(requests) != 1 || requests[0].Action != "model.versions" || requests[0].ModelVersions != tc.want {
			t.Errorf("%s requests = %#v, want model.versions %q", tc.line, requests, tc.want)
		}
	}
	host := &mobileTestPickerHost{versionsReply: modelReply{ModelVersions: "latest", ModelVersionsProblem: "bad file"}}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
	notice, _ := mobileRunCommand(t.Context(), view, "input-2", "/model versions").(mobileNoticeReply)
	if want := "モデルの版: latest\nmodel-versions.json が読めません（latest として扱います）: bad file"; notice.Text != want {
		t.Errorf("problem text = %q, want %q", notice.Text, want)
	}

	failHost := &mobileTestPickerHost{versionsReply: modelReply{Error: "versions_failed"}}
	failView := mobileTestPickerView(t, failHost, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
	part := mobileRunCommand(t.Context(), failView, "input-3", "/model versions all")
	notice, ok := part.(mobileNoticeReply)
	want := mobileFailureText(fmt.Errorf("versions_failed"), "openai-codex")
	if !ok || notice.Level != mobileLevelWarning || notice.Text != want {
		t.Errorf("failure notice = %#v, want warning %q", part, want)
	}

	for _, tc := range []struct{ line, usageText string }{
		{"/model versions bogus", "使い方: /model [refresh] | /model versions [latest | all]"},
		{"/model versions all extra", "使い方: /model [refresh] | /model versions [latest | all]"},
		{"/model versions latest extra", "使い方: /model [refresh] | /model versions [latest | all]"},
		{"/model bar", "使い方: /model [refresh]"},
		{"/model refresh extra", "使い方: /model [refresh]"},
	} {
		invalidHost := &mobileTestPickerHost{}
		invalidView := mobileTestPickerView(t, invalidHost, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
		part := mobileRunCommand(t.Context(), invalidView, "input-4", tc.line)
		notice, ok := part.(mobileNoticeReply)
		if !ok || notice.Level != mobileLevelWarning || notice.Text != tc.usageText {
			t.Errorf("%s notice = %#v, want warning %q", tc.line, part, tc.usageText)
		}
		if requests := invalidHost.recorded(); len(requests) != 0 {
			t.Errorf("%s sent requests %#v", tc.line, requests)
		}
	}
}

func TestMobileSubscriptionUsageFields(t *testing.T) {
	now := time.Date(2026, 12, 17, 3, 4, 5, 0, time.UTC)
	subscriptions := func(t *testing.T, snapshot tui.Snapshot) []map[string]any {
		t.Helper()
		parts := mobilePartsAt(snapshot, permission.ModeSnapshot{}, mobileLiveState{}, now)
		_, statusObject := mobileContractStatus(t, parts)
		raw, err := json.Marshal(mobileContractStatsObject(t, statusObject)["subscriptions"])
		if err != nil {
			t.Fatalf("marshal subscriptions: %v", err)
		}
		var rows []map[string]any
		if err := json.Unmarshal(raw, &rows); err != nil {
			t.Fatalf("decode subscriptions %s: %v", raw, err)
		}
		return rows
	}
	find := func(t *testing.T, rows []map[string]any, window string) map[string]any {
		t.Helper()
		for _, row := range rows {
			if row["window"] == window {
				return row
			}
		}
		t.Fatalf("window %q missing from %#v", window, rows)
		return nil
	}

	t.Run("remaining and reset", func(t *testing.T) {
		jst := time.FixedZone("JST", 9*3600)
		reset := time.Date(2026, 12, 17, 21, 0, 0, 0, jst)
		rows := subscriptions(t, tui.Snapshot{
			ID: "main", Connected: true, Running: true,
			SubscriptionUsage: llm.SubscriptionObservations{
				{Provider: "claude", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "five_hour", UsedPercent: mobileContractFloat(42), ResetsAt: reset}},
				{Provider: "claude", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day_opus", UsedPercent: mobileContractFloat(120)}},
			},
		})
		if len(rows) != 2 {
			t.Fatalf("subscriptions = %#v, want 2 rows", rows)
		}
		row := find(t, rows, "5h")
		if row["provider"] != "Claude" || row["text"] != "5h 残り58%" {
			t.Errorf("5h row = %#v, want Claude / 5h 残り58%%", row)
		}
		if got, ok := row["remainingPercent"].(float64); !ok || got != 58 {
			t.Errorf("5h remainingPercent = %#v, want 58", row["remainingPercent"])
		}
		if got := row["resetsAt"]; got != "2026-12-17T12:00:00Z" {
			t.Errorf("5h resetsAt = %#v, want 2026-12-17T12:00:00Z", got)
		}
		if _, ok := row["stale"]; ok {
			t.Errorf("5h row has stale key: %#v", row)
		}
		clamped := find(t, rows, "Opus週")
		if clamped["text"] != "Opus週 残り0%" {
			t.Errorf("Opus週 text = %#v, want Opus週 残り0%%", clamped["text"])
		}
		if got, ok := clamped["remainingPercent"].(float64); !ok || got != 0 {
			t.Errorf("Opus週 remainingPercent = %#v, want 0", clamped["remainingPercent"])
		}
		if _, ok := clamped["resetsAt"]; ok {
			t.Errorf("Opus週 row has resetsAt key without a reset: %#v", clamped)
		}
		if _, ok := clamped["stale"]; ok {
			t.Errorf("Opus週 row has stale key: %#v", clamped)
		}
	})

	t.Run("stale", func(t *testing.T) {
		rows := subscriptions(t, tui.Snapshot{
			ID: "main", Connected: true, Running: true,
			SubscriptionUsage: llm.SubscriptionObservations{
				{Provider: "claude", ObservedAt: now.Add(-time.Hour), PercentInvalidatedAt: now.Add(-time.Minute), SubscriptionUsage: llm.SubscriptionUsage{Window: "five_hour"}},
			},
		})
		if len(rows) != 1 {
			t.Fatalf("subscriptions = %#v, want 1 row", rows)
		}
		row := find(t, rows, "5h")
		if got, ok := row["stale"].(bool); !ok || !got {
			t.Errorf("5h stale = %#v, want true", row["stale"])
		}
		if row["text"] != "5h —" {
			t.Errorf("5h text = %#v, want 5h —", row["text"])
		}
		if _, ok := row["remainingPercent"]; ok {
			t.Errorf("stale row has remainingPercent key: %#v", row)
		}
		if _, ok := row["resetsAt"]; ok {
			t.Errorf("stale row has resetsAt key without a reset: %#v", row)
		}
	})

	t.Run("unlimited", func(t *testing.T) {
		rows := subscriptions(t, tui.Snapshot{
			ID: "main", Connected: true, Running: true,
			SubscriptionUsage: llm.SubscriptionObservations{
				{Provider: "github-copilot", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "monthly", Status: llm.SubscriptionUnlimited}},
			},
		})
		if len(rows) != 1 {
			t.Fatalf("subscriptions = %#v, want 1 row", rows)
		}
		row := find(t, rows, "月")
		if row["provider"] != "Copilot" || row["text"] != "月 無制限" {
			t.Errorf("row = %#v, want Copilot / 月 無制限", row)
		}
		for _, key := range []string{"remainingPercent", "stale", "resetsAt"} {
			if _, ok := row[key]; ok {
				t.Errorf("unlimited row has %s key: %#v", key, row)
			}
		}
	})

	t.Run("unknown reset time", func(t *testing.T) {
		rows := subscriptions(t, tui.Snapshot{
			ID: "main", Connected: true, Running: true,
			SubscriptionUsage: llm.SubscriptionObservations{
				{Provider: "claude", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day", UsedPercent: mobileContractFloat(20)}},
			},
		})
		if len(rows) != 1 {
			t.Fatalf("subscriptions = %#v, want 1 row", rows)
		}
		row := find(t, rows, "週")
		if row["text"] != "週 残り80%" {
			t.Errorf("週 text = %#v, want 週 残り80%%", row["text"])
		}
		if got, ok := row["remainingPercent"].(float64); !ok || got != 80 {
			t.Errorf("週 remainingPercent = %#v, want 80", row["remainingPercent"])
		}
		if _, ok := row["resetsAt"]; ok {
			t.Errorf("row has resetsAt key without a reset: %#v", row)
		}
		if _, ok := row["stale"]; ok {
			t.Errorf("row has stale key: %#v", row)
		}
	})
}

func TestMobileReportedContext(t *testing.T) {
	s := tui.Snapshot{Selection: &sessionstore.RuntimeSelection{Model: "opus"}, LastGeneration: &llm.GenerationStatistics{Model: "opus", ContextKnown: true, ContextTokens: 235533, ContextWindow: 1_000_000}}
	stats := mobileStatusStatsData(s, mobileLiveState{}, time.Time{})
	if stats == nil || stats.ContextInput == nil || *stats.ContextInput != 235533 || stats.ContextWindow != 1_000_000 {
		t.Fatal("reported main context missing", stats)
	}
	row := viewer.Row{LastUsage: viewer.Usage{Known: true, Input: 800000}, LastContext: viewer.CallContext{Known: true, Input: 235533}}
	if card := mobileOrchestrationStatsFor(row); card == nil || card.Input != 235533 {
		t.Fatal("child context must use the last call instead of total usage", card)
	}
}
