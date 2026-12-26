package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestAnalysisSheetSwitchRefreshAndResize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := openAnalysis(t.Context())
		defer p.cancel()
		s, v, theme := Snapshot{}, viewer.PanelSnapshot{}, Theme{Plain: true}
		updates := make(chan analysisUpdate, 1)
		var requested, ledgers []viewer.AnalysisView
		var fail bool
		read := func(_ context.Context, now time.Time, _ viewer.PanelSnapshot, view viewer.AnalysisView) (analysis.Report, error) {
			requested = append(requested, view)
			if fail {
				return analysis.Report{}, errors.New("read failed")
			}
			r := analysisFixture()
			r.At = now
			return (analysis.TreeData{Report: r}).Screen(view).Report, nil
		}
		ledger := func(_ context.Context, _ time.Duration, view viewer.AnalysisView) (subagent.UsageReport, error) {
			ledgers = append(ledgers, view)
			return subagent.UsageReport{}, nil
		}
		request := func(width int) {
			p.request(read, ledger, s, v, theme, time.Now(), width, updates)
			synctest.Wait()
		}
		choose := func(want string) {
			for i, option := range p.picker.Options {
				if option == want {
					p.picker.Selection = i
					p.key(Key{Name: "enter"}, Frame{})
					return
				}
			}
			t.Fatal("no picker option", want)
		}
		request(80)
		if len(requested) != 0 || len(updates) != 0 {
			t.Fatal("picker fetched hidden data", requested)
		}
		choose("Time")
		request(80)
		wall := <-updates
		p.accept(wall, time.Now(), 80)
		if p.report == nil || len(p.report.Timeline) != 0 || p.rendered.raw {
			t.Fatal("did not read the wall clock alone")
		}
		if now := time.Now(); nextRender(s, UIState{analysis: p, Now: now}, ViewChat) != now.Add(30*time.Second) {
			t.Fatal("wall sheet did not schedule a refresh")
		}
		// Leave a completed refresh result unconsumed before switching modes.
		// Its arrival must not replace the new sheet or affect its loading state.
		s.Version++
		time.Sleep(time.Second)
		request(80)
		old := <-updates
		p.key(Key{Text: "e"}, Frame{})
		request(80)
		p.accept(old, time.Now(), 80)
		if p.report != nil || p.rows != nil || p.cancelRead == nil {
			t.Fatal("old Time result affected the Raw sheet")
		}
		raw := <-updates
		p.accept(raw, time.Now(), 160) // terminal resized while reading
		if p.report == nil || p.rows != nil || !p.raw || len(p.report.Timeline) == 0 || len(p.report.Dashboard.Wall.Spans) != 0 {
			t.Fatal("wrong-width rows or a non-selected report were retained")
		}
		request(160)
		p.accept(<-updates, time.Now(), 160)
		if len(requested) != 3 || requested[0] != (viewer.AnalysisView{View: "Time"}) || requested[2] != (viewer.AnalysisView{View: "Time", Raw: true}) ||
			p.rendered.width != 160 || !p.rendered.raw || len(p.rows) == 0 || len(ledgers) != 0 {
			t.Fatal("width-only change fetched data or lost Raw rendering", requested, p.rendered, ledgers)
		}
		p.key(Key{Name: "escape"}, Frame{})
		request(160)
		p.accept(raw, time.Now(), 160)
		if p.report != nil || p.rows != nil || len(requested) != 3 {
			t.Fatal("picker retained or refetched a previous sheet")
		}
		choose("Usage")
		request(160)
		p.accept(<-updates, time.Now(), 160)
		if len(ledgers) != 0 || p.report.Ledger != nil {
			t.Fatal("Token breakdown fetched a charge ledger", ledgers)
		}
		fail = true
		time.Sleep(30 * time.Second)
		request(160)
		p.accept(<-updates, time.Now(), 160)
		if p.report == nil || len(p.rows) == 0 || !strings.Contains(p.problem, "read failed") || len(ledgers) != 0 {
			t.Fatal("a refresh error lost the visible report or fetched a ledger", p.problem, ledgers)
		}
	})
}

func TestAnalysisNavigationInvalidatesRenderedRows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := openAnalysis(t.Context())
		defer p.cancel()
		s, v := Snapshot{}, viewer.PanelSnapshot{}
		updates := make(chan analysisUpdate, 1)
		reset := time.Now().Add(10 * time.Second)
		var observations []time.Time
		read := func(_ context.Context, at time.Time, _ viewer.PanelSnapshot, view viewer.AnalysisView) (analysis.Report, error) {
			observations = append(observations, at)
			r := analysisFixture()
			r.At = at
			r.SubscriptionUsage = []analysis.SubscriptionWindow{{ResetsAt: reset}}
			return r, nil
		}
		show := func(name string, width int, fetch bool) {
			t.Helper()
			p.picker = analyzePicker(name)
			p.key(Key{Name: "enter"}, Frame{})
			p.request(read, nil, s, v, Theme{}, time.Now(), width, updates)
			if (p.cancelRead != nil) != fetch {
				t.Fatalf("unexpected fetch state %s", name)
			}
			if fetch {
				p.accept(<-updates, time.Now(), width)
			}
			if p.rendered.view != name || p.rendered.width != width || len(p.rows) == 0 {
				t.Fatal("blank sheet", name)
			}
			p.key(Key{Name: "escape"}, Frame{})
			time.Sleep(time.Second)
		}
		show("Overview", 100, true)
		show("Tools", 100, true)
		show("Overview", 100, false)
		show("Overview", 80, true)
		if !observations[0].Equal(observations[1]) || !observations[1].Equal(observations[2]) {
			t.Fatal("navigation advanced observation")
		}
		s.Version++
		show("Overview", 80, true)
		v.Version++
		show("Overview", 80, true)
		show("Overview", 80, false)
		v.SubscriptionUsage = llm.SubscriptionObservations{{Provider: "claude", ObservedAt: time.Now()}}
		show("Overview", 80, true)
		time.Sleep(2 * time.Second)
		show("Overview", 80, true)
		time.Sleep(analysis.ScreenLifetime)
		show("Overview", 80, true)
		for i := 3; i < len(observations); i++ {
			if !observations[i].After(observations[i-1]) {
				t.Fatal("stale observation", observations)
			}
		}
	})
}

func TestAnalysisSlowLedgerDoesNotBlockOrReplaceAnotherSheet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := openAnalysis(t.Context())
		defer p.cancel()
		updates := make(chan analysisUpdate, 1)
		read := func(context.Context, time.Time, viewer.PanelSnapshot, viewer.AnalysisView) (analysis.Report, error) {
			return analysisFixture(), nil
		}
		ledger := func(ctx context.Context, _ time.Duration, _ viewer.AnalysisView) (subagent.UsageReport, error) {
			select {
			case <-time.After(5 * time.Second):
				return subagent.UsageReport{}, nil
			case <-ctx.Done():
				return subagent.UsageReport{}, ctx.Err()
			}
		}
		for _, cancel := range []bool{true, false} {
			name := "Agents"
			p.picker = analyzePicker(name)
			p.key(Key{Name: "enter"}, Frame{})
			p.request(read, ledger, Snapshot{}, viewer.PanelSnapshot{}, Theme{}, time.Now(), 100, updates)
			time.Sleep(200 * time.Millisecond)
			synctest.Wait()
			if len(updates) == 0 {
				t.Fatal("sheet blocked by ledger")
			}
			p.accept(<-updates, time.Now(), 100)
			if len(p.rows) == 0 || !p.loadingLedger || p.cancelRead == nil || len(p.saved) != 0 {
				t.Fatal("preview state", name)
			}
			if cancel {
				p.key(Key{Name: "escape"}, Frame{})
				time.Sleep(6 * time.Second)
				if p.loadingLedger || len(updates) != 0 {
					t.Fatal("cancelled ledger replaced picker")
				}
			} else {
				p.accept(<-updates, time.Now(), 100)
				if p.loadingLedger || p.report.Ledger == nil || p.cancelRead != nil || len(p.saved) != 1 {
					t.Fatal("ledger missing")
				}
			}
		}
	})
}

func TestAnalysisRefreshErrorPreservesPickerHit(t *testing.T) {
	p := openAnalysis(t.Context())
	defer p.cancel()
	now := time.Now()
	p.picker, p.view = nil, "Tools"
	target := analysisTarget{view: p.view, width: 100, ja: p.ja}
	p.saved = map[analysisTarget][]line{target: {textLine("saved", normal)}}
	p.expires = now.Add(time.Second)
	updates := make(chan analysisUpdate, 1)
	read := func(context.Context, time.Time, viewer.PanelSnapshot, viewer.AnalysisView) (analysis.Report, error) {
		return analysis.Report{}, errors.New("refresh failed")
	}
	p.request(read, nil, Snapshot{}, viewer.PanelSnapshot{}, Theme{}, now, 100, updates)
	if p.report != nil || len(p.rows) != 1 || p.cancelRead != nil {
		t.Fatal("picker hit missing")
	}
	p.request(read, nil, Snapshot{}, viewer.PanelSnapshot{}, Theme{}, now.Add(time.Second), 100, updates)
	p.accept(<-updates, now.Add(time.Second), 100)
	if len(p.rows) != 1 || p.rendered != target || p.problem == "" {
		t.Fatal("lost visible rows on refresh failure")
	}
}

func TestOverviewShowsLiveSessionAgeOutsideCachedReport(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.Now = time.Unix(1800000000, 0)
	u.Viewer.Rows = []viewer.Row{
		{ID: "worker", Elapsed: viewer.Duration{Known: true, Value: 10 * time.Second}},
		{ID: s.ID, Runtime: viewer.RuntimeRunning, Elapsed: viewer.Duration{Known: true, Value: 1369*time.Hour + 47*time.Minute}},
	}
	p := &analysisScreen{view: "Overview", ja: true, rows: []line{textLine("cached graph", normal)}, rendered: analysisTarget{view: "Overview", width: 99}}
	u.analysis = p
	first := RenderFrame(s, u, 100, 24)
	if !strings.Contains(first.Lines[0], analysisQuestion(p.view, true)) || !strings.HasSuffix(first.Lines[0], "開始から 1369h47m") || first.Lines[1] != "cached graph" {
		t.Fatal(first.Lines[:2])
	}
	u.Viewer.Rows[1].Elapsed.Value += time.Minute
	second := RenderFrame(s, u, 100, 24)
	if !strings.HasSuffix(second.Lines[0], "開始から 1369h48m") || second.Lines[1] != first.Lines[1] || p.report != nil {
		t.Fatal(second.Lines[:2])
	}
	if narrow := RenderFrame(s, u, 24, 12); !strings.HasSuffix(narrow.Lines[0], "1369h48m") || textLine(narrow.Lines[0], normal).width() > 23 {
		t.Fatal(narrow.Lines[0])
	}
	p.ja = false
	if got := RenderFrame(s, u, 100, 24).Lines[0]; !strings.HasSuffix(got, "Session age 1369h48m") {
		t.Fatal(got)
	}
	p.view = "Time"
	if got := RenderFrame(s, u, 100, 24).Lines[0]; strings.Contains(got, "1369h48m") {
		t.Fatal(got)
	}
	p.view = "Overview"
	u.Viewer.Rows[1].Elapsed.Known = false
	if got := RenderFrame(s, u, 100, 24).Lines[0]; got != analysisQuestion("Overview", false) {
		t.Fatal(got)
	}
}

func TestOverviewClockTicksOnlyWhileSessionAgeVisible(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.Now = time.Unix(1800000000, 0)
	parent := &viewer.Row{ID: s.ID, Runtime: viewer.RuntimeRunning, Elapsed: viewer.Duration{Known: true}}
	u.Parent = parent
	p := &analysisScreen{view: "Overview"}
	u.analysis = p
	check := func(want time.Time) {
		t.Helper()
		if got := nextRender(s, u, ViewChat); !got.Equal(want) {
			t.Fatalf("next %v, want %v", got, want)
		}
	}
	parent.CreatedAt = u.Now.Add(-42 * time.Second)
	check(u.Now.Add(time.Second))
	parent.CreatedAt = u.Now.Add(-1369*time.Hour - 47*time.Minute - 23*time.Second)
	check(u.Now.Add(37 * time.Second))
	p.picker = &Picker{}
	check(time.Time{})
	p.picker = nil
	p.view = "Time"
	check(time.Time{})
	p.view = "Overview"
	parent.Finish = &viewer.Finish{RecordedAt: u.Now}
	check(time.Time{})
	parent.Finish = nil
	parent.Elapsed.Known = false
	check(time.Time{})
	u.analysis = nil
	parent.Elapsed.Known = true
	u.Viewer.Rows = []viewer.Row{*parent}
	check(time.Time{})
}
