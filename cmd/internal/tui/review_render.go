package tui

import (
	"fmt"
	"strings"
)

// Dim both inks over #121212 without changing the original palette or cached
// glyphs. Older terminals still distinguish the foreground by intensity.
func (t Theme) reviewBackdropSGR(s style) string {
	if t.NoColor || t.Depth == Color16 {
		return "\x1b[2m"
	}
	shade := func(c uint32) int { return (int(c&255)*35 + 18*65 + 50) / 100 }
	encode := func(rgb uint32) string {
		r, g, b := shade(rgb>>16), shade(rgb>>8), shade(rgb)
		if t.Depth == Color256 {
			// Nearest gray on the xterm 8,18,...,238 ramp.
			return fmt.Sprintf("5;%d", 232+((r+g+b)/3-8+5)/10)
		}
		return fmt.Sprintf("2;%d;%d;%d", r, g, b)
	}
	fg, bg := palette[s.fg].fg.rgb, palette[s.bg].bg.rgb
	if fg == 0 {
		fg = textInk.rgb
	}
	if bg == 0 {
		bg = 0x121212
	}
	return "\x1b[38;" + encode(fg) + ";48;" + encode(bg) + "m"
}

// Replace a rectangle in cell coordinates. A CJK/emoji cluster straddling an
// edge is removed as a whole, preserving the columns of the remaining text.
func reviewOverlay(row, front line, x int) line {
	var out line
	if len(front) == 0 {
		out = append(line(nil), row...)
		for i := range out {
			out[i].style.fg |= modalDim
		}
		return out
	}
	left := row.clip(x)
	right := x + front.width()
	end, at := len(left), left.width()
	for end < len(row) && at < right {
		at += row[end].width
		end++
	}
	out = joined(left, reviewSpaces(x-left.width(), normal), front, reviewSpaces(at-right, normal), row[end:])
	for i := range left {
		out[i].style.fg |= modalDim
	}
	for i := len(out) - (len(row) - end); i < len(out); i++ {
		out[i].style.fg |= modalDim
	}
	return out
}

func reviewSpaces(n int, s style) line { return textLine(strings.Repeat(" ", max(0, n)), s) }

// Measure the final badge after permission abbreviation, truncation, and
// header padding. Identical text in a session name must not be clickable.
func (f *Frame) reviewBadgeHit(row line) {
	start, end := 0, 0
	for _, g := range row {
		if g.style.fg != modalWarn {
			if end > start {
				break
			}
			start += g.width
		}
		end += g.width
	}
	if end <= start {
		return
	}
	f.ReviewHit = func(x, y int) (string, int) {
		if y == 1 && x > start && x <= end {
			return "badge", 0
		}
		return "", 0
	}
}

func reviewChoice(t Theme, w int, focused bool, label string) line {
	st := visualStyle(modalBase)
	mark := "  "
	if focused {
		st = visualStyle(modalFocus)
		mark = t.symbol(" ▌", " >")
		if t.Plain || t.NoColor {
			mark = " >"
		}
	}
	row := joined(textLine(mark, style{fg: stateYou, bg: st.bg}), textLine("  "+tail(label, w-5, t), st)).clip(w)
	return joined(row, reviewSpaces(w-row.width(), st))
}

// The free answer is a single horizontal editor. Keep the terminal cursor
// inside the row at both ends, including when a wide glyph reaches its edge.
func reviewInput(t Theme, w int, e *Editor, placeholder string) (line, int) {
	st := visualStyle(modalFocus)
	prefix := textLine(t.symbol("› ", "> "), style{fg: stateYou, bg: st.bg}).clip(max(0, w-1))
	value := strings.ReplaceAll(e.Text(), "\n", " ")
	text := st
	text.reverse = e.Selected
	n := w - prefix.width()
	before := textLine(value[:min(e.cursor, len(value))], text)
	start := len(before)
	col := 0
	for start > 0 && col+before[start-1].width < n {
		start--
		col += before[start].width
	}
	part := joined(before[start:], textLine(value[min(e.cursor, len(value)):], text))
	if value == "" {
		part = textLine(placeholder, style{fg: dimColor, bg: st.bg})
	}
	row := joined(prefix, part.clip(n))
	return joined(row, reviewSpaces(w-row.width(), st)), prefix.width() + col
}

type reviewBounds struct {
	x, y, w, h                                 int
	titleY, closeX, closeEnd, enterX, enterEnd int
	optionsY, first, count                     int
}

func (b reviewBounds) hit(x, y int) (string, int) {
	x, y = x-1-b.x, y-1-b.y
	switch {
	case x < 0 || y < 0 || x >= b.w || y >= b.h:
		return "outside", 0
	case y == b.titleY && x >= b.closeX && x < b.closeEnd:
		return "close", 0
	case y == b.titleY && x >= b.enterX && x < b.enterEnd:
		return "confirm", 0
	case x > 0 && x < b.w-1 && y >= b.optionsY && y < b.optionsY+b.count:
		return "option", b.first + y - b.optionsY
	}
	return "", 0
}

func (b *reviewBounds) heading(r *reviewView, t Theme) line {
	st := visualStyle(modalBase)
	fg := modalWarn
	enter := "Enter 回答"
	if r.List {
		fg = stateMain
		enter = "Enter 開く"
	}
	closeKey, enterKey := textLine("Esc 閉じる", st), textLine(enter, st)
	title := textLine(r.Title, style{fg: fg, bg: modalBase, bold: true})
	inset := min(2, b.w/8)
	space := b.w - 2*inset
	if closeKey.width()+enterKey.width()+title.width()+4 > space {
		closeKey, enterKey = textLine("Esc", st), textLine("Enter", st)
	}
	if closeKey.width()+enterKey.width()+min(6, title.width())+4 > space {
		return joined(reviewSpaces(inset, st), title.clip(space))
	}
	b.enterEnd = b.w - inset
	b.enterX = b.enterEnd - enterKey.width()
	b.closeEnd = b.enterX - 3
	b.closeX = b.closeEnd - closeKey.width()
	title = title.clip(b.closeX - inset - 1)
	return joined(reviewSpaces(inset, st), title, reviewSpaces(b.closeX-inset-title.width(), st), closeKey, reviewSpaces(3, st), enterKey)
}

// Keep the options and the answer editor pinned as the user pages through a
// long question. Large lists follow Selection independently from that offset.
func (f *Frame) paintReview(rows []line, u UIState) {
	r, t := u.Review, u.Theme
	t.Hyperlinks = false
	f.HideCursor = true
	f.CursorX, f.CursorY = 0, 0
	b := reviewBounds{w: min(68, max(1, f.Width-3))}
	inner := max(1, b.w-4)
	var body []string
	if r.Body != "" {
		body = Wrap(r.Body, inner)
	}
	count := max(1, len(r.Options))
	current := min(max(0, r.Selection), count-1)
	editing := r.Input != nil && current == count-1 && !r.List
	if !r.List && !editing && len(r.Options) > 0 {
		label := r.Options[current]
		if strings.Contains(label, "\n") || textLine(label, normal).width() > b.w-6 {
			body = append(body, Wrap(label, inner)...)
		}
	}
	gap := min(1, len(body))
	b.h = min(f.Height, 5+len(body)+gap+count)
	b.x, b.y = (f.Width+1-b.w)/2, (f.Height-b.h)/2
	// Release decorative rows before removing any content in a small window.
	headerRows := min(1, b.h-1)
	b.count = min(count, max(1, b.h-headerRows-gap))
	free := max(0, b.h-headerRows-b.count-len(body))
	b.titleY = min(free, 1)
	bodyY := headerRows + b.titleY + min(1, max(0, free-1))
	bodyHeight := min(len(body), max(0, b.h-bodyY-b.count))
	b.optionsY = bodyY + bodyHeight + min(gap, max(0, free-2))
	b.first = max(0, current-b.count+1)
	f.ReviewBodyHeight = bodyHeight
	f.ReviewMaxOffset = len(body) - bodyHeight
	offset := min(max(0, r.Offset), f.ReviewMaxOffset)

	front := make([]line, b.h)
	st := visualStyle(modalBase)
	if headerRows > 0 {
		front[b.titleY] = b.heading(r, t)
	}
	for i := 0; i < bodyHeight; i++ {
		marker := "  "
		if i == 0 && offset > 0 {
			marker = t.symbol("↑ ", "^ ")
		}
		if i == bodyHeight-1 && offset < f.ReviewMaxOffset {
			marker = t.symbol("↓ ", "v ")
		}
		front[bodyY+i] = joined(textLine(marker, st), textLine(body[offset+i], style{fg: stateMain, bg: modalBase, bold: true}))
	}
	for i := 0; i < b.count; i++ {
		index := b.first + i
		focused := index == current
		y := b.optionsY + i
		label := "入力"
		if len(r.Options) > 0 {
			label = r.Options[index]
		}
		if editing && focused {
			prefix := reviewSpaces(2, st)
			if len(r.Options) > 0 {
				prefix = joined(reviewSpaces(1, st), textLine(t.symbol("▌ ", "> "), style{fg: stateYou, bg: modalFocus}))
			}
			field, col := reviewInput(t, max(1, b.w-2-prefix.width()), r.Input, label)
			front[y] = joined(prefix, field)
			f.CursorX = min(max(0, f.Width-1), b.x+prefix.width()+col)
			f.CursorY = b.y + y
			f.HideCursor = f.Width == 0
		} else if b.w < 6 {
			front[y] = textLine(label, st).clip(b.w)
		} else {
			marker := " "
			if i == 0 && b.first > 0 {
				marker = t.symbol("↑", "^")
			}
			if i == b.count-1 && index < count-1 {
				marker = t.symbol("↓", "v")
			}
			front[y] = joined(textLine(marker, st), reviewChoice(t, b.w-1, focused, label)[1:])
		}
	}
	f.ReviewHit = b.hit
	for y := 0; y < f.Height; y++ {
		var row, face line
		if y < len(rows) {
			row = rows[y].clip(f.Width)
		}
		if y >= b.y && y < b.y+b.h {
			face = front[y-b.y].clip(b.w)
			face = joined(face, reviewSpaces(b.w-face.width(), st))
		}
		f.Lines = append(f.Lines, reviewOverlay(row, face, b.x).clip(f.Width).paint(t))
	}
}
