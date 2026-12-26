package tui

import (
	"strings"
	"testing"
)

func TestCommandPanelGroupsOptionsBelowNotifications(t *testing.T) {
	for _, view := range []ViewMode{ViewChat, ViewSplit, ViewOrchestration} {
		for _, size := range [][2]int{{44, 14}, {92, 25}, {132, 36}} {
			for _, theme := range []Theme{{Plain: true}, {NoColor: true}, {Depth: ColorTrue}, {Plain: true, ASCII: true}} {
				s, u := idleSnapshot(), plainUI()
				u.Theme, u.View = theme, view
				u.Notification = Notification{Text: "保存結果", Kind: "warning"}
				u.Input, u.Cursor = "/d", 2
				u.MenuSelection = 1
				f := RenderFrame(s, u, size[0], size[1])
				exportFrameBounds(t, f, size[0], size[1])
				text := sgrRE.ReplaceAllString(frameText(f), "")
				notice := strings.Index(text, "保存結果")
				start := strings.Index(text, "コマンド ")
				marker := theme.symbol("▶", "*") + " "
				if theme.Depth == ColorTrue && !theme.Plain && !theme.NoColor {
					marker = "▌  "
				}
				item := strings.Index(text, marker+"/display")
				if notice < 0 || start <= notice || item <= start || !strings.Contains(text[item:], "モデルの表示名") {
					t.Fatalf("wrong panel order in %v %v\n%s", view, size, text)
				}
				if strings.Contains(text, "display.json") || !strings.Contains(f.Lines[f.CursorY], "/d") || f.CursorY != size[1]-2 || f.HideCursor {
					t.Fatal("command composer lost its input or leaked a configuration file name", text)
				}
			}
		}
	}
}

func TestPickerPanelHidesChatAndRestoresCursor(t *testing.T) {
	var r Renderer
	s, u := idleSnapshot(), plainUI()
	u.Input, u.Cursor = "draft", 3
	f := RenderFrame(s, u, 80, 24)
	r.Draw(f)
	u.Picker = &Picker{Kind: "login", Title: "接続先の表示名", keys: advanceKeys, Options: []string{"新規▏"}}
	p := RenderFrame(s, u, 80, 24)
	text := frameText(p)
	if strings.Contains(text, "draft") || strings.Contains(text, "Input or /") || !strings.Contains(text, "/login › 接続先の表示名 ") || strings.Count(text, "▏") != 1 || strings.Count(text, "Enter") != 1 {
		t.Fatal("picker and chat competed for input", text)
	}
	if paint := r.Draw(p); !strings.HasPrefix(paint, "\x1b[?25l") || strings.Contains(paint, "\x1b[?25h") {
		t.Fatalf("hardware cursor must be hidden during modal input: %q", paint)
	}
	if r.Draw(p) != "" {
		t.Fatal("idle picker was repainted")
	}
	u.Picker.Options[0] = "新規2▏"
	if next := r.Draw(RenderFrame(s, u, 80, 24)); next == "" || strings.Contains(next, "\x1b[?25") {
		t.Fatalf("picker update toggled cursor: %q", next)
	}
	u.Picker = nil
	restored := RenderFrame(s, u, 80, 24)
	if restored.CursorX != f.CursorX || restored.CursorY != f.CursorY || !strings.HasSuffix(r.Draw(restored), "\x1b[23;6H\x1b[?25h") || !strings.Contains(frameText(restored), "draft") {
		t.Fatal("the draft cursor was not restored")
	}
	u.Picker = &Picker{Kind: "file", Title: "Files", Options: []string{"main.go"}}
	file := RenderFrame(s, u, 80, 24)
	if file.HideCursor || !strings.Contains(file.Lines[file.CursorY], "draft") {
		t.Fatal("inline file completion must keep the live composer")
	}
}

func TestPanelCompactSelectionAndLongField(t *testing.T) {
	for _, size := range [][2]int{{16, 4}, {20, 6}, {45, 14}, {80, 24}} {
		s, u := idleSnapshot(), plainUI()
		u.Input, u.Cursor = "/d", 2
		u.MenuSelection = 1
		menu := RenderFrame(s, u, size[0], size[1])
		bounds(t, menu, size[0], size[1])
		if !strings.Contains(frameText(menu), "▶ /display") || !strings.Contains(frameText(menu), "コマンド") {
			t.Fatal("compact terminal lost its command", frameText(menu))
		}
		u.Picker = &Picker{Kind: "login", Title: "接続先", Options: []string{strings.Repeat("長い名前", 40) + "末尾▏"}}
		f := RenderFrame(s, u, size[0], size[1])
		bounds(t, f, size[0], size[1])
		if !strings.Contains(frameText(f), "末尾▏") || strings.Contains(frameText(f), "/d") {
			t.Fatal("long field lost the caret", frameText(f))
		}
	}
}

func TestSlashPathIsNotACommandPanel(t *testing.T) {
	u := plainUI()
	u.Input = "/home/demo/file.go"
	u.Cursor = len(u.Input)
	f := RenderFrame(idleSnapshot(), u, 80, 24)
	if strings.Contains(frameText(f), "コマンド") || strings.Contains(frameText(f), "[ cmd ]") || !strings.Contains(f.Lines[f.CursorY], "› /home/demo/file.go") {
		t.Fatalf("path was presented as a command: %s", frameText(f))
	}
}
