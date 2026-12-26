package tui

import (
	"fmt"
)

func (u UIState) usageOpen() bool { return u.Sheet != nil && u.Sheet.usage }

// Keep navigation inside /usage. It must not scroll the hidden transcript or
// accept a click on a card underneath the full-screen panel.
func (u *UIState) usageKey(key Key, f Frame) {
	if key.Paste {
		return
	}
	step := max(1, f.SheetHeight)
	switch key.Name {
	case "escape", "enter":
		u.Sheet = nil
	case "up", "down", "pageup", "pagedown", "wheelup", "wheeldown":
		delta := map[string]int{"up": -1, "down": 1, "pageup": -step, "pagedown": step, "wheelup": -3, "wheeldown": 3}
		u.Sheet.Offset = max(0, f.SheetOffset+delta[key.Name])
	case "home", "historyhome":
		u.Sheet.Offset = 0
	case "end", "historyend":
		u.Sheet.Offset = f.ScrollMax
	}
}

func renderUsageScreen(s Snapshot, u UIState, l layout, view ViewMode) Frame {
	f := Frame{Width: l.width, Height: l.height, View: view, HideCursor: true}
	if l.height == 0 {
		return f
	}
	panel := usageSheet(s, u, l.width, u.Sheet.Offset)
	add := func(text string, ink style) {
		f.Lines = append(f.Lines, textLine(" "+text, ink).clip(l.width).paint(u.Theme))
	}
	// Keep both title and keys pinned, with a visible data row even on
	// terminals shorter than the standard chat layout.
	if l.height >= 2 {
		add(panel.Title, strong)
	}
	f.SheetHeight = max(1, l.height-2)
	f.ScrollMax = max(0, len(panel.Lines)-f.SheetHeight)
	f.SheetOffset = min(f.ScrollMax, max(0, panel.Offset))
	end := min(len(panel.Lines), f.SheetOffset+f.SheetHeight)
	for _, row := range panel.Lines[f.SheetOffset:end] {
		add(row, normal)
	}
	if l.height >= 3 {
		for len(f.Lines) < l.height-1 {
			f.Lines = append(f.Lines, "")
		}
		guide := u.Theme.symbol("詳細・リセット時刻は /analyze　Esc 閉じる", "Details and reset times: /analyze   Esc close")
		if f.ScrollMax > 0 {
			guide = fmt.Sprintf("%s %d-%d/%d   %s", u.Theme.symbol("↑↓", "Up/Down"), f.SheetOffset+1, end, len(panel.Lines), guide)
		}
		if textLine(guide, normal).width() >= l.width {
			guide = u.Theme.symbol("Esc 閉じる", "Esc close") + "   /analyze"
			if f.ScrollMax > 0 {
				guide += "   " + u.Theme.symbol("↑↓", "Up/Down") + " PgUp/PgDn"
			}
		}
		add(guide, meta)
	}
	return f
}
