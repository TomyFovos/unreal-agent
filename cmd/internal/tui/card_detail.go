package tui

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

// Original instructions stay out of the overview, caches and analysis
// export. Only the selected card requests the canonical start, asynchronously.
type cardReader struct {
	cancel context.CancelFunc
	result <-chan string
}

func (r *cardReader) close(u *UIState) {
	if r.cancel != nil {
		r.cancel()
	}
	r.cancel, r.result = nil, nil
	u.cardUI.selected, u.cardUI.request, u.cardUI.detailOffset = "", "", 0
}
func (r *cardReader) open(ctx context.Context, c Config, u *UIState, id session.ID) {
	r.close(u)
	u.cardUI.selected = id
	if id == c.ID || c.CardReader == nil {
		return
	}
	for _, row := range u.Viewer.Rows {
		if row.ID != id || row.ParentOperationID == "" || row.ParentID == "" {
			continue
		}
		parent, handle := row.ParentID, row.ParentOperationID
		ch := make(chan string, 1)
		query, cancel := context.WithCancel(ctx)
		r.result, r.cancel = ch, cancel
		reader := c.CardReader
		go func() {
			defer cancel()
			defer close(ch)
			op, err := reader.Operation(query, parent, handle)
			if err != nil || op.ID != handle {
				return
			}
			plan, err := subagent.DecodePlan(op)
			if err != nil || plan.Action != "start" || plan.ParentID != parent || plan.ChildID != id {
				return
			}
			text := protectedCardText(plan.Text)
			if text != "" {
				ch <- clipBytes(text, messageDisplayBytes)
			}
		}()
		return
	}
}

// The modal never turns clicks into submissions or child control operations.
func (r *cardReader) key(ctx context.Context, c Config, u *UIState, f Frame, k Key) bool {
	if u.cardUI.selected != "" {
		if k.Paste {
			return true
		}
		switch k.Name {
		case "escape":
			r.close(u)
		case "workclick":
			p := f.overlay
			x, y := k.MouseX-1, k.MouseY-1
			if !p.contains(x, y) || y == p.y+p.h-1-min(1, p.h/8) && x >= p.x+p.w-14 {
				r.close(u)
			}
		case "up", "down", "pageup", "pagedown", "wheelup", "wheeldown":
			n := 1
			if k.Name == "pageup" || k.Name == "pagedown" {
				n = max(1, f.overlay.h-3)
			}
			if strings.HasSuffix(k.Name, "up") {
				n = -n
			}
			u.cardUI.detailOffset = min(f.detailMax, max(0, u.cardUI.detailOffset+n))
		}
		return true
	}
	if k.Paste || k.Name != "workclick" || u.Picker != nil || u.Sheet != nil || u.analysis != nil || u.Busy {
		return false
	}
	hit, ok := f.cardAt(k)
	if !ok || hit.id == "" {
		return false
	}
	if hit.fold {
		m := maps.Clone(u.cardUI.folded)
		if m == nil {
			m = map[session.ID]bool{}
		}
		if m[hit.id] {
			delete(m, hit.id)
		} else {
			m[hit.id] = true
		}
		u.cardUI.folded = m
	} else {
		r.open(ctx, c, u, hit.id)
	}
	return true
}

func (f *Frame) paintCardDetail(rows []line, cards []workCard, s Snapshot, u UIState) bool {
	if f.Width < 1 || f.Height < 3 {
		return false
	}
	index := slices.IndexFunc(cards, func(c workCard) bool { return c.id == u.cardUI.selected })
	if index < 0 {
		return false
	}
	c := cards[index]
	t := u.Theme
	w := min(60, f.Width)
	margin := min(2, max(0, (w-12)/2))
	inner := max(1, w-margin*2)
	st := style{fg: modalBase, bg: modalBase}
	mark, state, ink := c.marker(t)
	title := c.short
	if c.main {
		title = strings.TrimSpace("メイン　" + title)
	}
	parent := "メイン"
	for _, v := range cards {
		if !v.main && v.id == c.parent {
			parent = v.short
			break
		}
	}
	if !c.main {
		parent += "  /  " + title
	}
	if c.slots != "" {
		parent += "  配下 " + c.slots
	}
	task := u.cardUI.request
	if task == "" && c.main {
		for i := len(s.Entries) - 1; i >= 0; i-- {
			if s.Entries[i].Role == "you" {
				task = protectedCardText(s.Entries[i].Text)
				break
			}
		}
	}
	if task == "" && !c.main {
		task = c.title
	}
	if task == "" {
		task = c.note(t, inner)
	}
	used := c.context
	if used == "" {
		used = t.symbol("—", "-")
	}
	if c.contextWindow > 0 {
		used += " / " + roundedNumber(c.contextWindow)
	}
	model := strings.ReplaceAll(c.model, " · ", t.symbol(" · ", " / "))
	if model == "" {
		model = t.symbol("—", "-")
	}
	heading := cardRow(w, modalBase, t)
	heading.put(margin, margin+3, mark, ink)
	heading.put(margin+3, w-margin-1-uniseg.StringWidth(state), title, stateMain)
	heading.right(w-margin, state, ink)
	var body []line
	add := func(text string, col colorRole) {
		for _, v := range Wrap(text, inner) {
			row := cardRow(w, modalBase, t)
			row.put(margin, w-margin, v, col)
			body = append(body, row.done())
		}
	}
	pair := func(a, b string, left, right colorRole) {
		if b != "" && uniseg.StringWidth(a)+uniseg.StringWidth(b)+2 > inner {
			add(a, left)
			add(b, right)
			return
		}
		row := cardRow(w, modalBase, t)
		row.put(margin, w-margin, a, left)
		row.right(w-margin, b, right)
		body = append(body, row.done())
	}
	// A brief can span many screens. Keep only its wrapped text and
	// allocate styled cells for the rows visible in this viewport.
	brief := Wrap(task, inner)
	body = append(body, nil)
	pair(parent, model, dimColor, stateMain)
	speed, hit := c.rates()
	pair("直近の生成速度   "+speed, "累計キャッシュヒット   "+hit, modalBase, modalBase)
	note := c.note(t, inner)
	if c.main || note == state {
		note = ""
	}
	pair("コンテキスト     "+used, note, modalBase, ink)
	body = append(body, nil)
	active := activityBars(c, t).plain()
	if strings.TrimSpace(active) == "" {
		active = t.symbol("—", "-")
	}
	activity := cardRow(w, modalBase, t)
	activity.put(margin, w-margin, "活動  直近10分", modalBase)
	activity.put(min(margin+18, w-margin-10), w-margin, active, stateRun)
	body = append(body, activity.done())
	n := len(brief) + len(body)
	h := min(f.Height, n+4)
	x, y := (f.Width-w)/2, (f.Height-h)/2
	f.overlay = cardRect{x, y, w, h}
	pad := 0
	if h >= 8 {
		pad = 1
	}
	count := h - 2 - pad*2
	f.detailMax = max(0, n-count)
	offset := min(f.detailMax, max(0, u.cardUI.detailOffset))
	front := make([]line, h)
	front[pad] = heading.done()
	for i := 0; i < count && offset+i < n; i++ {
		index := offset + i
		if index < len(brief) {
			row := cardRow(w, modalBase, t)
			row.put(margin, w-margin, brief[index], modalBase)
			front[pad+1+i] = row.done()
		} else {
			front[pad+1+i] = body[index-len(brief)]
		}
	}
	footer := cardRow(w, modalBase, t)
	if f.detailMax > 0 {
		footer.put(margin, w-margin-14, t.symbol("↑↓", "Up/Dn")+" スクロール", dimColor)
	}
	footer.right(w-margin, "Esc  閉じる", dimColor)
	front[h-1-pad] = footer.done()
	f.HideCursor = true
	for i := 0; i < f.Height; i++ {
		var row, face line
		if i < len(rows) {
			row = rows[i].clip(f.Width)
		}
		if i >= y && i < y+h {
			face = front[i-y]
			if face == nil {
				face = reviewSpaces(w, st)
			}
		}
		dimmed := reviewOverlay(row, face, x).clip(f.Width)
		for j := range dimmed {
			dimmed[j].link = terminaltext.URL{}
		}
		f.Lines = append(f.Lines, dimmed.paint(t))
	}
	return true
}
