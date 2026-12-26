package tui

import (
	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"strings"
	"testing"
	"time"
)

func TestAnalysisKeepsCauseCountsAndMovesBreakdownsToDetails(t *testing.T) {
	r := analysisFixture()
	r.Tree = &analysis.TreeReport{Work: &analysis.WorkLinks{Attempts: []analysis.WorkAttempt{{Work: "w", Attempt: "a", Outcome: "failed"}}}}
	d := r.Dashboard
	d.Tools[0].Target = "same"
	d.Tools[1].Target = "same"
	view := func(name string, detail bool) string {
		var lines []string
		for _, row := range analysisRows(r, analysisTarget{view: name, ja: true, width: 120, options: analysisOptions{detail: detail}}, Theme{Plain: true}) {
			lines = append(lines, row.plain())
		}
		return strings.Join(lines, "\n")
	}
	usage := view("Usage", false)
	if !strings.Contains(usage, "U：キャッシュを使わなかった入力") || !strings.Contains(usage, "W：キャッシュに書き込んだ入力") || strings.Contains(usage, "N：") {
		t.Fatal(usage)
	}
	if turns := view("Turns", false); !strings.Contains(turns, "U：その他の入力（書き込みを含む）") || !strings.Contains(turns, "  U 9.4k") {
		t.Fatal(turns)
	}
	ctx := view("Context", false)
	if !strings.Contains(ctx, "キャッシュ読取率　再構築後の初回とそれ以外") {
		t.Fatal(ctx)
	}
	if !strings.Contains(ctx, "しきい値到達  2回（全2回）") || strings.Contains(ctx, "mid_turn") {
		t.Fatal(ctx)
	}
	if got := view("Agents", false); !strings.Contains(got, "失敗") || strings.Contains(got, "failed") || strings.Contains(got, "子ごとの消費") || !strings.Contains(view("Agents", true), "子ごとの消費") {
		t.Fatal(got)
	}
	if got := view("Tools", false); !strings.Contains(got, "同じ引数") || strings.Contains(got, "失敗率") || !strings.Contains(view("Tools", true), "失敗率") {
		t.Fatal(got)
	}
}
func TestAnalysisBundleSelectionRequiresPreview(t *testing.T) {
	p := &analysisScreen{view: "Agents", ja: true, report: &analysis.Report{At: time.Unix(1950000000, 0), Tree: &analysis.TreeReport{Work: &analysis.WorkLinks{Attempts: []analysis.WorkAttempt{{Work: "w"}, {Work: "other"}}}}}}
	key := func(name string) string {
		format, closed := p.key(Key{Name: name}, Frame{})
		if closed {
			t.Fatal(name)
		}
		return format
	}
	p.key(Key{Text: "]"}, Frame{})
	key("escape")
	p.picker = analyzePicker("Export")
	key("enter")
	for range 4 {
		key("down")
	}
	if key("enter") != "" || p.picker.Kind != "bundle-scope" {
		t.Fatal("missing scope choice")
	}
	if key("enter") != "" || p.picker.Kind != "bundle-confirm" || p.bundle.confirmed.ID != "other" {
		t.Fatal("lost job selection")
	}
	text := strings.Join(RenderFrame(Snapshot{}, UIState{analysis: p, Theme: Theme{Plain: true}}, 110, 20).Lines, "\n")
	if !strings.Contains(text, "パス") || strings.Count(text, "Esc") != 1 || strings.Count(text, "Enter") != 1 {
		t.Fatal(text)
	}
	key("escape")
	key("escape")
	if p.picker.Kind != "export" {
		t.Fatal("Esc did not return to format list")
	}
	key("enter")
	key("enter")
	if key("enter") != "Bundle" {
		t.Fatal("failed to request confirmed bundle")
	}
}
func TestAnalysisSlotsUseConfiguredLimitsAndLiveParents(t *testing.T) {
	s := &sessionstore.RuntimeSelection{Provider: "sample", Model: "m"}
	got := liveSlots(Snapshot{ID: "root", Connected: true}, []viewer.Row{
		{ID: "root"},
		{ID: "lead", ParentID: "root", ParentOperationStatus: operation.StatusAwaiting, Label: "Team"},
		{ID: "w", ParentID: "lead", ParentOperationStatus: operation.StatusReady, PurposeID: "worker", PurposeMaxPerParent: 3, PurposeMaxActive: 12, Selection: s},
		{ID: "q", ParentID: "lead", ParentOperationStatus: operation.StatusAwaiting, PurposeID: "worker", PurposeMaxPerParent: 3, PurposeMaxActive: 12, Launch: viewer.Queued, Selection: s},
		{ID: "ended", ParentID: "lead", ParentOperationStatus: operation.StatusCompleted, Runtime: viewer.RuntimeRunning, PurposeID: "worker", PurposeMaxPerParent: 3, PurposeMaxActive: 12, Selection: s},
	})
	if len(got) != 2 || got[1].Active != 1 || got[1].Queued != 1 || got[1].PerParent != 3 || got[1].Max != 12 || !strings.Contains(got[1].Parent, "Team") {
		t.Fatal(got)
	}
}
func TestAnalysisTurnsSwitchSortWithKnownFirstRequest(t *testing.T) {
	r := analysisFixture()
	r.Dashboard.TurnInfo = []analysis.TurnInfo{{Number: 1, FirstInput: new(int64(900)), FirstRead: new(int64(0)), Calls: 2, Rebuilt: true}}
	r.Turns[1].Usage.Output = 500000
	chronology := analysisText(r, "Turns", 110, false)
	if !strings.Contains(chronology, "First input 900  R 0  U 900") || strings.Index(chronology, "#1 ") > strings.Index(chronology, "#2 ") {
		t.Fatal(chronology)
	}
	sorted := analysisOptionText(r, "Turns", 110, false, analysisOptions{sort: 3})
	if strings.Index(sorted, "#1 ") < strings.Index(sorted, "#2 ") {
		t.Fatal(sorted)
	}
}
func TestAnalysisDoesNotRecoverUnrelatedWork(t *testing.T) {
	r := analysisFixture()
	r.Tree = &analysis.TreeReport{Work: &analysis.WorkLinks{Attempts: []analysis.WorkAttempt{{Work: "wrong", Attempt: "a", Outcome: "failed"}, {Work: "other", Attempt: "b", Outcome: "completed", Check: "passed"}}}}
	got := analysisText(r, "Errors", 110, false)
	if !strings.Contains(got, "Unresolved") || strings.Contains(got, "Verified recovery") {
		t.Fatal(got)
	}
}

func TestAnalysisOverviewMatchesSplitTeamCounts(t *testing.T) {
	s, u := teamScene()
	slots := liveSlots(s, u.Viewer.Rows)
	d := &analysis.Dashboard{Slots: slots}
	got := analysisOptionText(analysis.Report{Dashboard: d}, "Overview", 120, false, analysisOptions{})
	if strings.Count(got, "3/3  shared 12/12") != 4 || !strings.Contains(got, "shared 4/4") || strings.Count(got, "[route] worker/max ×3") != 4 {
		t.Fatal(got)
	}
	u.Viewer.Rows[1].Runtime = viewer.RuntimeStopped
	got = analysisOptionText(analysis.Report{Dashboard: &analysis.Dashboard{Slots: liveSlots(s, u.Viewer.Rows)}}, "Overview", 120, false, analysisOptions{})
	if strings.Count(got, "3/3  shared 9/12") != 3 {
		t.Fatal(got)
	}
	s.Connected = false
	for _, v := range liveSlots(s, u.Viewer.Rows) {
		if v.Active != 0 || v.Queued != 0 || !v.Unknown {
			t.Fatal("disconnected observation consumed capacity", v)
		}
	}
}
