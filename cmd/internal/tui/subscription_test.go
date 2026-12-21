package tui

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

func TestSubscriptionFooterClaudeWeeklyModels(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	reset := now.Add(48 * time.Hour)
	var s Snapshot
	s.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
		{Window: "seven_day_sonnet", UsedPercent: new(53.0), ResetsAt: reset},
		{Window: "seven_day", UsedPercent: new(44.0), ResetsAt: reset},
		{Window: "seven_day_opus", UsedPercent: new(32.0), ResetsAt: reset},
		{Window: "seven_day_fable", UsedPercent: new(18.0), ResetsAt: reset},
	}}, now)
	windows := subscriptionWindows(s, UIState{Now: now})
	for _, tc := range []struct {
		name  string
		ascii bool
		want  string
	}{
		{"UTF-8", false, " · Claude 週 残り56% · Fable週 残り82% · Opus週 残り68% · Sonnet週 残り47%"},
		{"ASCII", true, " / Claude 7d left 56% / Fable7d left 82% / Opus7d left 68% / Sonnet7d left 47%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := subscriptionBar(windows, Theme{ASCII: tc.ascii}, 160).plain(); got != tc.want {
				t.Fatalf("subscription footer:\ngot  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestSubscriptionFooterKeepsClaudeUsagePercent(t *testing.T) {
	now := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	minuteReset := now.Add(10 * time.Minute)
	exactReset := minuteReset.Add(43 * time.Second)
	var s Snapshot
	s.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
		{Window: "five_hour", UsedPercent: new(15.0), ResetsAt: minuteReset, PercentFromClaudeUsage: true},
	}}, now)
	u := UIState{Now: now, Theme: Theme{Plain: true}}
	observeEvent := func(at, resetsAt time.Time, used *float64) {
		u.Now = at
		u.Viewer.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
			{Window: "five_hour", Status: "allowed", ResetsAt: resetsAt, UsedPercent: used},
		}}, at)
	}
	assertFooter := func(want string) {
		t.Helper()
		if got := subscriptionBar(subscriptionWindows(s, u), u.Theme, 160).plain(); got != want {
			t.Fatalf("footer = %q, want %q", got, want)
		}
	}
	assertFooter(" · Claude 5h 残り85%")
	observeEvent(minuteReset.Add(time.Second), exactReset, nil)
	assertFooter(" · Claude 5h 残り85%")
	observeEvent(minuteReset.Add(2*time.Second), exactReset, new(31.0))
	assertFooter(" · Claude 5h 残り69%")
	observeEvent(exactReset, exactReset.Add(5*time.Hour), nil)
	assertFooter(" · Claude 5h —")
}

func TestSubscriptionUsageAcrossSessionTree(t *testing.T) {
	dir := t.TempDir()
	f := testsession.WriteWorkerTierTree(t, dir)
	store, err := localfile.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	shortReset, weekReset := now.Add(3*time.Hour), now.AddDate(0, 0, 4)
	opusReset := now.Add(time.Minute)
	appendUsage := func(id session.ID, provider string, windows ...llm.SubscriptionUsage) time.Time {
		t.Helper()
		item, err := store.AppendHostRecordRecorded(t.Context(), id, sessionstore.HostRecord{
			Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{
				Kind: llm.ActivitySubscriptionUsage, Provider: provider, Subscription: windows,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return item.RecordedAt
	}
	weekAt := appendUsage(f.Lead, "claude",
		llm.SubscriptionUsage{Window: "five_hour", UsedPercent: new(25.0), ResetsAt: shortReset},
		llm.SubscriptionUsage{Window: "seven_day", Status: "allowed_warning", UsedPercent: new(31.0), ResetsAt: weekReset})
	shortAt := appendUsage("main", "claude", llm.SubscriptionUsage{Window: "five_hour", Status: "allowed", UsedPercent: new(71.0), ResetsAt: shortReset})
	opusAt := appendUsage("main", "claude", llm.SubscriptionUsage{Window: "seven_day_opus", Status: "rejected", UsedPercent: new(89.0), ResetsAt: opusReset})
	appendUsage("main", "claude", llm.SubscriptionUsage{Window: "overage", Status: "allowed"})
	zeroAt := appendUsage("main", "openai-codex",
		llm.SubscriptionUsage{Window: "primary", UsedPercent: new(41.0), WindowMinutes: new(int64(10080)), ResetsAt: weekReset},
		llm.SubscriptionUsage{Window: "secondary", UsedPercent: new(0.0), WindowMinutes: new(int64(300)), ResetsAt: shortReset})
	archived := f.Workers["qwen-archived"]
	codexAt := appendUsage(archived, "openai-codex", llm.SubscriptionUsage{Window: "primary", UsedPercent: new(74.0), WindowMinutes: new(int64(10080)), ResetsAt: weekReset})
	if moved, err := store.ArchiveChild(t.Context(), localfile.ArchiveEntry{ChildID: archived, ParentID: f.Lead, OperationID: "qwen-archived", Status: operation.StatusCompleted}); err != nil || !moved {
		t.Fatal(moved, err)
	}
	// This settled fixture simulates two live writers below. Hold the
	// same leases as a real Host so the parent cannot archive/compress a log
	// between locating it and appending a fresh observation. The archived
	// qwen worker above still exercises the read-only archive path.
	for _, id := range []session.ID{f.Lead, f.Workers["flash-first"]} {
		lease, err := store.AcquireWriter(id)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
	}
	h, err := host.New(t.Context(), host.Config{Directory: dir, Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: archiveAnalysisModel{}, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	_, items, _, err := store.ReadSnapshot(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := h.Resume(t.Context(), host.Options{ID: "main", Configuration: items[0].Data.(sessionstore.HostRecord).Configuration})
	if err != nil {
		t.Fatal(err)
	}
	v, err := owner.InspectBefore(0, 1)
	if err != nil || !v.History.Older {
		t.Fatal("expected limited tail", err, v.History)
	}
	m := NewModel("main")
	if err := m.seedTail(v); err != nil {
		t.Fatal(err)
	}
	reader := viewer.ParentReader{Host: h, ParentID: "main", Directory: dir}
	handler := analysisTestExtension(h, dir)
	call := func(ctx context.Context, raw jsontext.Value) (jsontext.Value, error) {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/v1/extension", bytes.NewReader(raw))
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		return jsontext.Value(out.Body.Bytes()), nil
	}
	remote := viewer.Remote{ParentID: "main", Parent: reader, Call: call, CallPages: func(ctx context.Context, raw jsontext.Value, consume func(jsontext.Value) error) error {
		reply, err := call(ctx, raw)
		if err != nil {
			return err
		}
		return consume(reply)
	}}
	panel := viewer.NewPanel(t.Context(), "main", viewer.NewClient(remote, viewer.New(viewer.SubagentOptions()), nil))
	defer panel.Close()
	u := UIState{View: ViewChat, Now: opusReset, Theme: Theme{Plain: true}}
	waitFor(t, func() bool {
		u.Viewer = panel.Snapshot(u.Now)
		return len(u.Viewer.SubscriptionUsage) == 3
	})
	bar := usagePanelText(m.Snapshot(), u, makeLayout(160, 40)).plain()
	// Freeze display time and compare the entire footer, not a set of
	// substrings, against the former full-replay breadth-first path.
	oldUI := u
	oldUI.Viewer.SubscriptionUsage = replaySubscriptionForFooter(t, owner, dir)
	if want := usagePanelText(m.Snapshot(), oldUI, makeLayout(160, 40)).plain(); bar != want {
		t.Fatalf("projected vs full-replay footer:\nnew: %s\nold: %s", bar, want)
	}
	for _, want := range []string{"ChatGPT 週 残り26%", "5h 残り100%", "Claude 5h 残り29%", "週 残り69%"} {
		if !strings.Contains(bar, want) {
			t.Fatalf("footer missing %q: %s", want, bar)
		}
	}
	if strings.Contains(bar, "Opus") || strings.Contains(bar, "超過") {
		t.Fatal("footer included expired or unknown usage", bar)
	}
	if err := m.EnsureAnalysis(t.Context(), reader); err != nil {
		t.Fatal(err)
	}
	report, err := m.readAnalysisScreen(t.Context(), analysisTestScreen(remote.ReadAnalysis), u.Now, u.Viewer.Rows, nil, viewer.AnalysisView{View: analysis.SubscriptionUsageView})
	if err != nil {
		t.Fatal(err)
	}
	if report.Tree == nil || report.Tree.Partial || len(report.SubscriptionUsage) != 7 {
		t.Fatal("incomplete subscription analysis", report.SubscriptionUsage)
	}
	encoded, err := analysis.Encode(report, "json")
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct{ SubscriptionUsage []analysis.SubscriptionWindow }
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	find := func(provider, window string) analysis.SubscriptionWindow {
		t.Helper()
		i := slices.IndexFunc(decoded.SubscriptionUsage, func(w analysis.SubscriptionWindow) bool { return w.Provider == provider && w.Window == window })
		if i < 0 {
			t.Fatalf("JSON missing %s %s", provider, window)
		}
		return decoded.SubscriptionUsage[i]
	}
	for _, want := range []struct {
		provider, window, status string
		used                     float64
		observed, reset          time.Time
	}{
		{"openai-codex", "primary", "", 74, codexAt, weekReset},
		{"openai-codex", "secondary", "", 0, zeroAt, shortReset},
		{"claude", "five_hour", "allowed", 71, shortAt, shortReset},
		{"claude", "seven_day", "allowed_warning", 31, weekAt, weekReset},
	} {
		w := find(want.provider, want.window)
		if w.State != "observed" || w.UsedPercent == nil || *w.UsedPercent != want.used || w.Status != want.status || !w.ObservedAt.Equal(want.observed) || !w.ResetsAt.Equal(want.reset) {
			t.Fatalf("wrong observation for %s %s: %+v", want.provider, want.window, w)
		}
	}
	if w := find("claude", "seven_day_opus"); w.State != "reset_since" || w.UsedPercent != nil || w.Status != "rejected" || !w.ResetsAt.Equal(opusReset) || !w.ObservedAt.Equal(opusAt) {
		t.Fatalf("expired observation displayed as current: %+v", w)
	}
	if w := find("claude", "seven_day_sonnet"); w.State != "unknown" || w.UsedPercent != nil || !w.ObservedAt.IsZero() {
		t.Fatalf("unreported window acquired a value: %+v", w)
	}
	if w := find("claude", "overage"); w.State != "unknown" || w.UsedPercent != nil || w.Status != "allowed" || w.ObservedAt.IsZero() {
		t.Fatalf("status-only observation lost: %+v", w)
	}
	markdown, err := analysis.Encode(report, "markdown")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(markdown), "## Subscription usage\n")
	for _, want := range []string{"secondary / 100% left / used 0%", "reset since " + opusReset.Format(time.RFC3339), "observed " + opusAt.Format(time.RFC3339), "seven\\_day\\_sonnet / unknown"} {
		if !strings.Contains(section, want) {
			t.Fatalf("Markdown missing %q: %s", want, section)
		}
	}
	if strings.Contains(section, "89%") {
		t.Fatal("Markdown included an expired percent", section)
	}
	appendUsage(f.Lead, "claude", llm.SubscriptionUsage{Window: "seven_day", Status: "allowed_warning", UsedPercent: new(32.0), ResetsAt: weekReset})
	waitFor(t, func() bool {
		u.Viewer = panel.Snapshot(u.Now)
		return strings.Contains(usagePanelText(m.Snapshot(), u, makeLayout(160, 40)).plain(), "週 残り68%")
	})
	report = m.Analysis(u.Now, u.Viewer.Rows, u.Viewer.SubscriptionUsage)
	if lines := strings.Join(analysis.Lines(report, analysis.SubscriptionUsageView, true), "\n"); !strings.Contains(lines, "Claude seven_day / 68% left / used 32%") {
		t.Fatal("open analysis missed the live weekly update", lines)
	}

	awaitWeekly := func(label string) {
		t.Helper()
		waitFor(t, func() bool {
			u.Viewer = panel.Snapshot(u.Now)
			return strings.Contains(usagePanelText(m.Snapshot(), u, makeLayout(160, 40)).plain(), "週 "+label)
		})
	}
	checkStaleWeekly := func(status string) {
		t.Helper()
		awaitWeekly("—")
		report, err := m.readAnalysisScreen(t.Context(), analysisTestScreen(remote.ReadAnalysis), u.Now, u.Viewer.Rows, nil, viewer.AnalysisView{View: analysis.SubscriptionUsageView})
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range report.SubscriptionUsage {
			if w.Provider == "claude" && w.Window == "seven_day" {
				if w.State != "stale" || w.UsedPercent != nil || w.Status != status {
					t.Fatalf("stale allowance displayed as current: %+v", w)
				}
				return
			}
		}
		t.Fatal("missing stale Claude weekly window")
	}
	rejection := llm.SubscriptionUsage{Window: "seven_day", Status: "rejected", UsedPercent: new(99.0), ResetsAt: weekReset}
	appendUsage(f.Lead, "claude", rejection)
	awaitWeekly("残り1%")
	appendUsage(f.Lead, "claude", llm.SubscriptionUsage{Window: rejection.Window, Status: "allowed", ResetsAt: weekReset})
	checkStaleWeekly("allowed")

	appendUsage(f.Lead, "claude", rejection)
	awaitWeekly("残り1%")
	child := f.Workers["flash-first"]
	turn := session.Turn{ID: "claude-recovery", PreviousTurnID: "turn", Type: session.TurnRegular}
	if err := store.AppendTurn(t.Context(), child, turn); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendModelResponse(t.Context(), child, sessionstore.ModelResponse{
		TurnID: turn.ID, Response: llm.Response{Provider: "claude", Stop: llm.StopComplete},
	}); err != nil {
		t.Fatal(err)
	}
	checkStaleWeekly("")
	appendUsage(f.Lead, "claude", llm.SubscriptionUsage{Window: rejection.Window, Status: "allowed", UsedPercent: new(2.0), ResetsAt: weekReset})
	awaitWeekly("残り98%")
}

// Test oracle of the old descendant path; production must not use this replay.
func replaySubscriptionForFooter(t *testing.T, owner *host.Session, dir string) llm.SubscriptionObservations {
	t.Helper()
	// This comparison deliberately replays the complete tree, not just the
	// Operations referenced by the first page of the root transcript.
	var rootOperations []operation.Operation
	owner.VisitRemoteOperations(func(op operation.Operation) {
		copy := op
		copy.State = op.State.Clone()
		rootOperations = append(rootOperations, copy)
	})
	slices.SortFunc(rootOperations, func(a, b operation.Operation) int { return strings.Compare(string(a.ID), string(b.ID)) })
	type node struct {
		id  session.ID
		ops []operation.Operation
	}
	queue := []node{{owner.ID, rootOperations}}
	seen := map[session.ID]bool{owner.ID: true}
	var latest llm.SubscriptionObservations
	for len(queue) != 0 {
		n := queue[0]
		queue = queue[1:]
		for _, op := range n.ops {
			plan, err := subagent.DecodePlan(op)
			if err != nil || plan.Action != "start" || plan.ParentID != n.id || seen[plan.ChildID] {
				continue
			}
			child, err := subagent.ReadChildSnapshot(t.Context(), dir, plan.ChildID)
			if err != nil {
				continue
			}
			c := child.Configuration
			if c == nil || c.ParentID != n.id || c.OperationID != op.ID || c.ChildID != plan.ChildID {
				continue
			}
			seen[plan.ChildID] = true
			latest.Merge(child.SubscriptionUsage)
			queue = append(queue, node{plan.ChildID, child.View.Operations})
		}
	}
	return latest
}

func TestSubscriptionUsesLastPercentageFromSameCycle(t *testing.T) {
	now := time.Date(2026, 11, 23, 4, 0, 0, 0, time.UTC)
	reset := now.Add(24 * time.Hour)
	var latest llm.SubscriptionObservations
	latest.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
		{Window: "seven_day", Status: "rejected", ResetsAt: reset.Add(time.Second)},
	}}, now)
	// A different descendant can supply the earlier percentage after the
	// newer status has already been merged.
	var other llm.SubscriptionObservations
	other.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
		{Window: "seven_day", Status: "allowed_warning", UsedPercent: new(99.0), ResetsAt: reset},
	}}, now.Add(-time.Minute))
	latest.Merge(other)
	latest.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "openai-codex", Subscription: []llm.SubscriptionUsage{
		{Window: "secondary", UsedPercent: new(0.0)},
	}}, now)
	windows := analysis.SubscriptionWindows(latest, now)
	var weekly, secondary analysis.SubscriptionWindow
	for _, w := range windows {
		switch w.Window {
		case "seven_day":
			weekly = w
		case "secondary":
			secondary = w
		}
	}
	if weekly.UsedPercent == nil || *weekly.UsedPercent != 99 || weekly.Status != "rejected" ||
		!weekly.ObservedAt.Equal(now) || !weekly.PercentTime().Equal(now.Add(-time.Minute)) {
		t.Fatalf("status and percentage came from different cycles or lost their timestamps: %+v", weekly)
	}
	if secondary.UsedPercent != nil || secondary.State != "unknown" {
		t.Fatalf("legacy placeholder became a full window: %+v", secondary)
	}
	r := analysis.Report{At: now, SubscriptionUsage: []analysis.SubscriptionWindow{weekly, secondary}}
	output := analysisText(r, analysis.SubscriptionUsageView, 99, false)
	_, secondaryRow, _ := strings.Cut(output, "ChatGPT secondary")
	if !strings.Contains(output, "used 99.0%  rejected") || !strings.Contains(secondaryRow, "—") ||
		strings.Contains(secondaryRow, "100.0%") || strings.Contains(secondaryRow, "steady") {
		t.Fatal("subscription status or placeholder was rendered incorrectly", output)
	}
	nextCycle := reset.AddDate(0, 0, 7)
	latest.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
		{Window: "seven_day", Status: "allowed", ResetsAt: nextCycle},
	}}, reset.Add(time.Minute))
	for _, w := range latest {
		if w.Window == "seven_day" && (w.UsedPercent != nil || !w.ResetsAt.Equal(nextCycle)) {
			t.Fatalf("percentage crossed a reset: %+v", w)
		}
	}
}

func TestSubscriptionResponseRecoveryUsesRecordedRuntime(t *testing.T) {
	now := time.Date(2026, 11, 23, 4, 0, 0, 0, time.UTC)
	m := NewModel("main")
	v := host.View{}
	appendItem := func(kind sessionstore.ItemKind, data any) {
		t.Helper()
		page := &v.History
		page.NextAfter++
		at := now.Add(time.Duration(page.NextAfter) * time.Second)
		page.Items = append(page.Items, host.HistoryItem{Sequence: page.NextAfter, RecordedAt: at, Kind: kind, Data: data})
		if err := m.apply(v); err != nil {
			t.Fatal(err)
		}
	}
	appendItem(sessionstore.ItemHostRecord, sessionstore.HostRecord{Kind: "configuration",
		Configuration: []byte(`{"Provider":{"provider":"claude","model":{"id":"claude-test"}}}`)})
	appendItem(sessionstore.ItemHostRecord, sessionstore.HostRecord{Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{
		Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
			{Window: "seven_day", Status: "rejected", UsedPercent: new(99.0), ResetsAt: now.Add(time.Hour)},
			{Window: "five_hour", Status: "allowed_warning", UsedPercent: new(90.0), ResetsAt: now.Add(time.Hour)},
		},
	}})
	appendItem(sessionstore.ItemModelResponse, sessionstore.ModelResponse{
		Response: llm.Response{Provider: "openai-codex", Stop: llm.StopComplete},
	})
	appendItem(sessionstore.ItemModelResponse, sessionstore.ModelResponse{
		AdapterError: true, Response: llm.Response{Stop: llm.StopComplete},
	})
	u := UIState{Now: now.Add(time.Minute), Theme: Theme{Plain: true}}
	footer := func() string { return usagePanelText(m.Snapshot(), u, makeLayout(160, 40)).plain() }
	if got := footer(); !strings.Contains(got, "週 残り1%") {
		t.Fatal("an unrelated response cleared the percentage", got)
	}
	appendItem(sessionstore.ItemModelResponse, sessionstore.ModelResponse{Response: llm.Response{Stop: llm.StopComplete}})
	if got := footer(); !strings.Contains(got, "週 —") || !strings.Contains(got, "5h 残り10%") {
		t.Fatal("a successful response did not retire just the rejected percentage", got)
	}
}

func TestSubscriptionFooterWidthAndReset(t *testing.T) {
	now := time.Date(2026, 11, 21, 20, 50, 0, 0, time.Local)
	s := statsFixture("openai-codex")
	s.Version = 1
	s.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "openai-codex", Subscription: []llm.SubscriptionUsage{
		{Window: "primary", UsedPercent: new(74.0), WindowMinutes: new(int64(10080)), ResetsAt: now.AddDate(0, 0, 3)},
	}}, now)
	u := UIState{Now: now, Theme: Theme{Plain: true, Still: true}, Viewer: viewer.PanelSnapshot{Version: 1}, cache: &bodyCache{}}
	reset := now.Add(4 * time.Hour)
	u.Viewer.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
		{Window: "five_hour", UsedPercent: new(71.0), ResetsAt: reset},
		{Window: "seven_day", UsedPercent: new(31.0)},
	}}, now)
	for _, width := range []int{19, 44, 80, 120, 160} {
		f := RenderFrame(s, u, width, 24)
		bounds(t, f, width, 24)
		bar := f.Lines[len(f.Lines)-1]
		if strings.Contains(bar, "残り") || strings.Contains(bar, "ChatGPT") || strings.Contains(bar, "Claude") {
			t.Fatal("allowance leaked into footer", width, bar)
		}
		if width >= 44 && !strings.Contains(bar, "10.0 tok/s") {
			t.Fatal("narrow screen lost speed", bar)
		}
		panel := usagePanelText(s, u, makeLayout(width, 24)).plain()
		if width >= 80 && (!strings.Contains(panel, "ChatGPT 週 残り26%") || !strings.Contains(panel, "Claude 5h 残り29%") || !strings.Contains(panel, "週 残り69%")) {
			t.Fatal("usage panel missed provider", width, panel)
		}
	}
	if deadline := nextRender(s, u, ViewChat); !deadline.IsZero() {
		t.Fatal("hidden allowances woke idle display", deadline)
	}
	u.Sheet = &Sheet{usage: true}
	if deadline := nextRender(s, u, ViewChat); !deadline.Equal(reset) {
		t.Fatal("usage panel does not schedule reset", deadline)
	}
	u.Now = reset
	f := RenderFrame(s, u, 160, 24)
	if bar := frameText(f); strings.Contains(bar, "残り29%") || !strings.Contains(bar, "Claude 週 残り69%") || !strings.Contains(bar, "ChatGPT 週 残り26%") {
		t.Fatal("usage sheet kept a window at its reset", bar)
	}
}

func usagePanelText(s Snapshot, u UIState, l layout) line {
	return textLine(strings.Join(usageSheet(s, u, l.main, 0).Lines, " "), normal)
}

func TestSubscriptionResetsAtLessFiveHourExpiresAfterPeriod(t *testing.T) {
	now := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	percentAt := now.Add(-10 * time.Minute)
	expiry := percentAt.Add(5 * time.Hour)
	s := Snapshot{SubscriptionUsage: llm.SubscriptionObservations{{
		Provider: "claude", ObservedAt: now, PercentObservedAt: percentAt,
		SubscriptionUsage: llm.SubscriptionUsage{Window: "five_hour", Status: "allowed", UsedPercent: new(20.0), PercentFromClaudeUsage: true},
	}}}
	u := UIState{Now: now, Theme: Theme{Plain: true}}
	panel := func() string { return usagePanelText(s, u, makeLayout(160, 40)).plain() }
	if got := panel(); !strings.Contains(got, "Claude 5h 残り80%") {
		t.Fatalf("current window missing from /usage: %q", got)
	}
	u.Now = expiry.Add(-time.Second)
	if got := panel(); !strings.Contains(got, "Claude 5h 残り80%") {
		t.Fatalf("window expired before its period elapsed: %q", got)
	}
	u.Now = expiry
	if got := panel(); strings.Contains(got, "5h 残り80%") || strings.Contains(got, "Claude 5h") {
		t.Fatalf("/usage kept the window after its period: %q", got)
	}
	var fiveHour analysis.SubscriptionWindow
	for _, w := range analysis.SubscriptionWindows(s.SubscriptionUsage, expiry) {
		if w.Provider == "claude" && w.Window == "five_hour" {
			fiveHour = w
		}
	}
	if fiveHour.State != "reset_since" || fiveHour.UsedPercent != nil || !fiveHour.ResetsAt.IsZero() {
		t.Fatalf("expected reset_since without a percent: %+v", fiveHour)
	}
	report := analysis.Report{At: expiry, SubscriptionUsage: []analysis.SubscriptionWindow{fiveHour}}
	if text := analysisText(report, analysis.SubscriptionUsageView, 120, false); !strings.Contains(text, "Claude 5h") || !strings.Contains(text, "reset passed") {
		t.Fatalf("/analyze dropped the reset state: %q", text)
	}
}

func TestNextRenderSchedulesUsagePanelPeriodExpiry(t *testing.T) {
	now := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	s := statsFixture("claude")
	s.Version = 1
	s.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
		{Window: "five_hour", Status: "allowed", UsedPercent: new(20.0)},
	}}, now)
	u := UIState{Now: now, Theme: Theme{Plain: true, Still: true}, Viewer: viewer.PanelSnapshot{Version: 1}, cache: &bodyCache{}}
	if deadline := nextRender(s, u, ViewChat); !deadline.IsZero() {
		t.Fatalf("hidden allowances woke idle display: %v", deadline)
	}
	u.Sheet = &Sheet{usage: true}
	if deadline := nextRender(s, u, ViewChat); !deadline.Equal(now.Add(5 * time.Hour)) {
		t.Fatalf("usage panel did not schedule the period expiry: %v", deadline)
	}
	// A percentage invalidated by a status event still schedules its window's
	// period expiry even when no reset time was reported.
	invalidatedAt := now.Add(9 * time.Hour)
	u.Viewer.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
		{Window: "five_hour", Status: "allowed", UsedPercent: new(20.0)},
	}}, invalidatedAt)
	u.Viewer.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", Subscription: []llm.SubscriptionUsage{
		{Window: "five_hour", Status: "allowed"},
	}}, invalidatedAt.Add(time.Minute))
	u.Now = invalidatedAt.Add(time.Minute)
	if got := u.Viewer.SubscriptionUsage; len(got) != 1 || got[0].UsedPercent != nil || got[0].PercentInvalidatedAt.IsZero() || !got[0].ResetsAt.IsZero() {
		t.Fatalf("fixture did not invalidate the percent without a reset: %+v", got)
	}
	if deadline := nextRender(s, u, ViewChat); !deadline.Equal(invalidatedAt.Add(time.Minute + 5*time.Hour)) {
		t.Fatalf("invalidated observation did not schedule its period expiry: %v", deadline)
	}
}
