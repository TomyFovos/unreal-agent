package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestEnvironmentColorDepth(t *testing.T) {
	for _, tc := range []struct {
		name, colorterm, term string
		depth                 ColorDepth
	}{
		{"truecolor", "truecolor", "xterm-256color", ColorTrue},
		{"24bit", "24bit", "xterm", ColorTrue},
		{"256", "", "screen-256color", Color256},
		{"16", "", "xterm", Color16},
		{"unknown", "", "", Color16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"COLORTERM": tc.colorterm, "TERM": tc.term, "LANG": "ja_JP.UTF-8"}
			theme := EnvironmentTheme(func(k string) string { return env[k] })
			if theme.Depth != tc.depth || theme.NoColor || theme.Plain || theme.ASCII {
				t.Fatalf("theme = %+v", theme)
			}
			env["NO_COLOR"] = "1"
			theme = EnvironmentTheme(func(k string) string { return env[k] })
			if got := theme.sgr(style{bold: true, reverse: true, fg: bandSession, bg: bandSession}); got != "\x1b[1;7m" {
				t.Fatalf("NO_COLOR SGR = %q", got)
			}
			env["UNREAL_AGENT_TUI_PLAIN"] = "1"
			theme = EnvironmentTheme(func(k string) string { return env[k] })
			if got := theme.sgr(style{bold: true, reverse: true}); got != "" {
				t.Fatalf("Plain SGR = %q", got)
			}
		})
	}
}

func TestRoleColorSGR(t *testing.T) {
	for _, tc := range []struct {
		role                     colorRole
		name                     string
		truecolor, indexed, ansi string
	}{
		{headerBand, "header.band", "38;2;198;198;198;48;2;30;30;30", "38;5;251;48;5;234", "37;40"},
		{headerRule, "header.rule", "38;2;102;102;102", "38;5;241", "37"},
		{bandSession, "band.session", "38;2;167;139;250;48;2;31;31;31", "38;5;141;48;5;234", "95;40"},
		{bandOK, "band.ok", "38;2;167;139;250;48;2;31;31;31", "38;5;141;48;5;234", "95;40"},
		{bandWarn, "band.warn", "38;2;253;224;71;48;2;31;31;31", "38;5;221;48;5;234", "93;40"},
		{bandBad, "band.bad", "38;2;248;113;113;48;2;31;31;31", "38;5;203;48;5;234", "91;40"},
		{bandNeutral, "band.neutral", "38;2;142;142;142;48;2;31;31;31", "38;5;245;48;5;234", "37;40"},
		{chipColor, "chip", "38;2;234;234;234;48;2;31;31;31", "38;5;255;48;5;234", "97;40"},
		{chipBad, "chip.bad", "38;2;248;113;113;48;2;31;31;31", "38;5;203;48;5;234", "91;40"},
		{cardColor, "card", "39;48;2;31;31;31", "39;48;5;234", "39"},
		{cardAltColor, "cardAlt", "39;48;2;31;31;31", "39;48;5;234", "39"},
		{youBlock, "youBlock", "39;48;2;31;31;31", "39;48;5;234", "39"},
		{badgeColor, "badge", "38;2;234;234;234;48;2;46;46;46", "38;5;255;48;5;236", "97;100"},
		{stateRun, "s.run", "38;2;167;139;250", "38;5;141", "95"},
		{stateStall, "s.stall", "38;2;253;224;71", "38;5;221", "93"},
		{stateBad, "s.bad", "38;2;248;113;113", "38;5;203", "91"},
		{stateDone, "s.done", "38;2;234;234;234", "38;5;255", "97"},
		{stateMain, "s.main", "38;2;234;234;234", "38;5;255", "97"},
		{stateYou, "s.you", "38;2;167;139;250", "38;5;141", "95"},
		{dimColor, "dim", "38;2;142;142;142", "38;5;245", "2"},
		{dividerColor, "divider", "38;2;46;46;46", "38;5;236", "2"},
		{selectionColor, "selection", "38;2;167;139;250;48;2;18;18;18", "38;5;141;48;5;233", "95;40"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []struct {
				theme Theme
				want  string
			}{{Theme{Depth: ColorTrue}, tc.truecolor}, {Theme{Depth: Color256}, tc.indexed}, {Theme{}, tc.ansi}, {Theme{NoColor: true}, ""}, {Theme{Plain: true}, ""}} {
				want := mode.want
				if want != "" {
					want = "\x1b[" + want + "m"
				}
				if got := mode.theme.sgr(visualStyle(tc.role)); got != want {
					t.Fatalf("theme %+v: SGR = %q, want %q", mode.theme, got, want)
				}
			}
		})
	}
}

func TestPaintResetsBackgroundAtSectionBoundaries(t *testing.T) {
	a := style{fg: stateYou, bg: cardColor}
	b := style{fg: stateYou, bg: badgeColor}
	l := joined(textLine("A", a), textLine("B", b), textLine(" plain", normal))
	want := "\x1b[38;2;167;139;250;48;2;31;31;31mA\x1b[0m\x1b[38;2;167;139;250;48;2;46;46;46mB\x1b[0m plain"
	if got := l.paint(Theme{Depth: ColorTrue}); got != want {
		t.Fatalf("paint = %q, want %q", got, want)
	}
	if got := textLine("A", a).paint(Theme{Depth: ColorTrue}); got != "\x1b[38;2;167;139;250;48;2;31;31;31mA\x1b[0m" {
		t.Fatalf("background leaked past section: %q", got)
	}
	if got := l.paint(Theme{Plain: true}); got != "AB plain" {
		t.Fatalf("plain paint = %q", got)
	}
}

func TestThemeFallbackSymbolsAndSections(t *testing.T) {
	const unicode = "▌▁▂▃▅▇█░●◆✓✗▸"
	if got := (Theme{ASCII: true}).chrome(unicode); got != "|.:-=##-**+x>" {
		t.Fatalf("ASCII symbols = %q", got)
	}
	for _, theme := range []Theme{{}, {Depth: ColorTrue}, {Depth: Color256}, {NoColor: true}, {Plain: true}, {ASCII: true}, {NoColor: true, ASCII: true}, {Plain: true, ASCII: true}} {
		if !theme.ASCII && theme.chrome(unicode) != unicode {
			t.Fatal("Unicode symbols changed")
		}
		for _, role := range []colorRole{bandSession, bandOK, bandWarn, bandBad, bandNeutral, chipColor, chipBad} {
			want := "value"
			if theme.NoColor || theme.Plain {
				want = "[value]"
			}
			if got := theme.roleLine("value", role).plain(); got != want {
				t.Fatalf("theme %+v role %d = %q, want %q", theme, role, got, want)
			}
		}
		if got := theme.roleLine("▌", cardColor).plain(); got != theme.symbol("▌", "|") {
			t.Fatalf("card edge = %q", got)
		}
	}
}

func TestColorModesKeepFrameAndSectionWidths(t *testing.T) {
	for _, theme := range []Theme{{Depth: ColorTrue}, {Depth: Color256}, {}, {NoColor: true}, {Plain: true}, {ASCII: true}, {NoColor: true, ASCII: true}, {Plain: true, ASCII: true}} {
		for _, size := range [][2]int{{215, 50}, {160, 40}, {120, 30}, {80, 24}, {45, 20}} {
			t.Run(fmt.Sprintf("%+v/%dx%d", theme, size[0], size[1]), func(t *testing.T) {
				s, u := idleSnapshot(), childUI(2)
				u.Theme = theme
				s.Entries = []Entry{{Role: "agent", Text: "**題名** 日本語 👩🏽‍💻 é " + strings.Repeat("試験", 100)}}
				for _, row := range RenderFrame(s, u, size[0], size[1]).Lines {
					if width := uniseg.StringWidth(sgrRE.ReplaceAllString(row, "")); width > size[0]-1 {
						t.Fatalf("row width = %d > %d: %q", width, size[0]-1, row)
					}
				}
				row := joined(theme.roleLine(" session ", bandSession), textLine(" ", normal), theme.roleLine(" ✓ Read 日本語 👩🏽‍💻 ", chipColor))
				for width := 1; width <= size[0]; width++ {
					painted := row.clip(width - 1).paint(theme)
					if got := uniseg.StringWidth(sgrRE.ReplaceAllString(painted, "")); got > width-1 {
						t.Fatalf("section width = %d > %d", got, width-1)
					}
				}
			})
		}
	}
}

func TestMarkdownStyleSGR(t *testing.T) {
	for _, tc := range []struct {
		name string
		s    style
		want string
	}{
		{"italic", style{italic: true}, "\x1b[3m"},
		{"underline", style{underline: true}, "\x1b[4m"},
		{"strike", style{strike: true}, "\x1b[9m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Theme{}).sgr(tc.s); got != tc.want {
				t.Fatalf("SGR = %q, want %q", got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name       string
		theme      Theme
		attributes string
		code       string
	}{
		{"16", Theme{Depth: Color16}, "\x1b[1;2;3;4;7;9;36m", "\x1b[36m"},
		{"256", Theme{Depth: Color256}, "\x1b[1;2;3;4;7;9;36m", "\x1b[36m"},
		{"truecolor", Theme{Depth: ColorTrue}, "\x1b[1;2;3;4;7;9;36m", "\x1b[36m"},
		{"NO_COLOR", Theme{NoColor: true}, "\x1b[1;2;3;4;7;9m", ""},
		{"Plain", Theme{Plain: true}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.theme.sgr(visualStyle(codeColor)); got != tc.code {
				t.Errorf("code fg SGR = %q, want %q", got, tc.code)
			}
			if got := tc.theme.sgr(style{bg: codeColor}); got != "" {
				t.Errorf("code bg SGR = %q, want none", got)
			}
			s := style{bold: true, faint: true, italic: true, underline: true, reverse: true, strike: true, fg: codeColor}
			if got := tc.theme.sgr(s); got != tc.attributes {
				t.Errorf("combined SGR = %q, want %q", got, tc.attributes)
			}
		})
	}
}

func TestLegacyStyleSGROrder(t *testing.T) {
	s := style{bold: true, faint: true, reverse: true, fg: bandSession, bg: bandSession}
	for _, tc := range []struct {
		name  string
		theme Theme
		want  string
	}{
		{"16", Theme{Depth: Color16}, "\x1b[1;2;7;95;40m"},
		{"256", Theme{Depth: Color256}, "\x1b[1;2;7;38;5;141;48;5;234m"},
		{"truecolor", Theme{Depth: ColorTrue}, "\x1b[1;2;7;38;2;167;139;250;48;2;31;31;31m"},
		{"NO_COLOR", Theme{NoColor: true}, "\x1b[1;2;7m"},
		{"Plain", Theme{Plain: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.theme.sgr(s); got != tc.want {
				t.Fatalf("SGR = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLavenderComposerAndSelection(t *testing.T) {
	s, u := statsFixture("claude-code"), plainUI()
	u.Theme = Theme{Depth: ColorTrue}
	for _, view := range []ViewMode{ViewChat, ViewSplit, ViewOrchestration} {
		u.View = view
		f := RenderFrame(s, u, 120, 24)
		if !strings.HasPrefix(f.Lines[0], "\x1b[38;2;198;198;198;48;2;30;30;30m \x1b[0m\x1b[1;38;2;167;139;250;48;2;30;30;30m"+string(s.ID)) ||
			!strings.Contains(f.Lines[0], "\x1b[38;2;198;198;198;48;2;30;30;30m"+headerModelLabel(*s.Selection, u.Theme)) {
			t.Fatalf("%s: session/model colors: %q", view, f.Lines[0])
		}
		if f.CursorX != 2 || !strings.Contains(f.Lines[f.CursorY], "\x1b[38;2;167;139;250;48;2;31;31;31m› \x1b[0m\x1b[38;2;142;142;142;48;2;31;31;31mInput or /") {
			t.Fatalf("%s: empty composer: %q x=%d", view, f.Lines[f.CursorY], f.CursorX)
		}
	}
	u.Input = "/"
	u.Cursor = 1
	u.MenuSelection = 0
	f := RenderFrame(s, u, 120, 24)
	text := frameText(f)
	if !strings.Contains(text, "167;139;250;48;2;50;49;53m ▌") || !strings.Contains(text, "245;245;245;48;2;50;49;53m  /stop") || strings.Contains(text, "Input or /") || strings.Contains(text, "253;224;71m─ コマンド") {
		t.Fatalf("unexpected command menu: %q", text)
	}
	if got := (Theme{NoColor: true}).sgr(selectionStyle); got != "\x1b[7m" {
		t.Fatalf("selection lost in NO_COLOR: %q", got)
	}
}
