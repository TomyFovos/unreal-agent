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

// Show the lines around the insertion point without scrolling the question.
func reviewInput(t Theme, w, limit int, e *Editor, placeholder string) ([]line, int, int) {
	st := visualStyle(modalFocus)
	prefix := textLine(t.symbol("› ", "> "), style{fg: stateYou, bg: st.bg}).clip(max(0, w-1))
	text := st
	text.reverse = e.Selected
	parts, row, col := editorLines(e.Text(), e.cursor, max(1, w-prefix.width()-1), text)
	if len(e.data) == 0 {
		parts[0] = textLine(placeholder, style{fg: dimColor, bg: st.bg})
	}
	start := max(0, row-limit+1)
	rows := parts[start:min(len(parts), start+limit)]
	for i, part := range rows {
		mark := prefix
		if i > 0 {
			mark = reviewSpaces(prefix.width(), st)
		}
		field := joined(mark, part).clip(w)
		rows[i] = joined(field, reviewSpaces(w-field.width(), st))
	}
	return rows, row - start, min(w-1, prefix.width()+col)
}

type reviewBounds struct {
	x, y, w, h                                 int
	titleY, closeX, closeEnd, enterX, enterEnd int
	optionsY, first, count, extra              int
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
	case x > 0 && x < b.w-1 && y >= b.optionsY && y < b.optionsY+b.count+b.extra:
		return "option", b.first + min(y-b.optionsY, b.count-1)
	}
	return "", 0
}

func (b *reviewBounds) heading(r *reviewView, t Theme, start, visible, total int) line {
	st := visualStyle(modalBase)
	fg := modalWarn
	shortcut, action := "Ctrl+Enter", "送信"
	closeKey := textLine("Esc 閉じる", st)
	var newline line
	if r.List {
		fg = stateMain
		shortcut, action = "Enter", "開く"
	} else if r.Input != nil {
		newline = textLine("   Enter 改行", st)
	}
	enterKey := textLine(shortcut+" "+action, st)
	title := textLine(r.Title, style{fg: fg, bg: modalBase, bold: true})
	inset := min(2, b.w/8)
	space := b.w - 2*inset
	if visible > 0 && total > visible {
		for _, hint := range []string{"PgUp/PgDn  ", ""} {
			position := textLine(fmt.Sprintf("   %s%d-%d/%d", hint, start+1, start+visible, total), st)
			if title.width()+position.width()+closeKey.width()+newline.width()+enterKey.width()+4 <= space {
				title = joined(title, position)
				break
			}
		}
	}
	if closeKey.width()+newline.width()+enterKey.width()+title.width()+4 > space {
		closeKey, enterKey = textLine("Esc", st), textLine(shortcut, st)
	}
	if closeKey.width()+newline.width()+enterKey.width()+title.width()+4 > space {
		newline = nil
	}
	if closeKey.width()+enterKey.width()+min(6, title.width())+4 > space {
		return joined(reviewSpaces(inset, st), title.clip(space))
	}
	b.enterEnd = b.w - inset
	b.enterX = b.enterEnd - enterKey.width()
	b.closeEnd = b.enterX - 3 - newline.width()
	b.closeX = b.closeEnd - closeKey.width()
	title = title.clip(b.closeX - inset - 1)
	return joined(reviewSpaces(inset, st), title, reviewSpaces(b.closeX-inset-title.width(), st), closeKey, newline, reviewSpaces(3, st), enterKey)
}

// The modal has a different width from the conversation. Keep one layout
// while it is open, independent of changes to the answer or background.
type reviewPage struct {
	cachedDraft
	width int
}

func (r *reviewView) questionPage(screen int, t Theme) (int, []bodyLine) {
	room := max(1, screen-3)
	const compact = 68
	if r.Body == "" {
		return min(compact, room), nil
	}
	// Use the space normally available to the conversation and its gutter.
	// Short questions keep their old size, even on very wide terminals.
	chat, gap, _ := defaultSplitWidths(screen)
	limit := min(room, 4+max(chatReadingColumns, min(chat+gap, 2*chatReadingColumns)))
	key := draftKey{text: r.Body, width: limit, plain: t.Plain, noColor: t.NoColor, ascii: t.ASCII, unsafeLinks: true}
	if r.page != nil && r.page.key == key {
		return r.page.width, r.page.rows
	}
	rows := entryBody(Entry{Role: "agent", Text: r.Body, UnsafeLinks: true}, max(1, limit-4), t)
	width := compact
	for _, row := range rows {
		width = max(width, row.text.width()+4)
	}
	width = min(width, limit)
	if r.page != nil {
		*r.page = reviewPage{cachedDraft: cachedDraft{key: key, rows: rows}, width: width}
	}
	return width, rows
}

// Reuse one row for visible Markdown. Table separators may share glyphs
// across rows, so never change the styles in the cached layout itself.
func reviewBodyRow(dst line, row bodyLine, t Theme, above, below bool) line {
	marker := "  "
	if row.seam != "" {
		marker = row.seam + " "
	}
	if above {
		marker = t.symbol("↑ ", "^ ")
	}
	if below {
		marker = t.symbol("↓ ", "v ")
	}
	dst = append(dst[:0], textLine(marker, visualStyle(modalBase))...)
	dst = append(dst, row.text...)
	for i := range dst {
		dst[i].style.bg = modalBase
		if dst[i].style.fg == colorNone {
			dst[i].style.fg = stateMain
		}
	}
	return dst
}

// Keep the options and the answer editor pinned as the user pages through a
// long question. Large lists follow Selection independently from that offset.
func (f *Frame) paintReview(rows []line, u UIState) {
	r, t := u.Review, u.Theme
	t.Hyperlinks = false
	f.HideCursor = true
	f.CursorX, f.CursorY = 0, 0
	width, body := r.questionPage(f.Width, t)
	b := reviewBounds{w: width}
	inner := max(1, b.w-4)
	count := max(1, len(r.Options))
	current := min(max(0, r.Selection), count-1)
	editing := r.Input != nil && current == count-1 && !r.List
	if !r.List && !editing && len(r.Options) > 0 {
		label := r.Options[current]
		if strings.Contains(label, "\n") || textLine(label, normal).width() > b.w-6 {
			// The option is shown verbatim, as it will be submitted.
			body = append(body[:len(body):len(body)], entryBody(Entry{Text: label, UnsafeLinks: true}, inner, t)...)
		}
	}
	st := visualStyle(modalBase)
	var prefix line
	var fields []line
	var cursorRow, cursorCol int
	if editing {
		prefix = reviewSpaces(2, st)
		label := "入力"
		if len(r.Options) > 0 {
			prefix = joined(reviewSpaces(1, st), textLine(t.symbol("▌ ", "> "), style{fg: stateYou, bg: modalFocus}))
			label = r.Options[current]
		}
		limit := max(1, min(6, f.Height/4))
		fields, cursorRow, cursorCol = reviewInput(t, max(1, b.w-2-prefix.width()), limit, r.Input, label)
		b.extra = len(fields) - 1
	}
	gap := min(1, len(body))
	// Add one spacer per additional row, inside first and then outside.
	// Growing the terminal must not suddenly hide lines of the question.
	height, padding := f.Height, 0
	if len(body) > 0 {
		padding = min(6, max(0, height-14))
		height -= max(0, padding-4)
	}
	b.h = min(height, 5+len(body)+gap+count+b.extra)
	b.x, b.y = (f.Width+1-b.w)/2, (f.Height-b.h)/2
	headerRows := min(1, b.h-1)
	space := b.h - headerRows - b.extra
	// Leave room for the question even when there are many choices.
	reserve := min(len(body), max(1, space/2))
	padding = min(padding, 4, max(0, space-reserve-1))
	b.count = min(count, max(1, space-reserve-padding))
	free := max(padding, space-b.count-len(body))
	b.titleY = min(free, 1)
	bodyY := headerRows + b.titleY + min(1, max(0, free-1))
	bodyHeight := min(len(body), max(0, space-b.count-free))
	b.optionsY = bodyY + bodyHeight + min(gap, max(0, free-2))
	b.first = max(0, current-b.count+1)
	f.ReviewBodyHeight = bodyHeight
	f.ReviewMaxOffset = len(body) - bodyHeight
	offset := min(max(0, r.Offset), f.ReviewMaxOffset)

	front := make([]line, b.h)
	if headerRows > 0 {
		front[b.titleY] = b.heading(r, t, offset, bodyHeight, len(body))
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
			for j, field := range fields {
				front[y+j] = joined(prefix, field)
			}
			f.CursorX = min(max(0, f.Width-1), b.x+prefix.width()+cursorCol)
			f.CursorY = b.y + y + cursorRow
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
	fill := reviewSpaces(b.w, st)
	scratch := make(line, 0, b.w)
	for y := 0; y < f.Height; y++ {
		var row, face line
		if y < len(rows) {
			row = rows[y].clip(f.Width)
		}
		if y >= b.y && y < b.y+b.h {
			face = front[y-b.y]
			if i := y - b.y - bodyY; i >= 0 && i < bodyHeight {
				scratch = reviewBodyRow(scratch, body[offset+i], t, i == 0 && offset > 0, i == bodyHeight-1 && offset < f.ReviewMaxOffset)
				face = scratch
			}
			face = face.clip(b.w)
			face = append(face, fill[:b.w-face.width()]...)
		}
		f.Lines = append(f.Lines, reviewOverlay(row, face, b.x).clip(f.Width).paint(t))
	}
}
