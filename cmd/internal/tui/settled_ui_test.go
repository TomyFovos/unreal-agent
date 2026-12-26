package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestStopPickerTracksOnlyLiveBranches(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.Viewer.Rows = []viewer.Row{
		{ID: s.ID, Runtime: viewer.RuntimeRunning},
		{ID: "a", ParentID: s.ID, ParentOperationStatus: operation.StatusReady},
		{ID: "b", ParentID: s.ID, ParentOperationStatus: operation.StatusAwaiting},
		{ID: "c", ParentID: "b", ParentOperationStatus: operation.StatusReady},
		{ID: "old", ParentID: s.ID, ParentOperationStatus: operation.StatusCompleted},
		{ID: "orphan", ParentID: "old", ParentOperationStatus: operation.StatusReady},
	}
	p := stopPicker(s, u)
	if !slices.Equal(p.Commands, []string{"/stop main", "/stop sub", "/stop main+sub", "/stop session"}) || p.Selection != 0 || !strings.Contains(p.Options[1], "対象2人・配下1人") {
		t.Fatal(p)
	}
	p.Selection = 2
	u.Picker = p
	u.Viewer.Rows[2].ParentOperationStatus = operation.StatusCanceled
	if view := frameText(RenderFrame(s, u, 120, 30)); !strings.Contains(view, "対象1人") || strings.Contains(view, "配下1人") || p.Selection != 2 {
		t.Fatal(view)
	}
	s.Connected = false
	if view := frameText(RenderFrame(s, u, 120, 30)); !strings.Contains(view, "対象人数は未確認") || strings.Contains(view, "対象0人") {
		t.Fatal(view)
	}
}

func TestOneDisplayNameAcrossRoutesAndRevisions(t *testing.T) {
	const a = "accounts/fireworks/models/deepseek-v4p1-flash-1214"
	const b = "deepseek/deepseek-v4.1-flash-1214"
	const other = "deepseek-v4.1-flash-1213"
	d := displayState{config: displayConfig{ModelNames: map[string]string{a: "旧名", other: "別版"}, RouteMarks: map[string]string{"go": "[Go]", "fw": "[FW]"}}}
	e := displayDialog{page: "names", state: &d, providers: []modelcatalog.Provider{{ID: "fw", Name: "Fireworks", Catalog: modelcatalog.Catalog{Models: []modelcatalog.Model{{ID: a}}}}, {ID: "go", Name: "OpenCode Go", Catalog: modelcatalog.Catalog{Models: []modelcatalog.Model{{ID: b}, {ID: other}}}}}}
	if targets := e.targets(); len(targets) != 2 || len(targets[0].providers) != 2 || d.name(b) != "旧名" {
		t.Fatal(targets, d)
	}
	if _, err := d.setModelName("", b, "DS"); err != nil {
		t.Fatal(err)
	}
	if d.name(a) != "DS" || d.name(other) != "別版" || len(d.config.ModelNames) != 2 {
		t.Fatal(d)
	}
	s, u := idleSnapshot(), plainUI()
	u.displayNames, u.displayRouteMarks = d.config.ModelNames, d.config.RouteMarks
	s.Selection = &sessionstore.RuntimeSelection{Model: a, Provider: "fw", Fast: true, Effort: "high"}
	for _, route := range []string{"fw", "go"} {
		s.Selection.Provider = route
		if route == "go" {
			s.Selection.Model = b
		}
		before := *s.Selection
		h := header(s, u, makeLayout(120, 24)).plain()
		if !strings.Contains(h, d.routeMark(route)+"DS") || !strings.Contains(h, "high↑") || before.Model != s.Selection.Model || before.Provider != s.Selection.Provider {
			t.Fatal(h)
		}
	}
	if _, err := d.setModelName("", a, ""); err != nil || d.name(a) != "" || d.name(b) != "" || d.name(other) != "別版" {
		t.Fatal(err, d)
	}
}

func TestDisplayListPartialFailureAndNonBlockingSelection(t *testing.T) {
	r := startDisplay(t, Config{ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) {
		return []modelcatalog.Provider{{ID: "working", Name: "A", Availability: "available"}, {ID: "offline", Name: "B", Availability: "available"}}, nil
	}, ProviderCatalog: func(_ context.Context, id string, _ bool) (modelcatalog.Catalog, error) {
		if id == "offline" {
			return modelcatalog.Catalog{}, errors.New("private message")
		}
		return modelcatalog.Catalog{Models: []modelcatalog.Model{{ID: "live"}}}, nil
	}}, Snapshot{})
	r.press("enter")
	for range 3 {
		select {
		case up := <-r.read:
			r.accept(up)
		case <-time.After(5 * time.Second):
			t.Fatal("catalog canceled")
		}
	}
	if len(r.choices) != 1 || r.choices[0].id != "live" || !strings.Contains(r.message, "一部") || strings.Contains(r.message, "private") {
		t.Fatal(r.picker)
	}
	r.press("enter")
	r.paste("現行")
	r.press("enter")
	if r.state.name("live") != "現行" || r.message != "保存できなかったため、今回だけ反映しました。" {
		t.Fatal(r.message)
	}
}

func TestExportPickerBackAndUnavailableCatalog(t *testing.T) {
	for _, choices := range [][]ResponseChoice{nil, {{TurnNumber: 1}}} {
		p := responseExportPicker(choices)
		if !strings.HasPrefix(p.actions(), "Esc 戻る") || p.back == nil || p.back.Commands[p.back.Selection] != "/export pick" {
			t.Fatal(p)
		}
	}
	d := newDisplayDialog(t.Context(), Config{}, &displayState{}, Snapshot{}, nil)
	defer d.cancel()
	d.show("names", 0)
	d.accept(displayUpdate{err: errors.New("unavailable")})
	if d.message == "" || strings.Contains(d.picker.Hint, "/login") {
		t.Fatal(d.picker)
	}
}
func TestPickerActiveValueDoesNotMoveWithCursor(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.Picker = viewPicker(ViewChat, 120)
	u.Picker.move(1)
	view := frameText(RenderFrame(s, u, 120, 24))
	if !strings.Contains(view, "Chat … 使用中") || strings.Contains(view, "Orchestration … 使用中") || strings.Count(view, "使用中") != 1 {
		t.Fatal(view)
	}
	p := newLogin(directoryExample())
	p.choose(addCompatible)
	for _, stage := range []loginStage{loginURL, loginName, loginKey} {
		p.show(stage)
		u.Picker = p.picker
		view = frameText(RenderFrame(s, u, 120, 24))
		if !strings.Contains(view, advanceKeys) || strings.Count(view, "Enter") != 1 || strings.Contains(view, "取得中") {
			t.Fatal(view)
		}
	}
	p.newProfile = false
	p.show(loginKey)
	if p.picker.actions() != confirmKeys {
		t.Fatal(p.picker)
	}
	p.models.cancel = func() {}
	p.catalogHint()
	if p.picker.actions() != "Esc 中止" || strings.Contains(p.picker.Hint, "Enter") {
		t.Fatal(p.picker)
	}
}
