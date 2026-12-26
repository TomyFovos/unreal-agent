package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func selectionRow(model, effort string) viewer.Row {
	return selectionRowProvider("", model, effort)
}

func selectionRowProvider(provider, model, effort string) viewer.Row {
	return viewer.Row{Selection: &sessionstore.RuntimeSelection{Version: 1, Provider: provider, Model: model, Effort: llm.ReasoningEffort(effort)}}
}

func TestCompatibleEffortFollowsActualSelection(t *testing.T) {
	route := "compat-" + strings.Repeat("1", 32)
	const id = "example-2026"
	u := UIState{displayNames: map[string]string{id: "short"}, displayRouteMarks: map[string]string{route: "[A]"}}
	for _, tc := range []struct{ effort, want string }{{"max", "[A]short/Max"}, {"high", "[A]short/high"}, {"", "[A]short"}} {
		r := selectionRowProvider(route, id, tc.effort)
		if got := cardModel(r, u.displayNames, u.displayRouteMarks); got != tc.want {
			t.Fatalf("card %q, want %q", got, tc.want)
		}
		c := matrixCell{choice: orchestration.Choice{Provider: route, Model: id, Effort: r.Selection.Effort}}
		want := tc.want
		if tc.effort == "" {
			want += " 既定"
		}
		if got := c.labelFor(u, 30); got != want {
			t.Fatalf("matrix %q, want %q", got, want)
		}
	}
}

func TestCardModelOldVersionMark(t *testing.T) {
	oldRow := selectionRowProvider("github-copilot", "gpt-6.2-astra", "xhigh")
	oldRow.OldModel = true
	names := map[string]string{"gpt-6.2-astra": "astra6.2"}
	marks := map[string]string{"github-copilot": "[GC]"}
	if got := cardModel(oldRow, names, marks); got != "[GC]astra6.2/xhigh 旧" {
		t.Fatalf("old card model = %q, want %q", got, "[GC]astra6.2/xhigh 旧")
	}
	plain := selectionRowProvider("github-copilot", "gpt-6.2-astra", "xhigh")
	if got := cardModel(plain, names, marks); got != "[GC]astra6.2/xhigh" {
		t.Fatalf("current card model = %q", got)
	}
	raw := selectionRowProvider("openai-codex", "gpt-6.2-astra", "xhigh")
	raw.OldModel = true
	if got := cardModel(raw); got != "gpt-6.2-astra · xhigh 旧" {
		t.Fatalf("raw old card model = %q", got)
	}
}

func TestCardModelUsesDisplayName(t *testing.T) {
	names := map[string]string{"muse-ember-1.1-free": "ember"}
	cases := []struct{ model, effort, want string }{
		{"muse-ember-1.1-free", "max", "ember/max"},
		{"muse-ember-1.1-free", "", "ember"},
		{"gpt-fixture", "max", "gpt-fixture · max"},
		{"gpt-fixture", "", "gpt-fixture"},
	}
	for _, tc := range cases {
		if got := cardModel(selectionRow(tc.model, tc.effort), names); got != tc.want {
			t.Fatalf("cardModel(%q,%q) = %q, want %q", tc.model, tc.effort, got, tc.want)
		}
	}
	// Without names the historical rendering is unchanged.
	if got := cardModel(selectionRow("muse-ember-1.1-free", "max")); got != "muse-ember-1.1-free · max" {
		t.Fatal("default card model changed:", got)
	}
	if got := cardModel(viewer.Row{}, names); got != "" {
		t.Fatal("nil selection rendered:", got)
	}
}

func TestModelVersionNoticesProjectToConversation(t *testing.T) {
	for _, kind := range []string{llm.ActivityModelVersionRewrite, llm.ActivityModelVersionOld} {
		entries := projectEntries(host.HistoryItem{Sequence: 7, Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: kind, Reason: "notice-" + kind}}}, &llm.ToolScopes{})
		if len(entries) != 1 || entries[0].Role != "host" || entries[0].Text != "notice-"+kind {
			t.Fatalf("%s entries = %+v", kind, entries)
		}
	}
}

func TestCardModelRouteMarkPrefix(t *testing.T) {
	names := map[string]string{"gpt-6.3-astra": "astra6.3"}
	marks := map[string]string{"github-copilot": "[GC]"}
	cases := []struct {
		provider, model, effort, want string
	}{
		// Mark set for the route, with and without a short model name.
		{"github-copilot", "gpt-6.3-astra", "xhigh", "[GC]astra6.3/xhigh"},
		{"github-copilot", "gpt-6.3-astra", "", "[GC]astra6.3"},
		{"github-copilot", "muse-x", "max", "[GC]muse-x · max"},
		// Same model ID on another route carries no mark.
		{"openai-codex", "gpt-6.3-astra", "xhigh", "astra6.3/xhigh"},
		{"openai-codex", "gpt-6.3-astra", "", "astra6.3"},
		{"openai-codex", "muse-x", "max", "muse-x · max"},
		// No provider at all: unchanged.
		{"", "gpt-6.3-astra", "xhigh", "astra6.3/xhigh"},
	}
	for _, tc := range cases {
		if got := cardModel(selectionRowProvider(tc.provider, tc.model, tc.effort), names, marks); got != tc.want {
			t.Fatalf("cardModel(%s,%s,%s) = %q, want %q", tc.provider, tc.model, tc.effort, got, tc.want)
		}
	}
	// A route mark alone (no names map) prefixes the raw ID rendering.
	if got := cardModel(selectionRowProvider("github-copilot", "gpt-6.3-astra", "xhigh"), nil, marks); got != "[GC]gpt-6.3-astra · xhigh" {
		t.Fatal("mark-only card model:", got)
	}
	// Without marks the historical rendering is unchanged.
	if got := cardModel(selectionRowProvider("github-copilot", "gpt-6.3-astra", "xhigh"), names); got != "astra6.3/xhigh" {
		t.Fatal("no-mark card model changed:", got)
	}
}

func TestDisplayRouteMarkValidationAndRoundTrip(t *testing.T) {
	long32 := strings.Repeat("m", 32)
	long33 := strings.Repeat("m", 33)
	if msg := displayRouteErr(long33); msg == "" {
		t.Fatal("33-rune route mark accepted")
	}
	if msg := displayRouteErr(long32); msg != "" {
		t.Fatal("32-rune route mark rejected:", msg)
	}
	if msg := displayRouteErr(""); msg == "" {
		t.Fatal("empty route mark accepted")
	}
	if msg := displayRouteErr("a\tb"); msg == "" {
		t.Fatal("control character in route mark accepted")
	}

	path := filepath.Join(t.TempDir(), "display.json")
	var d displayState
	notice, err := d.setRouteMark(path, "github-copilot", "[GC]")
	if err != nil || !strings.Contains(notice, "display route set") {
		t.Fatal(notice, err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"Version":2`) || !strings.Contains(string(raw), `"RouteMarks":{"github-copilot":"[GC]"}`) {
		t.Fatalf("v2 route save shape: %s", raw)
	}
	back := loadDisplay(path)
	if back.invalid != "" || back.config.RouteMarks["github-copilot"] != "[GC]" || back.config.Version != 2 {
		t.Fatal("v2 route round trip:", back)
	}
	if back.routeMark("github-copilot") != "[GC]" || back.routeMark("openai-codex") != "" {
		t.Fatal("routeMark lookup:", back.config.RouteMarks)
	}
	// /display lists the route marks.
	lines := strings.Join(back.lines(path, 0), "\n")
	if !strings.Contains(lines, "route github-copilot = [GC]") {
		t.Fatalf("route line missing:\n%s", lines)
	}
	// Clearing a mark persists; with no marks left and no Split fields
	// the file goes back to the historical Version 1 shape.
	if _, err := back.setRouteMark(path, "github-copilot", ""); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	if strings.Contains(string(raw), "RouteMarks") || !strings.Contains(string(raw), `"Version":1`) {
		t.Fatalf("cleared route save shape: %s", raw)
	}
	back = loadDisplay(path)
	if back.invalid != "" || len(back.config.RouteMarks) != 0 {
		t.Fatal("clear did not persist:", back)
	}
	// Memory-only route mark (no save path).
	var mem displayState
	if notice, err := mem.setRouteMark("", "github-copilot", "[GC]"); err != nil || !strings.Contains(notice, "保存先が無いので保存しません") {
		t.Fatal(notice, err)
	}
	if mem.routeMark("github-copilot") != "[GC]" {
		t.Fatal("in-memory route mark lost:", mem.config.RouteMarks)
	}
	// An invalid file on disk is never overwritten by a route change either.
	badPath := writeDisplayFile(t, `{"Version":1,"ModelNames":{},"WorkPaneColumns":201}`)
	bad := loadDisplay(badPath)
	if _, err := bad.setRouteMark(badPath, "github-copilot", "[GC]"); err == nil {
		t.Fatal("route save over invalid file accepted")
	}
}

func TestDisplayRouteMarkVersionFiles(t *testing.T) {
	long33 := strings.Repeat("m", 33)
	for _, tc := range []struct {
		name string
		body string
		bad  bool
	}{
		{"v1 historical no marks", `{"Version":1,"ModelNames":{"m":"ember"},"WorkPaneColumns":56}`, false},
		{"v1 with RouteMarks", `{"Version":1,"ModelNames":{},"RouteMarks":{"github-copilot":"[GC]"}}`, true},
		{"v2 route marks", `{"Version":2,"ModelNames":{},"RouteMarks":{"github-copilot":"[GC]","openai-codex":"[CX]"}}`, false},
		{"v2 empty mark", `{"Version":2,"ModelNames":{},"RouteMarks":{"github-copilot":""}}`, true},
		{"v2 empty provider", `{"Version":2,"ModelNames":{},"RouteMarks":{"":"[GC]"}}`, true},
		{"v2 long mark", `{"Version":2,"ModelNames":{},"RouteMarks":{"github-copilot":"` + long33 + `"}}`, true},
		{"v2 control mark", "{\"Version\":2,\"ModelNames\":{},\"RouteMarks\":{\"github-copilot\":\"[G\\nC]\"}}", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeDisplayFile(t, tc.body)
			d := loadDisplay(path)
			if (d.invalid != "") != tc.bad {
				t.Fatalf("body=%s invalid=%q want bad=%v cfg=%+v", tc.body, d.invalid, tc.bad, d.config)
			}
			if tc.bad && len(d.config.RouteMarks) != 0 {
				t.Fatalf("invalid file kept route marks: %+v", d.config)
			}
		})
	}
}

func TestDisplayLongNameTruncationAndCommandRejection(t *testing.T) {
	long := strings.Repeat("n", 32)
	c := workCard{mark: "A", title: "task", model: cardModel(selectionRow("m", "max"), map[string]string{"m": long}), state: stateWorking}
	for _, width := range []int{44, 70, 60, 100} {
		rows := workCardRows(c, width, Theme{Plain: true}, false)
		for _, row := range rows {
			if row.width() > width {
				t.Fatalf("card row width %d > %d: %s", row.width(), width, row.plain())
			}
		}
	}
	if msg := displayNameErr(strings.Repeat("n", 33)); msg == "" {
		t.Fatal("33-rune display name accepted")
	}
	if msg := displayNameErr(long); msg != "" {
		t.Fatal("32-rune display name rejected:", msg)
	}
	if msg := displayNameErr(""); msg == "" {
		t.Fatal("empty display name accepted")
	}
	if msg := displayNameErr("a\tb"); msg == "" {
		t.Fatal("control character in display name accepted")
	}
}

func splitLayout(t *testing.T, width, configured int) layout {
	t.Helper()
	s, u := orchestrationFixture()
	u.View = ViewSplit
	u.splitConfig = displayConfig{Version: 1, WorkPaneColumns: configured}
	l := applySplitWidths(makeLayout(width, 40), u.splitConfig)
	frame := RenderFrame(s, u, width, 40)
	rail := width - 1 - frame.ConversationWidth - 3
	if frame.ConversationWidth != l.main || rail != l.rail {
		t.Fatalf("width=%d configured=%d: frame main=%d rail=%d, want %d/%d", width, configured, frame.ConversationWidth, rail, l.main, l.rail)
	}
	return l
}

func TestSplitRailWidthComputation(t *testing.T) {
	// Default split at screen W (l.width = W-1): work = max(49, W*3/10), gap = W/10,
	// chat takes the rest including the 5 separator columns.
	for _, tc := range []struct{ width, configured, rail, main, text int }{
		{120, 0, 49, 67, 60},
		{160, 0, 49, 107, 90},
		{200, 0, 59, 137, 116},
		{120, 56, 49, 67, 60},
		{160, 56, 56, 100, 90},
		{200, 90, 90, 106, 104},
		{120, 80, 49, 67, 60},
	} {
		l := splitLayout(t, tc.width, tc.configured)
		if l.rail != tc.rail || l.main != tc.main || l.text != tc.text {
			t.Fatalf("width=%d configured=%d: got rail=%d main=%d text=%d, want %d/%d/%d", tc.width, tc.configured, l.rail, l.main, l.text, tc.rail, tc.main, tc.text)
		}
	}
}

func TestDisplayWorkPaneColumnsValidationAndRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		body string
		want int
		bad  bool
	}{
		{`{"Version":1,"ModelNames":{},"WorkPaneColumns":0}`, 0, false},
		{`{"Version":1,"ModelNames":{},"WorkPaneColumns":24}`, 24, false},
		{`{"Version":1,"ModelNames":{},"WorkPaneColumns":200}`, 200, false},
		{`{"Version":1,"ModelNames":{},"WorkPaneColumns":23}`, 0, true},
		{`{"Version":1,"ModelNames":{},"WorkPaneColumns":201}`, 0, true},
	} {
		path := writeDisplayFile(t, tc.body)
		d := loadDisplay(path)
		if (d.invalid != "") != tc.bad || d.config.WorkPaneColumns != tc.want {
			t.Fatalf("body=%s: got %+v want columns=%d bad=%v", tc.body, d, tc.want, tc.bad)
		}
	}
	path := filepath.Join(t.TempDir(), "display.json")
	var d displayState
	if _, err := d.setWorkPaneColumns(path, 56); err != nil {
		t.Fatal(err)
	}
	if back := loadDisplay(path); back.config.WorkPaneColumns != 56 {
		t.Fatalf("round trip: %+v", back.config)
	}
	if _, err := d.setWorkPaneColumns(path, 0); err != nil {
		t.Fatal(err)
	}
	if back := loadDisplay(path); back.config.WorkPaneColumns != 0 {
		t.Fatalf("default round trip: %+v", back.config)
	}
	// An invalid file on disk is never overwritten by a width change either.
	badPath := writeDisplayFile(t, `{"Version":1,"ModelNames":{},"WorkPaneColumns":201}`)
	bad := loadDisplay(badPath)
	if _, err := bad.setWorkPaneColumns(badPath, 56); err == nil {
		t.Fatal("width save over invalid file accepted")
	}
	if got, _ := os.ReadFile(badPath); !strings.Contains(string(got), "201") {
		t.Fatalf("invalid file overwritten: %s", got)
	}
	// /display lists the current width, with 0 shown as default.
	lines := displayState{config: displayConfig{Version: 1, ModelNames: map[string]string{}, WorkPaneColumns: 56}}.lines(path, 0)
	if !strings.Contains(strings.Join(lines, "\n"), "width = 56") {
		t.Fatal("width line missing:", lines)
	}
	lines = displayState{config: displayConfig{Version: 1}}.lines(path, 0)
	if !strings.Contains(strings.Join(lines, "\n"), "width = default") {
		t.Fatal("default width line missing:", lines)
	}
}

func splitRailRows(t *testing.T, width, configured int) []string {
	t.Helper()
	s, u := orchestrationFixture()
	u.View = ViewSplit
	u.splitConfig = displayConfig{Version: 1, WorkPaneColumns: configured}
	f := RenderFrame(s, u, width, 40)
	if f.View != ViewSplit {
		t.Fatalf("view=%q at width %d", f.View, width)
	}
	return f.Lines
}

func writeDisplayFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "display.json")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDisplayInvalidFilesFallBack(t *testing.T) {
	cases := map[string]string{
		"broken json":    `{`,
		"unknown member": `{"Version":1,"ModelNames":{"m":"ember"},"Bogus":1}`,
		"version":        `{"Version":3,"ModelNames":{"m":"ember"}}`,
		"empty name":     `{"Version":1,"ModelNames":{"m":""}}`,
		"control name":   "{\"Version\":1,\"ModelNames\":{\"m\":\"em\\nber\"}}",
		"long name":      `{"Version":1,"ModelNames":{"m":"` + strings.Repeat("n", 33) + `"}}`,
		"negative cols":  `{"Version":1,"ModelNames":{"m":"ember"},"WorkPaneColumns":-1}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeDisplayFile(t, body)
			d := loadDisplay(path)
			if d.invalid == "" {
				t.Fatal("invalid file accepted:", body)
			}
			if len(d.config.ModelNames) != 0 {
				t.Fatal("invalid file kept names:", d.config.ModelNames)
			}
			// Cards render the raw model, and saving refuses to overwrite.
			if got := cardModel(selectionRow("m", "max"), d.config.ModelNames); got != "m · max" {
				t.Fatal("fallback changed:", got)
			}
			if _, err := d.setModelName(path, "m", "ember"); err == nil || !strings.Contains(err.Error(), "保存しません") {
				t.Fatal("save over invalid file:", err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != body {
				t.Fatal("invalid file was overwritten:", string(got), err)
			}
		})
	}
	// Missing file is simply "no settings".
	d := loadDisplay(filepath.Join(t.TempDir(), "display.json"))
	if d.invalid != "" || len(d.config.ModelNames) != 0 {
		t.Fatal("missing file not empty:", d)
	}
}

func TestDisplaySaveRoundTripAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "display.json")
	var d displayState
	notice, err := d.setModelName(path, "muse-ember-1.1-free", "ember")
	if err != nil || !strings.Contains(notice, "display name set") {
		t.Fatal(notice, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatal("display.json mode = ", info.Mode().Perm())
	}
	back := loadDisplay(path)
	if back.invalid != "" || back.config.ModelNames["muse-ember-1.1-free"] != "ember" || back.config.Version != 1 {
		t.Fatal("round trip:", back)
	}
	if _, err := back.setModelName(path, "muse-ember-1.1-free", ""); err != nil {
		t.Fatal(err)
	}
	back = loadDisplay(path)
	if len(back.config.ModelNames) != 0 {
		t.Fatal("clear did not persist:", back.config.ModelNames)
	}
	// With no save path the name applies only for this run.
	var mem displayState
	notice, err = mem.setModelName("", "m", "ember")
	if err != nil || !strings.Contains(notice, "保存先が無いので保存しません") {
		t.Fatal(notice, err)
	}
	if mem.name("m") != "ember" {
		t.Fatal("in-memory name lost:", mem.config.ModelNames)
	}
}

func TestDisplayCommandTypedInTUI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "display.json")
	theme := Theme{Plain: true}
	keys := make(chan Key, 128)
	out := &screenObserver{}
	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: newFake(), ID: "s", Keys: keys, Output: out, Theme: &theme, DisplayFile: path, Size: func() (int, int) { return 160, 40 }})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })
	keys <- Key{Text: "/display name muse-ember-1.1-free ember"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool {
		d := loadDisplay(path)
		return d.config.ModelNames["muse-ember-1.1-free"] == "ember"
	})
	// 33 characters is rejected by the command and writes nothing.
	long := strings.Repeat("x", 33)
	keys <- Key{Text: "/display name muse-ember-1.1-free " + long}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "at most 32") })
	if d := loadDisplay(path); d.config.ModelNames["muse-ember-1.1-free"] != "ember" {
		t.Fatal("rejected name was applied:", d.config.ModelNames)
	}
	// The details entry still exposes the exact file path and mappings.
	// Escape returns first to the display menu, then to the conversation.
	keys <- Key{Text: "/display"}
	keys <- Key{Name: "enter"}
	keys <- Key{Name: "end"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool {
		return strings.Contains(out.text(), path) && strings.Contains(out.text(), "muse-ember-1.1-free = ember")
	})
	keys <- Key{Name: "escape"}
	keys <- Key{Name: "escape"}
	// /display route sets a card mark (Version 2), lists it, and clears it.
	keys <- Key{Text: "/display route github-copilot [GC]"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool {
		d := loadDisplay(path)
		return d.config.RouteMarks["github-copilot"] == "[GC]" && d.config.Version == 2
	})
	keys <- Key{Text: "/display"}
	keys <- Key{Name: "enter"}
	keys <- Key{Name: "end"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "route github-copilot = [GC]") })
	keys <- Key{Name: "escape"}
	keys <- Key{Name: "escape"}
	// 33 characters is rejected by the command and writes nothing.
	keys <- Key{Text: "/display route github-copilot " + strings.Repeat("y", 33)}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "at most 32") })
	if d := loadDisplay(path); d.config.RouteMarks["github-copilot"] != "[GC]" {
		t.Fatal("rejected route mark was applied:", d.config.RouteMarks)
	}
	keys <- Key{Text: "/display route github-copilot"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool {
		d := loadDisplay(path)
		_, ok := d.config.RouteMarks["github-copilot"]
		return d.invalid == "" && !ok
	})
}

func TestSplitMouseBoundaryTracksConfiguredWidth(t *testing.T) {
	const width = 200
	s, u := orchestrationFixture()
	u.View = ViewSplit
	u.splitConfig = displayConfig{Version: 1, WorkPaneColumns: 90}
	s.Version, u.Viewer.Version = 1, 1
	f := RenderFrame(s, u, width, 40)
	if f.View != ViewSplit {
		t.Fatalf("view=%q", f.View)
	}
	// New default: at screen 199 (width 200 minus the reserved column),
	// work=90, gap=19 (default share) and auto=gap takes the rest, so
	// chat = 199-5-19-90 = 85 and main = chat+gap+2 = 106. The old
	// expectation (main = width-1-90-3 = 106) coincides.
	wantMain := width - 1 - 90 - 3
	if f.ConversationWidth != wantMain {
		t.Fatalf("ConversationWidth=%d want %d", f.ConversationWidth, wantMain)
	}
	// The wheel hit test in run.go treats MouseX > ConversationWidth+3 as the
	// work pane; each rendered row clips right.clip(l.rail) after l.main+3
	// columns, so the first rail cell sits at 1-based x = ConversationWidth+4.
	plain := strings.Split(frameText(f), "\n")
	railStart := f.ConversationWidth + 3 // zero-based column
	found := false
	for _, row := range plain {
		cells := []rune(row)
		if len(cells) > railStart && strings.TrimSpace(string(cells[railStart:])) != "" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no work-pane content at the ConversationWidth+3 boundary")
	}
	if f.OrchestrationHeight <= 0 {
		t.Fatal("no orchestration height for the wheel hit test")
	}
}

func TestDisplayWidthCommandTypedInTUI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "display.json")
	theme := Theme{Plain: true}
	keys := make(chan Key, 256)
	out := &screenObserver{}
	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: newFake(), ID: "s", Keys: keys, Output: out, Theme: &theme, DisplayFile: path, Size: func() (int, int) { return 160, 40 }})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	command := func(text string) {
		keys <- Key{Text: text}
		keys <- Key{Name: "enter"}
	}
	columns := func() int { return loadDisplay(path).config.WorkPaneColumns }
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })

	command("/display width 56")
	waitFor(t, func() bool { return columns() == 56 })
	command("/display width +")
	waitFor(t, func() bool { return columns() == 60 })
	command("/display width -")
	waitFor(t, func() bool { return columns() == 56 })
	command("/display width default")
	waitFor(t, func() bool { return columns() == 0 })
	// from default at 159 (frame width) the rail is 49, so + gives 53
	command("/display width +")
	waitFor(t, func() bool { return columns() == 53 })

	// Out of range and non-numeric values save nothing.
	for _, bad := range []string{"/display width 23", "/display width 201", "/display width abc", "/display width"} {
		command(bad)
		waitFor(t, func() bool {
			text := out.text()
			return strings.Contains(text, "24 to 200") || strings.Contains(text, "usage:")
		})
		if got := columns(); got != 53 {
			t.Fatalf("%q changed the saved width to %d", bad, got)
		}
	}

	// A width that does not fit this screen is still saved, with a notice.
	command("/display width 120")
	waitFor(t, func() bool {
		return columns() == 120 && strings.Contains(out.text(), "この画面の幅では入らないので既定の幅で表示します")
	})
	command("/display width default")
	waitFor(t, func() bool { return columns() == 0 })
}

func intPtr(v int) *int { return &v }

func TestResolveSplitWidthsDefaultsAndAuto(t *testing.T) {
	for _, tc := range []struct {
		name            string
		screen          int
		cfg             displayConfig
		chat, gap, work int
		fallback, sum   bool
	}{
		{"default 120", 119, displayConfig{}, 60, 5, 49, false, true},
		{"default 160", 159, displayConfig{}, 90, 15, 49, false, true},
		{"default 200", 199, displayConfig{}, 116, 19, 59, false, true},
		{"chat numeric, gap auto", 159, displayConfig{ChatColumns: 80}, 80, 25, 49, false, true},
		{"gap numeric, auto chat", 159, displayConfig{GapColumns: intPtr(30), Auto: "chat"}, 75, 30, 49, false, true},
		{"work numeric, gap auto", 159, displayConfig{WorkPaneColumns: 60}, 90, 4, 60, false, true},
		{"auto chat (all unset = default)", 159, displayConfig{Auto: "chat"}, 90, 15, 49, false, true},
		{"auto work (all unset = default)", 159, displayConfig{Auto: "work"}, 90, 15, 49, false, true},
		{"auto chat with gap numeric", 159, displayConfig{Auto: "chat", GapColumns: intPtr(30)}, 75, 30, 49, false, true},
		{"auto work with chat numeric", 159, displayConfig{Auto: "work", ChatColumns: 80}, 80, 15, 59, false, true},
		{"auto gap with chat+work numeric", 159, displayConfig{ChatColumns: 80, WorkPaneColumns: 60}, 80, 14, 60, false, true},
		{"gap too big: zeroed, auto chat takes rest", 159, displayConfig{Auto: "chat", GapColumns: intPtr(70)}, 105, 0, 49, false, true},
		{"work too big for gap: fallback to default", 159, displayConfig{WorkPaneColumns: 120}, 90, 15, 49, true, true},
		{"does not fit: fallback to default", 159, displayConfig{WorkPaneColumns: 200}, 90, 15, 49, true, true},
		{"narrow screen default", 99, displayConfig{}, 60, 5, 29, false, true},
		{"very narrow screen default keeps chat>=1", 40, displayConfig{}, 11, 0, 24, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat, gap, work, fb := resolveSplitWidths(tc.screen, tc.cfg)
			if chat != tc.chat || gap != tc.gap || work != tc.work || fb != tc.fallback {
				t.Fatalf("screen=%d cfg=%+v: got chat=%d gap=%d work=%d fb=%v, want %d/%d/%d/%v", tc.screen, tc.cfg, chat, gap, work, fb, tc.chat, tc.gap, tc.work, tc.fallback)
			}
			if tc.sum && chat+gap+work+splitSeparatorColumns != tc.screen {
				t.Fatalf("sum %d+%d+%d+5 != %d", chat, gap, work, tc.screen)
			}
		})
	}
}

func TestSplitAutoSwitchKeepsActualColumns(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    displayConfig
		to     string
		screen int
	}{
		{"gap->chat", displayConfig{}, "chat", 159},
		{"gap->work", displayConfig{}, "work", 199},
		{"chat->gap", displayConfig{Auto: "chat"}, "gap", 159},
		{"work->chat", displayConfig{Auto: "work"}, "chat", 159},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bc, bg, bw, bf := resolveSplitWidths(tc.screen, tc.cfg)
			before := [4]interface{}{bc, bg, bw, bf}
			path := filepath.Join(t.TempDir(), "display.json")
			d := displayState{config: tc.cfg}
			if _, err := d.setSplitAuto(path, tc.to, tc.screen, true); err != nil {
				t.Fatal(err)
			}
			ac, ag, aw, af := resolveSplitWidths(tc.screen, d.config)
			after := [4]interface{}{ac, ag, aw, af}
			if before != after {
				t.Fatalf("switch %s->%s moved: before=%v after=%v cfg=%+v", tc.cfg.autoPart(), tc.to, before, after, d.config)
			}
			if d.config.autoPart() != tc.to {
				t.Fatalf("auto = %q want %q", d.config.autoPart(), tc.to)
			}
			if back := loadDisplay(path); back.config.autoPart() != tc.to {
				t.Fatalf("auto not persisted: %+v", back.config)
			}
		})
	}
	// Outside Split the old auto part is fixed from the default layout.
	d := displayState{}
	if _, err := d.setSplitAuto("", "work", 159, false); err != nil {
		t.Fatal(err)
	}
	if d.config.GapColumns == nil || *d.config.GapColumns != 15 || d.config.Auto != "work" {
		t.Fatalf("non-split auto switch: %+v", d.config)
	}
}

func TestSplitNumericFixesAutoPart(t *testing.T) {
	// Fixing the auto part moves auto: gap (the default) -> chat, others -> gap.
	d := displayState{}
	if _, err := d.setSplitColumns("", "gap", 30); err != nil {
		t.Fatal(err)
	}
	if d.config.autoPart() != "chat" || d.config.GapColumns == nil || *d.config.GapColumns != 30 {
		t.Fatalf("gap numeric: %+v", d.config)
	}
	d = displayState{config: displayConfig{Auto: "work"}}
	if _, err := d.setSplitColumns("", "work", 70); err != nil {
		t.Fatal(err)
	}
	if d.config.autoPart() != "gap" || d.config.WorkPaneColumns != 70 {
		t.Fatalf("work numeric: %+v", d.config)
	}
	// Fixing a non-auto part leaves auto alone.
	d = displayState{}
	if _, err := d.setSplitColumns("", "chat", 100); err != nil {
		t.Fatal(err)
	}
	if d.config.autoPart() != "gap" || d.config.ChatColumns != 100 {
		t.Fatalf("chat numeric: %+v", d.config)
	}
	// default clears the number but not the auto role.
	d = displayState{config: displayConfig{Auto: "work", WorkPaneColumns: 70}}
	if _, err := d.setSplitDefault("", "work"); err != nil {
		t.Fatal(err)
	}
	if d.config.WorkPaneColumns != 0 || d.config.autoPart() != "work" {
		t.Fatalf("work default: %+v", d.config)
	}
}

func TestDisplaySplitVersionFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		bad  bool
	}{
		{"v1 historical", `{"Version":1,"ModelNames":{"m":"ember"},"WorkPaneColumns":56}`, false},
		{"v1 with Auto gap", `{"Version":1,"ModelNames":{},"Auto":"gap"}`, false},
		{"v1 with ChatColumns", `{"Version":1,"ModelNames":{},"ChatColumns":80}`, true},
		{"v1 with GapColumns", `{"Version":1,"ModelNames":{},"GapColumns":10}`, true},
		{"v1 with Auto chat", `{"Version":1,"ModelNames":{},"Auto":"chat"}`, true},
		{"v2 full", `{"Version":2,"ModelNames":{},"WorkPaneColumns":56,"ChatColumns":80,"GapColumns":10,"Auto":"work"}`, false},
		{"v2 gap zero", `{"Version":2,"ModelNames":{},"GapColumns":0}`, false},
		{"v3", `{"Version":3,"ModelNames":{}}`, true},
		{"unknown member", `{"Version":2,"ModelNames":{},"Bogus":1}`, true},
		{"chat out of range", `{"Version":2,"ModelNames":{},"ChatColumns":59}`, true},
		{"chat over range", `{"Version":2,"ModelNames":{},"ChatColumns":401}`, true},
		{"gap out of range", `{"Version":2,"ModelNames":{},"GapColumns":201}`, true},
		{"gap negative", `{"Version":2,"ModelNames":{},"GapColumns":-1}`, true},
		{"bad auto", `{"Version":2,"ModelNames":{},"Auto":"middle"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeDisplayFile(t, tc.body)
			d := loadDisplay(path)
			if (d.invalid != "") != tc.bad {
				t.Fatalf("body=%s invalid=%q want bad=%v cfg=%+v", tc.body, d.invalid, tc.bad, d.config)
			}
			if tc.bad {
				if len(d.config.ModelNames) != 0 {
					t.Fatalf("invalid file kept names: %+v", d.config)
				}
				if _, err := d.setSplitColumns(path, "work", 56); err == nil {
					t.Fatal("save over invalid file accepted")
				}
				if got, _ := os.ReadFile(path); string(got) != tc.body {
					t.Fatalf("invalid file overwritten: %s", got)
				}
			}
		})
	}
	// Saving: no new fields -> Version 1 in the historical shape.
	path := filepath.Join(t.TempDir(), "display.json")
	var d displayState
	if _, err := d.setWorkPaneColumns(path, 56); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "ChatColumns") || strings.Contains(string(raw), "GapColumns") || strings.Contains(string(raw), "\"Auto\"") || !strings.Contains(string(raw), "\"Version\":1") {
		t.Fatalf("v1 save shape: %s", raw)
	}
	// Any new field -> Version 2, and it round-trips.
	if _, err := d.setSplitColumns(path, "gap", 0); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	if !strings.Contains(string(raw), "\"Version\":2") || !strings.Contains(string(raw), "\"GapColumns\":0") {
		t.Fatalf("v2 save shape: %s", raw)
	}
	back := loadDisplay(path)
	if back.invalid != "" || back.config.GapColumns == nil || *back.config.GapColumns != 0 || back.config.WorkPaneColumns != 56 {
		t.Fatalf("v2 round trip: %+v invalid=%q", back.config, back.invalid)
	}
}

func TestSplitComposerWrapsAtChatWidth(t *testing.T) {
	s, u := orchestrationFixture()
	u.View = ViewSplit
	u.splitConfig = displayConfig{ChatColumns: 60, GapColumns: intPtr(20), Auto: "work"}
	l := applySplitWidths(makeLayout(200, 40), u.splitConfig)
	if l.text != 60 || l.main != 82 || l.rail != 114 {
		t.Fatalf("layout text=%d main=%d rail=%d, want 60/82/114", l.text, l.main, l.rail)
	}
	u.Input = strings.Repeat("a", 90)
	u.Cursor = len(u.Input)
	rows, cy, _, _, _ := composer(s, u, l)
	if len(rows) < 2 || cy == 0 {
		t.Fatalf("composer did not wrap at chat width: rows=%d cy=%d", len(rows), cy)
	}
	for _, row := range rows {
		if row.width() > l.main {
			t.Fatalf("composer row %d wider than main %d: %q", row.width(), l.main, row.plain())
		}
	}
	// The frame's ConversationWidth follows the same layout.
	u.Input = ""
	// Resolve at frame width 199: chat=60, gap=20, work=114 (auto).
	f := RenderFrame(s, u, 200, 40)
	if f.ConversationWidth != 82 {
		t.Fatalf("ConversationWidth=%d want 82", f.ConversationWidth)
	}
}

func TestDisplayChatGapWorkCommandTypedInTUI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "display.json")
	theme := Theme{Plain: true}
	keys := make(chan Key, 256)
	out := &screenObserver{}
	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: newFake(), ID: "s", Keys: keys, Output: out, Theme: &theme, DisplayFile: path, Size: func() (int, int) { return 160, 40 }})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	command := func(text string) {
		keys <- Key{Text: text}
		keys <- Key{Name: "enter"}
	}
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })

	// At 160 (frame width 159) the default layout is chat=90 gap=15 work=49.
	command("/display chat +")
	waitFor(t, func() bool { return loadDisplay(path).config.ChatColumns == 94 })
	command("/display chat -")
	waitFor(t, func() bool { return loadDisplay(path).config.ChatColumns == 90 })
	command("/display gap 30")
	waitFor(t, func() bool {
		c := loadDisplay(path).config
		return c.GapColumns != nil && *c.GapColumns == 30
	})
	// Fixing a numeric gap moves auto from gap to chat.
	waitFor(t, func() bool { return loadDisplay(path).config.Auto == "chat" })
	command("/display work auto")
	waitFor(t, func() bool { return loadDisplay(path).config.Auto == "work" })
	// gap 30 stayed; chat fixed at its actual 75 when auto left it
	// (159-5-30-49 with work at the 49 default share).
	waitFor(t, func() bool {
		c := loadDisplay(path).config
		return c.ChatColumns == 75 && c.GapColumns != nil && *c.GapColumns == 30
	})
	command("/display chat default")
	waitFor(t, func() bool { return loadDisplay(path).config.ChatColumns == 0 })
	// Out of range and bad verbs save nothing.
	for _, bad := range []string{"/display chat 59", "/display gap 201", "/display work abc", "/display gap default"} {
		command(bad)
		waitFor(t, func() bool {
			text := out.text()
			return strings.Contains(text, "must be an integer") || strings.Contains(text, "usage:")
		})
		c := loadDisplay(path).config
		if c.ChatColumns != 0 || c.GapColumns == nil || *c.GapColumns != 30 || c.Auto != "work" {
			t.Fatalf("%q changed settings: %+v", bad, c)
		}
	}
	// /display lists the three settings, actuals and the auto part. After
	// chat default, unset chat takes the default layout's 90, so the auto
	// work shows 159-5-90-30 = 34.
	command("/display")
	keys <- Key{Name: "end"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool {
		text := out.text()
		return strings.Contains(text, "gap = 30") && strings.Contains(text, "auto = work") && strings.Contains(text, "work=34")
	})
}

func TestDisplayMemoryOnlyNameSurvivesReload(t *testing.T) {
	theme := Theme{Plain: true}
	keys := make(chan Key, 64)
	out := &screenObserver{}
	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: newFake(), ID: "s", Keys: keys, Output: out, Theme: &theme, Size: func() (int, int) { return 160, 40 }})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	command := func(text string) {
		keys <- Key{Text: text}
		keys <- Key{Name: "enter"}
	}
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })
	command("/display name muse-ember-1.1-free ember")
	waitFor(t, func() bool { return strings.Contains(out.text(), "保存先が無いので保存しません") })
	// A second /display must not reload (empty path) and wipe the memory-only name.
	command("/display")
	keys <- Key{Name: "end"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "width = default") })
	text := out.text()
	if !strings.Contains(text, "muse-ember-1.1-free = ember") {
		t.Fatalf("memory-only display name lost after reload:\n%s", text)
	}
}
