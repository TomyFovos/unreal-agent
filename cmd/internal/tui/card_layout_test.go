package tui

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func teamScene() (Snapshot, UIState) {
	s, u := orchestrationFixture()
	u.Theme = Theme{Plain: true}
	u.Viewer.Rows = u.Viewer.Rows[:1]
	u.displayNames = map[string]string{"worker": "ds4.1", "lead": "Terra"}
	u.displayRouteMarks = map[string]string{"route": "[Demo]"}
	for i := 0; i < 4; i++ {
		lead := session.ID(fmt.Sprintf("internal-lead-%d", i))
		u.Viewer.Rows = append(u.Viewer.Rows, viewer.Row{ID: lead, ParentID: s.ID, CreatedAt: u.Now.Add(time.Duration(i) * time.Minute), Label: "実装統括", Layer: "lead", PurposeID: "lead", PurposeMaxActive: 4, Depth: 1, ParentOperationStatus: operation.StatusAwaiting, Selection: &sessionstore.RuntimeSelection{Model: "lead"}})
		for j := 0; j < 3; j++ {
			child := session.ID(fmt.Sprintf("internal-child-%d-%d", i, j))
			r := viewer.Row{ID: child, ParentID: lead, Label: "測定結果整合検証", Layer: "worker", PurposeID: "work", PurposeMaxActive: 12, PurposeMaxPerParent: 3, Depth: 2,
				ParentOperationStatus: operation.StatusReady, Generation: "g", Selection: &sessionstore.RuntimeSelection{Model: "worker", Provider: "route", Effort: "max", ContextWindow: 128000},
				OutputTPS: 123, OutputTPSKnown: true, LastUsage: viewer.Usage{Known: true, Input: 28000}, Usage: viewer.Usage{Known: true, Input: 100, CachedInput: 100}, RecentActivity: []time.Time{u.Now}}
			if j == 1 {
				r.ParentApprovalPending = true
				r.Usage.CachedInput = 0
			}
			if j == 2 {
				r.OutputTPS, r.OutputTPSKnown = 0, false
				r.Usage = viewer.Usage{}
			}
			u.Viewer.Rows = append(u.Viewer.Rows, r)
		}
	}
	return s, u
}

func findTeamHit(t *testing.T, f Frame, id session.ID, fold bool) cardHit {
	t.Helper()
	for _, h := range f.hits {
		if h.id == id && h.fold == fold {
			return h
		}
	}
	t.Fatalf("card %s fold=%v not reachable\n%s", id, fold, frameText(f))
	return cardHit{}
}
func cardClick(hit cardHit) Key { return Key{Name: "workclick", MouseX: hit.x + 1, MouseY: hit.y + 1} }

func TestCardLayoutApprovedTeams(t *testing.T) {
	for _, v := range []ViewMode{ViewSplit, ViewOrchestration} {
		for _, size := range [][2]int{{120, 24}, {160, 40}} {
			s, u := teamScene()
			u.View = v
			f := RenderFrame(s, u, size[0], size[1])
			out := frameText(f)
			for _, want := range []string{"メイン", "実装統括", "測定結果整合検証", "4/4", "12/12", "3/3", "[Demo]ds4.1", "100.0%", "0.0%", "123"} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q %v at %v\n%s", want, v, size, out)
					break
				}
			}
			if strings.Contains(out, "[A]") || strings.Contains(out, "internal-child") || strings.Contains(out, "◆") {
				t.Errorf("private marker in %q", out)
			}
			for _, row := range f.Lines {
				if uniseg.StringWidth(row) >= size[0] {
					t.Errorf("overflow %q", row)
				}
			}
			lead := findTeamHit(t, f, "internal-lead-0", false)
			child := findTeamHit(t, f, "internal-child-0-0", false)
			if v == ViewSplit {
				if lead.x+2 != child.x || child.h != 1 || lead.h != size[1]/20 {
					t.Fatalf("split team layout lead=%+v worker=%+v", lead, child)
				}
			} else {
				if lead.x+3 != child.x || child.h != 3 || !strings.Contains(out, "├─") {
					t.Fatalf("board lost hierarchy\n%s", out)
				}
				other := findTeamHit(t, f, "internal-lead-3", false)
				if other.x <= lead.x || other.y != lead.y {
					t.Fatal("teams need separate columns")
				}
			}
			var reader cardReader
			toggle := findTeamHit(t, f, lead.id, true)
			if !reader.key(context.Background(), Config{}, &u, f, cardClick(toggle)) || u.selected != "" {
				t.Fatal("fold opened detail")
			}
			hidden := RenderFrame(s, u, size[0], size[1])
			if !strings.Contains(hidden.Lines[lead.y], "＋") || !strings.Contains(frameText(hidden), "?") {
				t.Fatal("folded approval hidden", frameText(hidden))
			}
			for _, h := range hidden.hits {
				if h.id == child.id {
					t.Fatal("folded card clickable")
				}
			}
		}
	}
}

func TestCardDetailModalOwnsFocusAndRestoresDraft(t *testing.T) {
	s, u := teamScene()
	u.View = ViewSplit
	u.Input = "未送信"
	u.Cursor = len(u.Input)
	var r cardReader
	ctx := context.Background()
	f := RenderFrame(s, u, 120, 24)
	child := findTeamHit(t, f, "internal-child-0-0", false)
	if !r.key(ctx, Config{}, &u, f, cardClick(child)) || u.selected != child.id {
		t.Fatal("not selected")
	}
	u.request = "依頼内容\n" + strings.Repeat("並列負荷試験。", 130)
	detail := RenderFrame(s, u, 120, 24)
	if !detail.HideCursor || detail.overlay.w != 60 || detail.detailMax <= 0 || !strings.Contains(frameText(detail), "依頼内容") {
		t.Fatalf("detail missing\n%s", frameText(detail))
	}
	for _, k := range []Key{{Name: "enter"}, {Name: "review"}, {Text: "事故", Paste: true}, {Name: "pagedown"}} {
		if !r.key(ctx, Config{}, &u, detail, k) || u.Input != "未送信" || u.selected != child.id {
			t.Fatal("overlay leaked key", k)
		}
	}
	u.detailOffset = detail.detailMax
	end := frameText(RenderFrame(s, u, 120, 24))
	for _, want := range []string{"28k / 128k", "直近の生成速度", "123 t/s", "累計キャッシュヒット", "100.0%", "直近10分", "Esc"} {
		if !strings.Contains(end, want) {
			t.Fatal("detail missing", want, end)
		}
	}
	if !r.key(ctx, Config{}, &u, detail, Key{Name: "workclick", MouseX: 1, MouseY: 1}) || u.selected != "" || u.Input != "未送信" {
		t.Fatal("outside click did not just close")
	}
}

func TestCardLayoutSplitScrollAnchorsAndDeepBranches(t *testing.T) {
	s, u := teamScene()
	u.View = ViewSplit
	u.OrchestrationScroll = 4
	f := RenderFrame(s, u, 120, 13)
	if f.OrchestrationOffset == 0 || f.first.id == "" || !strings.Contains(frameText(f), "↓") {
		t.Fatal("rail does not scroll", frameText(f))
	}
	u.anchor = f.first
	u.Viewer.Rows[2].ParentOperationStatus = operation.StatusCompleted
	next := RenderFrame(s, u, 120, 13)
	if next.first.id != f.first.id || next.OrchestrationOffset != f.OrchestrationOffset-1 {
		t.Fatalf("lost anchor: %+v %+v", f.first, next.first)
	}
	for i := 2; i < len(u.Viewer.Rows); i++ {
		u.Viewer.Rows[i].ParentID = u.Viewer.Rows[i-1].ID
		u.Viewer.Rows[i].Depth = i
	}
	for _, n := range []int{20, 42, 80, 119, 120, 160} {
		u.View = ViewOrchestration
		short := RenderFrame(s, u, n, 12)
		for _, row := range short.Lines {
			if uniseg.StringWidth(row) >= n {
				t.Fatalf("overwide at %d: %s", n, row)
			}
		}
	}
}

type cardSource func(context.Context, session.ID, operation.ID) (operation.Operation, error)

func (get cardSource) Operation(ctx context.Context, parent session.ID, handle operation.ID) (operation.Operation, error) {
	return get(ctx, parent, handle)
}

func TestCardDetailFetchesOnlySelectedRequest(t *testing.T) {
	spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "start", ParentID: "lead", Template: "worker", Text: "元の指示\n集計結果を確認", Configuration: &subagent.Template{Workspace: t.TempDir(), Runtime: jsontext.Value("{}")}})
	if err != nil {
		t.Fatal(err)
	}
	op := operation.Operation{ID: "start", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusAwaiting}
	id := subagent.ChildID("lead", op.ID)
	u := plainUI()
	u.Viewer.Rows = []viewer.Row{{ID: id, ParentID: "lead", ParentOperationID: op.ID}, {ID: "other", ParentID: "lead", ParentOperationID: op.ID}}
	c := Config{ID: "main", CardReader: cardSource(func(_ context.Context, parent session.ID, handle operation.ID) (operation.Operation, error) {
		if parent != "lead" || handle != op.ID {
			t.Error("incorrect parent or original operation")
		}
		return op, nil
	})}
	var r cardReader
	defer r.close(&u)
	r.open(t.Context(), c, &u, id)
	if text := <-r.result; text != "元の指示\n集計結果を確認" {
		t.Fatalf("lost or changed original request %q", text)
	}
	r.open(t.Context(), c, &u, "other")
	if text := <-r.result; text != "" {
		t.Fatalf("crossed child identity %q", text)
	}
	r.close(&u)
	if u.request != "" || r.result != nil || u.selected != "" {
		t.Fatal("retained a request after close")
	}
}

func TestChatChildAlertsExcludeStoppingAndStaleRows(t *testing.T) {
	s, u := idleSnapshot(), childUI(3)
	u.Viewer.Rows[1].ParentOperationStatus = operation.StatusCanceling
	u.Viewer.Rows[2].ParentApprovalPending = true
	u.Viewer.Rows[3].Failure = "private-error"
	u.Viewer.Rows[3].ParentOperationStatus = operation.StatusReady
	rendered := frameText(RenderFrame(s, u, 140, 24))
	for _, want := range []string{"親の承認待ち", "エラー", "停止処理中"} {
		if strings.Count(rendered, want) != 1 {
			t.Fatalf("missing or duplicated %s in %s", want, rendered)
		}
	}
	if strings.Contains(rendered, "private-error") || strings.Contains(rendered, "作業中 3") {
		t.Fatal(rendered)
	}
}

func TestCardChatApprovalSummaryDoesNotRepeatIDs(t *testing.T) {
	s, u := teamScene()
	u.View = ViewChat
	out := frameText(RenderFrame(s, u, 120, 24))
	if !strings.Contains(out, "子  親の承認待ち 4  作業中 12") || strings.Contains(out, "[A]") || strings.Contains(out, "[P]") {
		t.Fatal(out)
	}
	s = idleSnapshot()
	s.ID = u.Viewer.Rows[0].ID
	out = frameText(RenderFrame(s, u, 120, 24))
	if !strings.Contains(out, "裏で作業中 子12") || !strings.Contains(out, "子  親の承認待ち 4") || strings.Contains(out, "[A]") || strings.Contains(out, "[P]") || strings.Count(out, "作業中") != 1 {
		t.Fatal(out)
	}
}

func TestCardModelStableAcrossMetrics(t *testing.T) {
	for _, v := range []ViewMode{ViewSplit, ViewOrchestration} {
		for _, width := range []int{120, 160} {
			s, u := teamScene()
			u.View = v
			sample := func() string {
				f := RenderFrame(s, u, width, 24)
				h := findTeamHit(t, f, "internal-child-0-0", false)
				y := h.y
				if v == ViewOrchestration {
					y++
				}
				model := f.Lines[y]
				at := strings.Index(model, "[Demo]")
				if at < 0 {
					t.Fatalf("missing provider %s", model)
				}
				return strings.Fields(model[at:])[0]
			}
			want := sample()
			r := &u.Viewer.Rows[2]
			r.OutputTPS, r.OutputTPSKnown, r.Usage = 0, false, viewer.Usage{}
			if got := sample(); got != want {
				t.Fatalf("model changed after losing the sample %s vs %s", got, want)
			}
			r.OutputTPS, r.OutputTPSKnown, r.Usage = 1, true, viewer.Usage{Known: true, Input: 100}
			if got := sample(); got != want {
				t.Fatalf("model changed after lower speed %s vs %s", got, want)
			}
		}
	}
}

func TestCardFoldedLiveFailureTakesPriorityWithoutLeakingText(t *testing.T) {
	for _, v := range []ViewMode{ViewSplit, ViewOrchestration} {
		s, u := teamScene()
		u.View = v
		u.Viewer.Rows[4].Failure = "private failure"
		u.folded = map[session.ID]bool{"internal-lead-0": true}
		f := RenderFrame(s, u, 120, 24)
		lead := findTeamHit(t, f, "internal-lead-0", false)
		delta := 0
		if v == ViewOrchestration {
			delta = 3
		}
		if !strings.Contains(f.Lines[lead.y+delta], "!") || strings.Contains(frameText(f), "private failure") || !strings.Contains(frameText(f), "12/12") {
			t.Fatal(frameText(f))
		}
	}
}

func TestCardCapacityDisplayByScope(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		shared, parent       int
		wantTeam, wantParent string
	}{
		{"both", 12, 3, "12/12", "3/3"},
		{"shared only", 12, 0, "12/12", "3人"},
		{"parent only", 0, 3, "12人", "3/3"},
		{"neither", 0, 0, "12人", "3人"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, u := teamScene()
			for i := range u.Viewer.Rows {
				r := &u.Viewer.Rows[i]
				if r.Layer == "lead" {
					r.PurposeMaxActive = 0
				} else if r.Layer == "worker" {
					r.PurposeMaxActive = tc.shared
					r.PurposeMaxPerParent = tc.parent
				}
			}
			for _, mode := range []ViewMode{ViewSplit, ViewOrchestration} {
				u.View = mode
				f := RenderFrame(s, u, 120, 24)
				text := frameText(f)
				head := findTeamHit(t, f, "internal-lead-0", false)
				if !strings.Contains(text, "統括 4人   作業者 "+tc.wantTeam) || !strings.Contains(f.Lines[head.y], tc.wantParent) || strings.Contains(text, "/—") {
					t.Fatalf("%v team or parent count incorrect\n%s", mode, text)
				}
			}
		})
	}
}

func TestCardCapacityMixedLaunchRecords(t *testing.T) {
	var a cardCapacity
	active := workCard{state: stateWorking}
	worker := viewer.Row{PurposeID: "work", PurposeMaxActive: 12}
	a.add(worker, active, false)
	a.add(worker, workCard{state: stateQueued}, false)
	a.add(viewer.Row{PurposeID: "qa", PurposeMaxActive: 2}, active, false)
	if got := a.text(); got != "2/14" {
		t.Fatal("distinct purposes counted incorrectly", got)
	}
	for _, r := range []viewer.Row{{}, {PurposeID: "work", PurposeMaxActive: 24}, {PurposeID: "qa"}, {PurposeMaxActive: 4}} {
		var mixed cardCapacity
		mixed.add(worker, active, false)
		mixed.add(r, active, false)
		if got := mixed.text(); got != "2人" {
			t.Fatalf("misleading limit %q for mixed record %+v", got, r)
		}
	}
}

func TestCardDetailContextUsesKnownWindowOnly(t *testing.T) {
	s, u := teamScene()
	u.View = ViewSplit
	r := &u.Viewer.Rows[2]
	u.selected = r.ID
	r.Selection.ContextWindow = 0
	check := func(want string) {
		t.Helper()
		f := RenderFrame(s, u, 120, 24)
		got := strings.Join(strings.Fields(frameText(f)), " ")
		if !strings.Contains(got, "コンテキスト "+want) || strings.Contains(got, want+" / —") {
			t.Fatal(want, got)
		}
	}
	check("28k")
	r.LastContext = viewer.CallContext{Known: true, Input: 46000, Window: 160000}
	r.Selection.ContextWindow = 128000
	check("46k / 160k")
	r.LastContext = viewer.CallContext{Known: true, Input: 0}
	check("0 / 128k")
	u.selected = s.ID
	s.Selection = &sessionstore.RuntimeSelection{Model: "main"}
	s.LastGeneration = &llm.GenerationStatistics{Model: "main", ContextKnown: true, ContextTokens: 15000}
	check("15k")
	s.LastGeneration.ContextWindow = 200000
	check("15k / 200k")
}

func TestCardSpeedStaysVisibleWithOrWithoutVerifiedMeter(t *testing.T) {
	for _, view := range []ViewMode{ViewSplit, ViewOrchestration} {
		for _, theme := range []Theme{{}, {Plain: true}, {ASCII: true}} {
			s, u := teamScene()
			u.View, u.Theme = view, theme
			f := RenderFrame(s, u, 120, 24)
			child := findTeamHit(t, f, "internal-child-0-0", false)
			rows := strings.Join(f.Lines[child.y:child.y+child.h], "\n")
			want := "123t/s"
			if singleCellMeter && !theme.ASCII && !theme.Plain {
				want = "\uec4a123"
			}
			if !strings.Contains(strings.ReplaceAll(rows, " ", ""), want) || !strings.Contains(rows, "100.0%") {
				t.Fatalf("%v child speed or cache missing: %q, want %q", view, rows, want)
			}
			u.selected = child.id
			if detail := frameText(RenderFrame(s, u, 120, 24)); !strings.Contains(detail, "123 t/s") {
				t.Fatalf("detail missing speed unit: %s", detail)
			}
		}
	}
}

func TestCardRootShowsWorkingMarkOnceAndPreservesOtherStates(t *testing.T) {
	for _, split := range []bool{true, false} {
		for _, theme := range []Theme{{}, {ASCII: true}} {
			main := workCard{main: true, state: stateWorking, now: "作業中"}
			row := func() string { return rootCardRows(main, 85, theme, split)[0].plain() }
			if got := row(); !strings.Contains(got, theme.symbol("▶", ">")) || strings.Contains(got, "作業中") {
				t.Errorf("generic working label duplicated or missing mark: %q", got)
			}
			main.short = "表示検証"
			if got := row(); !strings.Contains(got, main.short) {
				t.Errorf("main assignment missing: %q", got)
			}
			main.short, main.state = "", stateApproval
			if got := row(); !strings.Contains(got, "承認待ち") {
				t.Errorf("approval hidden: %q", got)
			}
		}
	}
}

func TestCardUnknownRatesBlankAndMeasuredZeroStable(t *testing.T) {
	const speed = "0 t/s"
	for _, theme := range []Theme{{Plain: true}, {ASCII: true}} {
		for _, mode := range []string{"root", "split-root", "lead", "worker", "board-lead", "board-worker"} {
			t.Run(mode, func(t *testing.T) {
				c := workCard{state: stateWorking}
				row := func() string {
					switch mode {
					case "root", "split-root":
						c.main = true
						return rootCardRows(c, 72, theme, mode == "split-root")[0].plain()
					case "lead", "worker":
						c.lead = mode == "lead"
						c.face = splitWorker
						if c.lead {
							c.face = splitLeadTall
						}
						return compactCardRows(c, 54, theme)[0].plain()
					default:
						c.lead = mode == "board-lead"
						c.face = boardWorker
						if c.lead {
							c.face = boardLead
						}
						return compactCardRows(c, 38, theme)[1].plain()
					}
				}
				if got := row(); strings.TrimSpace(got[len(got)-15:]) != "" {
					t.Fatalf("unknown metrics must be blank: %q", got)
				}
				c.speed = "0"
				blank := row()
				if !strings.HasSuffix(strings.TrimRight(blank, " "), speed) {
					t.Fatalf("missing measured zero or placeholder after speed: %q", blank)
				}
				for _, hit := range []string{"0.0%", "91.6%", "100.0%"} {
					c.hit = hit
					if got := row(); !strings.HasSuffix(strings.TrimRight(got, " "), hit) || strings.Index(got, speed) != strings.Index(blank, speed) {
						t.Fatalf("sample shifted speed: %q -> %q", blank, got)
					}
				}
			})
		}
	}
	s, u := teamScene()
	r := u.Viewer.Rows[2]
	r.OutputTPS, r.OutputTPSKnown, r.Usage = 0, true, viewer.Usage{Known: true, Input: 100}
	c := workCard{cardFace: childFace(s, r)}
	if v, h := c.rates(); v != speed || h != "0.0%" {
		t.Fatalf("measured zero lost in detail: speed=%q hit=%q", v, h)
	}
	r.OutputTPSKnown, r.Usage = false, viewer.Usage{}
	c.cardFace = childFace(s, r)
	if v, h := c.rates(); v != "" || h != "" {
		t.Fatalf("unknown detail rates: speed=%q hit=%q", v, h)
	}
}

func TestCardLeadOverviewUsesTaskAndPreservesDetail(t *testing.T) {
	s, u := teamScene()
	u.View = ViewSplit
	r := &u.Viewer.Rows[1]
	r.Generation = "observed"
	r.Label = "移行作業の取りまとめ"
	r.Operations = []viewer.OperationRow{
		{ID: "older", Tool: "SubagentStart", Target: "以前の作業", Status: operation.StatusReady, Sequence: 1},
		{ID: "latest", Tool: "SubagentStart", Target: "XY-7b Project checkpoint", Status: operation.StatusAwaiting, Sequence: 2},
		{ID: "ended", Tool: "SubagentStart", Target: "終了済み", Status: operation.StatusCompleted, Sequence: 3},
	}
	overview := func() string {
		f := RenderFrame(s, u, 160, 40)
		head := findTeamHit(t, f, r.ID, false)
		if head.h != 2 {
			t.Fatalf("need tall lead: %+v", head)
		}
		return f.Lines[head.y+1]
	}
	if got := overview(); !strings.Contains(got, "Project checkpoint") || strings.Contains(got, "XY-7b") || strings.Contains(got, "SubagentStart") || strings.Contains(got, "子が作業中") {
		t.Fatalf("lead note did not prioritize the task: %q", got)
	}
	lead := BuildOrchestration(s, u.Viewer, u.Now, 128).cards[1]
	if got := lead.note(u.Theme, 80); !strings.Contains(got, "SubagentStart XY-7b Project checkpoint") {
		t.Fatalf("detail lost original target: %q", got)
	}
	for target, want := range map[string]string{
		"UI-UX XY-2b Go移行": "UI-UX Go移行",
		"ZZ-1a Go移行":       "Go移行",
		"XY-7b":            r.Label,
		"":                 r.Label,
		"UTF-8 の確認":        "UTF-8 の確認",
		"SHA-256 検証":       "SHA-256 検証",
		"証跡 XY-7b 確認":      "証跡 XY-7b 確認",
	} {
		r.Operations[1].Target = target
		c := BuildOrchestration(s, u.Viewer, u.Now, 128).cards[1]
		if got := c.listNote(u.Theme, 80); got != want {
			t.Errorf("target %q = %q, want %q", target, got, want)
		}
	}
	r.Operations = nil
	for _, activity := range []string{"tool: read", "tool: claude_code", "SubagentStart hidden"} {
		r.Activity, r.ActivityIsModel = activity, activity == "SubagentStart hidden"
		c := BuildOrchestration(s, u.Viewer, u.Now, 128).cards[1]
		if got := c.listNote(u.Theme, 80); got != r.Label {
			t.Errorf("fallback for %q = %q", activity, got)
		}
	}
	r.ParentApprovalPending = true
	if got := overview(); !strings.Contains(got, "親の承認待ち") {
		t.Fatalf("approval hidden by task: %q", got)
	}
}
