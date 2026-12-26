package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// A viewport is positional. Selection, expansion and scroll anchoring belong
// to stable child identities, never to the mutable row or column number.
type cardUI struct {
	selected     session.ID
	folded       map[session.ID]bool
	anchor       cardAnchor
	detailOffset int
	request      string
}
type cardAnchor struct {
	id            session.ID
	offset, delta int
	view          ViewMode
}
type cardRect struct{ x, y, w, h int }

func (r cardRect) contains(x, y int) bool { return x >= r.x && x < r.x+r.w && y >= r.y && y < r.y+r.h }

type cardHit struct {
	cardRect
	id   session.ID
	fold bool
}
type cardLayout struct {
	hits      []cardHit
	first     cardAnchor
	overlay   cardRect
	detailMax int
	pageRows  int
}

func (f *Frame) addCard(r cardRect, id session.ID, fold bool) {
	if r.w > 0 && r.h > 0 {
		f.hits = append(f.hits, cardHit{r, id, fold})
	}
}
func (f Frame) cardAt(k Key) (cardHit, bool) {
	for _, hit := range f.hits {
		if hit.contains(k.MouseX-1, k.MouseY-1) {
			return hit, true
		}
	}
	return cardHit{}, false
}

type cardPlacement struct {
	cardRect
	i      int
	face   uint8
	final  bool
	alert  int
	folded bool
}

// Bind descendants to the parent before laying out columns. Omit collapsed
// descendants without losing an approval or failure in a nested branch.
func arrangeCards(cards []workCard, u UIState, w, h int, split bool) ([]cardPlacement, int) {
	var placements []cardPlacement
	gap := 2
	if w == 119 {
		gap = 1
	}
	if w >= 145 {
		gap = 4
	}
	columns := max(1, (w-2+gap)/(27+gap))
	if w < 60 {
		columns = 1
	}
	roots := 0
	for i := 1; i < len(cards); i++ {
		if cards[i].depth == 0 {
			roots++
		}
	}
	columns = min(columns, max(1, roots))
	groupWidth := min(50, max(1, (w-2-(columns-1)*gap)/columns))
	if columns == 1 && w < 30 {
		groupWidth = w
	}
	start := (w - columns*groupWidth - (columns-1)*gap) / 2
	top, base, total, col := 0, 0, 0, -1
	x := 0
	for i := 1; i < len(cards); i++ {
		c := cards[i]
		if !split && (col < 0 || c.depth == 0) {
			col++
			if col == columns {
				col = 0
				base = total + 2
			}
			top = base
			x = start + col*(groupWidth+gap)
		}
		p := cardPlacement{i: i, folded: c.lead && u.folded[c.id]}
		if split {
			p.x = min(c.depth*2, max(0, w-30))
			p.w, p.h = w-p.x, 1
			p.face = splitWorker
			if c.lead {
				p.face = splitLead
				if h >= 28 {
					top++
					p.face = splitLeadTall
					p.h = 2
				}
			}
		} else {
			p.w, p.x = groupWidth, x
			p.h, p.face = 3, boardWorker
			if c.depth == 0 {
				p.face = boardLead
				if c.lead {
					p.h = 2
				}
			} else {
				indent := min(3+2*(c.depth-1), max(0, groupWidth-20))
				p.x += indent
				p.w -= indent
			}
		}
		p.y = top
		top += p.h
		if p.folded {
			for i+1 < len(cards) && cards[i+1].depth > c.depth {
				i++
				if state := cards[i].alertState(); state == stateFailed || p.alert == 0 && state == stateApproval {
					p.alert = i
				}
			}
			if !split {
				top += 2
			}
		}
		p.final = i+1 == len(cards) || cards[i+1].depth < c.depth
		placements = append(placements, p)
		total = max(total, top)
		if !split {
			top++
			if h >= 28 && c.depth > 0 {
				top += 2
			}
		}
	}
	return placements, total
}

func cardJoin(dest line, x int, part line) line {
	if x < 0 || x < dest.width() {
		return dest
	}
	return append(append(dest, reviewSpaces(x-dest.width(), normal)...), part...)
}
func rootCardRows(c workCard, w int, t Theme, split bool) []line {
	speed, hit := c.listRates(t)
	metric := speed + " " + hit
	metricWidth := max(15, uniseg.StringWidth(metric))
	mark, label, ink := c.marker(t)
	name := c.short
	if name == "" && label != "作業中" {
		name = label
	}
	teams := c.teams
	a := cardRow(w, modalBase, t)
	if split {
		b := cardRow(w, modalBase, t)
		for _, p := range []*cardLine{&a, &b} {
			p.put(0, 1, t.symbol("▌", "|"), stateMain)
		}
		a.put(1, 8, "メイン", stateMain)
		a.put(9, 12, mark, ink)
		a.put(12, w-2-metricWidth, name, stateMain)
		a.right(w-1, metric, modalBase)
		end := w - 2 - uniseg.StringWidth(teams)
		b.put(1, end, c.listModel(t, end-1), modalBase)
		b.right(w-1, teams, modalBase)
		return []line{a.done(), b.done()}
	}
	end := w - 2 - metricWidth
	a.put(1, 8, "メイン", stateMain)
	if w >= 32 {
		a.put(9, 10, t.symbol("│", "|"), dimColor)
		a.put(12, 15, mark, ink)
		a.put(15, min(end, 32), name, stateMain)
	}
	if w >= 78 {
		a.put(34, min(end, 65), teams, modalBase)
	}
	model := c.listModel(t, min(30, end-a.at-3))
	if model != "" {
		a.right(end-1, model, modalBase)
	}
	a.right(w-1, metric, modalBase)
	return []line{a.done()}
}

func cardLegend(w int, t Theme) line {
	var l line
	for _, c := range []workCard{{cardFace: cardFace{resting: true}}, {state: stateWorking}, {state: stateQueued}, {state: stateApproval}, {cardFace: cardFace{retry: true}}, {state: stateFailed}} {
		sym, label, ink := c.marker(t)
		if c.state == stateQueued {
			label = "待機"
		}
		l = joined(l, textLine(" "+sym+" ", visualStyle(ink)), textLine(label+"  ", visualStyle(dimColor)))
	}
	if l.width()+18 <= w {
		l = cardJoin(l, w-17, textLine("カード選択で詳細", visualStyle(dimColor)))
	}
	return l.clip(w)
}

func (f *Frame) cardPane(o OrchestrationSnapshot, u UIState, w, h int, split bool) ([]line, int, int) {
	if w < 1 || h < 1 || len(o.cards) == 0 {
		return nil, 0, 0
	}
	cards := o.cards
	baseX := 0
	if split {
		baseX = f.ConversationWidth + 3
	}
	baseY := f.OrchestrationY
	rows := make([]line, h)
	main := cards[0]
	// Keep exactly one live indication. Elapsed time belongs on /analyze.
	if main.foreground && main.state == stateWorking && !main.retry && main.now != "" {
		phase := main.now
		if n := strings.LastIndexByte(phase, ' '); n >= 0 {
			if _, err := time.ParseDuration(phase[n+1:]); err == nil {
				phase = phase[:n]
			}
		}
		main.short = u.Theme.spinner(u.Now.UnixMilli()) + " " + phase
	}
	root := rootCardRows(main, w, u.Theme, split)
	n := min(h, len(root))
	copy(rows, root[:n])
	f.addCard(cardRect{baseX, baseY, w, n}, cards[0].id, false)
	top := n
	if !split && h >= 7 {
		top++
	}
	bottom := h
	if !split && h >= 10 {
		bottom--
		rows[bottom] = cardLegend(w, u.Theme)
	}
	if top >= bottom {
		return rows, 0, 0
	}
	placed, total := arrangeCards(cards, u, w, h, split)
	overflow := total > bottom-top
	if overflow && bottom-top > 1 {
		bottom--
	}
	f.pageRows = bottom - top
	maxOffset := max(0, total-f.pageRows)
	offset := u.OrchestrationScroll
	if a := u.cardUI.anchor; a.id != "" && a.view == f.View && offset == a.offset && offset > 0 {
		for _, p := range placed {
			if cards[p.i].id == a.id {
				offset = p.y + a.delta
				break
			}
		}
	}
	offset = min(max(0, offset), maxOffset)
	hidden, above := 0, 0
	for _, p := range placed {
		y := top + p.y - offset
		c := cards[p.i]
		if y >= bottom {
			hidden++
			continue
		}
		if y+p.h <= top {
			above++
		}
		if !split && p.folded && y+p.h+1 >= top && y+p.h+1 < bottom {
			index := y + p.h + 1
			label, role := "配下を非表示", dimColor
			if p.alert > 0 {
				child := cards[p.alert]
				mark, _, ink := child.marker(u.Theme)
				label, role = mark+" "+child.short, ink
				f.addCard(cardRect{baseX + p.x + 1, baseY + index, p.w - 1, 1}, child.id, false)
			}
			rows[index] = cardJoin(rows[index], p.x+1, textLine(tail(label, p.w-1, u.Theme), visualStyle(role)))
		}
		if y+p.h <= top {
			continue
		}
		if f.first.id == "" && offset > 0 {
			f.first = cardAnchor{id: c.id, offset: offset, delta: offset - p.y, view: f.View}
		}
		c.face, c.folded = p.face, p.folded
		if p.alert > 0 {
			c.alert = cards[p.alert].alertState()
		}
		// These values have no effect on the list and should not invalidate its
		// cached glyphs while a clock ticks or the activity window moves.
		c.elapsed, c.stats, c.activity = "", "", [10]int{}
		if p.face == splitWorker || p.face == splitLead {
			c.now, c.nowModelBytes, c.modelPhase = "", 0, ""
		}
		block := cardRows(c, p.w, u, false)
		from, to := max(top, y), min(bottom, y+p.h)
		if !split && c.depth > 0 && p.x >= 2 {
			branch := u.Theme.symbol("├─", "+-")
			if p.final {
				branch = u.Theme.symbol("└─", "+-")
			}
			gap := 1
			if h >= 28 && p.i > 1 && cards[p.i-1].depth == c.depth {
				gap = 3
			}
			for at := max(top, y-gap); at < to; at++ {
				seg := u.Theme.symbol("│", "|")
				if at == y {
					seg = branch
				} else if p.final && at > y {
					continue
				}
				rows[at] = cardJoin(rows[at], p.x-2, textLine(seg, visualStyle(dimColor)))
			}
		}
		for at := from; at < to; at++ {
			rows[at] = cardJoin(rows[at], p.x, block[at-y])
		}
		if c.lead {
			// The rendered toggle determines its own target, including compact widths.
			target := c.slotMark(u.Theme)
			x := 0
			if from == y {
				for _, g := range block[0] {
					if g.text == target && g.style.fg == stateRun {
						f.addCard(cardRect{baseX + p.x + x, baseY + y, g.width, 1}, c.id, true)
						break
					}
					x += g.width
				}
			}
		}
		f.addCard(cardRect{baseX + p.x, baseY + from, p.w, to - from}, c.id, false)
	}
	if overflow && bottom < h && bottom > top {
		msg := fmt.Sprintf("%s %d件   %s %d件", u.Theme.symbol("↑", "^"), above, u.Theme.symbol("↓", "v"), hidden)
		rows[bottom] = textLine(tail(msg, w, u.Theme), visualStyle(dimColor))
	}
	return rows, offset, maxOffset
}
