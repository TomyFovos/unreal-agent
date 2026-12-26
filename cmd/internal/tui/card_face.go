package tui

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/markdown"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// All card data is derived at projection time. Display strings are never
// identifiers: a retry or a second task with the same title keeps its own ID.
type cardFace struct {
	face                                           uint8
	parent                                         session.ID
	short, briefModel, speed, hit, context, reason string
	slots, teams, delegatedTask                    string
	contextWindow                                  int64
	retry, resting, lead, folded                   bool
	alert                                          visualState
}

const (
	splitWorker uint8 = iota + 1
	splitLead
	splitLeadTall
	boardLead
	boardWorker
)

func cardName(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return "作業"
	}
	// Older briefs predate the title hint. Preserve existing short names and
	// technical identifiers. Select the subject and final action for long titles.
	if uniseg.StringWidth(title) <= 16 {
		return title
	}
	var chars []rune
	for _, r := range title {
		if unicode.Is(unicode.Han, r) {
			chars = append(chars, r)
		}
	}
	if len(chars) >= 4 {
		if len(chars) > 8 {
			chars = append(chars[:6], chars[len(chars)-2:]...)
		}
		return string(chars)
	}
	return title
}

func cardContextInput(r viewer.Row) (int64, bool) {
	if r.LastContext.Known {
		return r.LastContext.Input, r.LastContext.Input >= 0
	}
	u := r.LastUsage
	return u.Input, u.Known && u.Input >= 0 && !slices.Contains(u.Unknown, llm.UsageInput)
}

func childFace(s Snapshot, r viewer.Row, names ...map[string]string) cardFace {
	p := cardFace{retry: r.ModelPhase == host.ModelRetrying && childVisualState(r, s) == stateWorking, parent: r.ParentID, short: cardName(childTitle(r)), lead: r.Layer == "lead"}
	if r.Selection != nil {
		sel := *r.Selection
		sel.Effort = ""
		r.Selection = &sel
		full, compact := cardModelLabels(r, names...)
		p.briefModel = full
		if compact != "" {
			p.briefModel = compact
		}
	}
	if r.OutputTPSKnown || r.OutputTPS > 0 {
		p.speed = fmt.Sprintf("%.0f", r.OutputTPS)
	}
	if ratio, ok := r.Usage.CacheRatio(); ok {
		p.hit = fmt.Sprintf("%.1f%%", 100*ratio)
	}
	if n, known := cardContextInput(r); known {
		p.context = roundedNumber(n)
	}
	p.contextWindow = r.LastContext.Window
	if p.contextWindow <= 0 && r.Selection != nil {
		p.contextWindow = r.Selection.ContextWindow
	}
	switch {
	case !s.Connected:
		p.reason = "接続が切れています"
	case r.NeedsResync:
		p.reason = "状態を更新中"
	case r.Failure != "" || r.Problem != "":
		p.reason = "エラー"
	case r.ParentApprovalPending:
		p.reason = "親の承認待ち"
	}
	return p
}

func mainFace(s Snapshot, r viewer.Row, names ...map[string]string) cardFace {
	p := childFace(s, r, names...)
	p.short = ""
	p.contextWindow = s.CurrentContextWindow()
	// The board must never publish a conversation body. A brief assigned to
	// this session can supply a title; otherwise use the current activity.
	if r.Label != "" {
		p.short = cardName(childTitle(r))
	}
	if ratio, ok := s.CacheTotal.CacheRatio(); ok {
		p.hit = fmt.Sprintf("%.1f%%", 100*ratio)
	}
	if stats := currentStatistics(s); stats != nil {
		if speed, ok := stats.OutputTPS(); ok {
			p.speed = fmt.Sprintf("%.0f", speed)
		}
		if input, ok := stats.ContextInput(); ok {
			p.context = roundedNumber(input)
		}
	}
	p.resting = !mainBusy(s)
	p.retry = s.Progress != nil && s.Progress.Mode == "streaming" && s.Progress.Attempt > 1 && s.Progress.Text == "" && !s.Progress.Done
	return p
}

type cardCapacity struct {
	n       int
	limits  map[string]int
	unknown bool
}

func (a *cardCapacity) add(r viewer.Row, c workCard, perParent bool) {
	if c.state != stateQueued && c.state != stateUnknown && !c.state.ended() {
		a.n++
	}
	limit := r.PurposeMaxActive
	// A shared cap is not this parent's allocation. With no recorded
	// per-parent cap we can only report how many children are active.
	if perParent {
		limit = r.PurposeMaxPerParent
	}
	if limit <= 0 || r.PurposeID == "" || c.state == stateUnknown {
		a.unknown = true
		return
	}
	if a.limits == nil {
		a.limits = make(map[string]int)
	}
	if old := a.limits[r.PurposeID]; old != 0 && old != limit {
		a.unknown = true
	}
	a.limits[r.PurposeID] = limit
}
func (a cardCapacity) text() string {
	if a.unknown || len(a.limits) == 0 {
		return fmt.Sprintf("%d人", a.n)
	}
	n := 0
	for _, limit := range a.limits {
		n += limit
	}
	return fmt.Sprintf("%d/%d", a.n, n)
}
func countCardSlots(cards []workCard, rows []viewer.Row) {
	byID := make(map[session.ID]int, len(cards))
	for i, c := range cards {
		byID[c.id] = i
	}
	var leads, workers cardCapacity
	per := make(map[int]*cardCapacity)
	for i := 1; i < len(cards); i++ {
		c := &cards[i]
		if j, ok := byID[c.parent]; ok && j > 0 && j < i {
			cards[j].lead = true
			if per[j] == nil {
				per[j] = &cardCapacity{}
			}
			per[j].add(rows[i], *c, true)
		}
	}
	for i := 1; i < len(cards); i++ {
		c := &cards[i]
		if c.lead {
			leads.add(rows[i], *c, false)
		} else {
			workers.add(rows[i], *c, false)
		}
		if a := per[i]; a != nil {
			c.slots = a.text()
		}
	}
	if len(cards) > 1 {
		cards[0].teams = "統括 " + leads.text() + "   作業者 " + workers.text()
	}
}

// A live projection can report an error before its parent observes an
// operation ending. Signal the issue without prematurely releasing a slot.
func (c workCard) alertState() visualState {
	if c.reason == "エラー" {
		return stateFailed
	}
	return c.state
}

func (c workCard) marker(t Theme) (string, string, colorRole) {
	symbol, label, ink := "▶", "作業中", stateRun
	switch {
	case c.reason == "状態を更新中" || c.reason == "接続が切れています":
		symbol, label, ink = "—", c.reason, dimColor
	case c.reason == "エラー":
		symbol, label, ink = "!", "要対応", stateBad
	case c.retry:
		symbol, label, ink = "↻", "再試行中", stateMain
	case c.stalled:
		symbol, label, ink = "❚❚", c.now, dimColor
	case c.resting:
		symbol, label, ink = "○", "通常", stateMain
	default:
		switch c.state {
		case stateApproval:
			symbol, label, ink = "?", "承認待ち", modalWarn
		case stateFailed:
			symbol, label, ink = "!", "要対応", stateBad
		case stateUsageWait:
			symbol, label, ink = "❚❚", "利用上限待ち", dimColor
		case stateQueued:
			symbol, label, ink = "❚❚", "順番待ち", dimColor
		case stateCanceling:
			symbol, label, ink = "❚❚", "停止処理中", dimColor
		case stateStarting:
			symbol, label, ink = "○", "起動中", stateMain
		case stateEnded:
			symbol, label, ink = "❚❚", "停止済み", dimColor
		case stateUnknown:
			symbol, label, ink = "—", "状態不明", dimColor
		}
	}
	if c.main && ink == stateRun {
		ink = stateMain
	}
	if t.ASCII {
		switch symbol {
		case "○":
			symbol = "o"
		case "▶":
			symbol = ">"
		case "❚❚":
			symbol = "||"
		case "↻":
			symbol = "R"
		case "—":
			symbol = "-"
		}
	}
	return symbol, label, ink
}

func (c workCard) note(t Theme, width int) string {
	if c.reason != "" {
		return c.reason
	}
	_, label, _ := c.marker(t)
	if c.state != stateWorking && c.state != stateUsageWait || c.stalled || c.retry {
		return label
	}
	now := c.now
	if c.nowModelBytes > 0 && !t.Plain {
		i := len(now) - c.nowModelBytes
		now = now[:i] + markdown.Preview(terminaltext.Clean(now[i:]), max(1, width), false)
	}
	if c.modelPhase != "" {
		phase := "考え中"
		if c.modelPhase == host.ModelStreaming {
			phase = "生成中"
		}
		if now != "" {
			phase += " / " + now
		}
		return phase
	}
	if now == "" {
		return label
	}
	return now
}

// Strip a leading work-item number from the overview only. In particular
// "UI-UX XY-2b Go移行" keeps its project name, and technical names such as
// UTF-8, SHA-256 and a ticket referenced later in a title remain intact.
var taskNumberPrefix = regexp.MustCompile(`^([A-Z]{2,3}-[A-Z]{2,3} +)?[A-Z]{2}-[0-9]{1,3}[a-z][0-9]?( +|$)`)

func leadTaskTitle(title string) string {
	if match := taskNumberPrefix.FindStringSubmatchIndex(title); match != nil {
		if match[1] == len(title) {
			return ""
		}
		return title[:max(0, match[3])] + title[match[1]:]
	}
	return title
}

func (c workCard) listNote(t Theme, width int) string {
	if !c.lead || c.state != stateWorking || c.reason != "" || c.stalled || c.retry {
		return c.note(t, width)
	}
	if task := leadTaskTitle(c.delegatedTask); task != "" {
		return task
	}
	return leadTaskTitle(c.title)
}

func (c workCard) rates() (string, string) {
	speed := ""
	// U+EC4A in the specimen is a private glyph from its embedded font.
	// The detail view always uses the portable unit.
	if c.speed != "" {
		speed = c.speed + " t/s"
	}
	return speed, c.hit
}

// Only the desktop bridge can verify the installed private-use glyph.
var singleCellMeter = os.Getenv("UE_AGENT_CARD_METER_WIDTH") == "1"

func (c workCard) listRates(t Theme) (string, string) {
	speed, hit := c.rates()
	if c.speed != "" && singleCellMeter && !t.ASCII && !t.Plain {
		speed = " \uec4a" + c.speed
	}
	// Reserve 100.0% even before the first sample, keeping speed anchored.
	return speed, fmt.Sprintf("%6s", hit)
}

func (c workCard) listModel(t Theme, n int) string {
	model := c.model
	if c.compactModel != "" {
		model = c.compactModel
	}
	if uniseg.StringWidth(model) > n && c.briefModel != "" {
		model = c.briefModel
	}
	return middle(strings.ReplaceAll(model, " · ", t.symbol("·", "/")), max(0, n), t)
}
func (c workCard) slotMark(t Theme) string {
	if c.folded {
		return t.symbol("＋", "+")
	}
	return t.symbol("－", "-")
}
func (c workCard) alertMark() (string, colorRole) {
	if c.alert == stateFailed {
		return "!", stateBad
	}
	if c.alert == stateApproval {
		return "?", modalWarn
	}
	return "", dimColor
}

// Build from left to right; partial wide characters never change the next
// column's position. Widths and event coordinates are terminal cells.
type cardLine struct {
	data      line
	width, at int
	bg        colorRole
	theme     Theme
}

func cardRow(w int, bg colorRole, t Theme) cardLine {
	return cardLine{width: w, bg: bg, theme: t, data: make(line, 0, w)}
}
func (b *cardLine) pad(x int) {
	for b.at < min(b.width, x) {
		b.data = append(b.data, glyph{text: " ", width: 1, style: style{fg: colorDefault, bg: b.bg}})
		b.at++
	}
}
func (b *cardLine) put(x, end int, s string, ink colorRole) {
	if s == "" || b.at > x || x >= min(end, b.width) {
		return
	}
	b.pad(x)
	s = tail(s, min(end, b.width)-x, b.theme)
	b.data = append(b.data, textLine(s, style{fg: ink, bg: b.bg})...)
	b.at += uniseg.StringWidth(s)
}
func (b *cardLine) right(end int, s string, ink colorRole) {
	b.put(max(b.at, end-uniseg.StringWidth(s)), end, s, ink)
}
func (b *cardLine) done() line { b.pad(b.width); return b.data }

func compactCardRows(c workCard, w int, t Theme) []line {
	mark, _, ink := c.marker(t)
	nameInk := stateMain
	if ink == modalWarn || ink == stateBad {
		nameInk = ink
	}
	speed, hit := c.listRates(t)
	bg := cardColor
	if c.lead || c.face == boardLead {
		bg = modalBase
	}
	a := cardRow(w, bg, t)
	b := cardRow(w, bg, t)
	if c.face == boardLead || c.face == boardWorker {
		start := 1
		if c.lead {
			a.put(1, 4, c.slotMark(t), stateRun)
			start = 4
		}
		a.put(start, start+3, mark, ink)
		end := w - 1
		if c.slots != "" {
			end -= uniseg.StringWidth(c.slots) + 1
		}
		a.put(start+3, end, c.short, nameInk)
		a.right(w-1, c.slots, modalBase)
		metric := speed + " " + hit
		if w < 32 {
			metric = strings.Replace(speed, " t/s", "t/s", 1) + " " + hit
		}
		right := w
		if w > 26 {
			right--
		}
		left := 1
		if c.face == boardLead && c.lead {
			left = 4
		}
		// Keep the same model variant while samples come and go. Allow
		// three-digit speeds and a full 100.0% even before the first sample.
		metricWidth := 15
		if w < 32 {
			metricWidth = 13
		}
		budget := right - max(metricWidth, uniseg.StringWidth(metric)) - 1 - left
		if uniseg.StringWidth(c.briefModel) > budget && w < 30 {
			budget += left
			left = 0
		}
		b.put(left, left+budget, c.listModel(t, budget), dimColor)
		b.right(right, metric, modalBase)
		out := []line{a.done(), b.done()}
		if c.face == boardWorker || !c.lead {
			note := cardRow(w, bg, t)
			if nameInk == stateMain {
				nameInk = dimColor
			}
			note.put(1, w, c.listNote(t, w-1), nameInk)
			out = append(out, note.done())
		}
		return out
	}
	stripe := t.symbol("▌", "|")
	a.put(0, 1, stripe, ink)
	a.put(2, 5, mark, ink)
	end := w - 1
	hitWidth := max(6, uniseg.StringWidth(hit))
	speedWidth := 7
	if w < 49 {
		speed = strings.Replace(speed, " t/s", "t/s", 1)
		speedWidth = 6
		end = w
	}
	vEnd := end - hitWidth - 1
	modelEnd := vEnd - max(speedWidth, uniseg.StringWidth(speed)) - 1
	// Anchor all models in the same column, allowing a compact effort-free
	// variant when eight kanji and a three-digit speed share the narrow rail.
	x := min(24-c.depth*2, modelEnd-min(11, uniseg.StringWidth(c.briefModel)))
	x = max(min(13, modelEnd-1), x)
	if c.lead {
		x = max(x, min(22-c.depth*2, modelEnd))
		foldAt := x - 3
		slots := c.slots
		issue, col := c.alertMark()
		labelEnd := foldAt - 1
		if slots != "" {
			labelEnd -= uniseg.StringWidth(slots) + 1
		}
		a.put(5, labelEnd, c.short, nameInk)
		if slots != "" {
			a.right(foldAt-1, slots, modalBase)
		}
		a.put(foldAt-1, foldAt, issue, col)
		a.put(foldAt, x, c.slotMark(t), stateRun)
	} else {
		a.put(5, x-1, c.short, nameInk)
	}
	a.put(x, modelEnd, c.listModel(t, modelEnd-x), dimColor)
	a.right(vEnd, speed, modalBase)
	a.right(end, hit, modalBase)
	out := []line{a.done()}
	if c.face == splitLeadTall {
		b.put(0, 1, stripe, ink)
		b.put(5, w-1, c.listNote(t, w-6), dimColor)
		out = append(out, b.done())
	}
	return out
}
