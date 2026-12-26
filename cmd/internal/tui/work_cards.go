package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/markdown"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/secretguard"
)

// Cards contain display metadata only. BuildOrchestration's bounded operation
// nodes stay available, while marks and completion beads cover every child.
type workCard struct {
	id session.ID
	cardFace
	nowModelBytes           int // only this trailing part of now is model text; prefixes are UI labels
	mark, title, now, model string
	compactModel            string // optional display without the resource path
	elapsed                 string
	stats                   string // a child's context · speed · cache, numbers only
	state                   visualState
	modelPhase              host.ModelPhase
	depth                   int
	main, stalled, observed bool
	foreground              bool    // main progress normally shown above the editor
	activity                [10]int // -1 is before creation; zero is observed inactivity
}

type workBead struct {
	id    session.ID
	state visualState
	at    time.Time
}

func safeCardText(value string) string {
	return topologyText(value, len(value)*2)
}

func childTitle(r viewer.Row) string {
	return safeCardText(strings.SplitN(r.Label, "\n", 2)[0])
}

func childStalled(r viewer.Row, s Snapshot, now time.Time) bool {
	// A live runtime may be generating without committing a canonical item.
	return r.ModelPhase == "" && r.Runtime != viewer.RuntimeRunning && childVisualState(r, s) == stateWorking && !r.LastActivityAt.IsZero() && now.Sub(r.LastActivityAt) >= 5*time.Minute
}

// Format the actual effort separately from the alias so that changing
// effort or falling back to another route never leaves a stale suffix.
func compatibleEffortSuffix(route string, effort llm.ReasoningEffort) string {
	if !provider.IsCompatible(route) || effort == "" {
		return ""
	}
	if effort == llm.ReasoningEffortMax {
		return "/Max"
	}
	return "/" + string(effort)
}

func cardModel(r viewer.Row, names ...map[string]string) string {
	full, _ := cardModelLabels(r, names...)
	return full
}

func cardModelLabels(r viewer.Row, names ...map[string]string) (full, compact string) {
	if r.Selection == nil {
		return "", ""
	}
	// Optional second map: provider (route) ID -> mark, put in front of
	// the model text. The short-name map stays keyed by model ID alone.
	var marks map[string]string
	if len(names) > 1 {
		marks = names[1]
	}
	mark := ""
	if marks != nil {
		mark = marks[r.Selection.Provider]
	}
	value := r.Selection.Model
	// Job 4, section 5: a child started on a kept old model version (recorded
	// in the parent Session's history, projected as Row.OldModel) shows the
	// mark after the model text. The route mark and short name keep their
	// existing behaviour.
	old := ""
	if r.OldModel {
		old = " 旧"
	}
	if len(names) > 0 {
		if name := modelAlias(names[0], value); name != "" {
			value = displayModelAlias(name)
			if suffix := compatibleEffortSuffix(r.Selection.Provider, r.Selection.Effort); suffix != "" {
				value += suffix
			} else if r.Selection.Effort != "" {
				value += "/" + string(r.Selection.Effort)
			}
			return safeCardText(mark + value + old), ""
		}
	}
	if r.Selection.Effort != "" {
		value += " · " + string(r.Selection.Effort)
	}
	// Only shorten a raw model resource. Slashes in user aliases and
	// effort suffixes belong to the label, not to the resource path.
	if _, id, ok := strings.Cut(value, "/models/"); ok && id != "" {
		compact = safeCardText(mark + id + old)
	}
	return safeCardText(mark + value + old), compact
}

// cardStats displays the child's latest context size and output speed, and
// its Session's cumulative cache read share.
func cardStats(r viewer.Row) string {
	var parts []string
	if n, known := cardContextInput(r); known && n > 0 {
		parts = append(parts, roundedNumber(n))
	}
	if r.OutputTPSKnown || r.OutputTPS > 0 {
		parts = append(parts, fmt.Sprintf("%.0f t/s", r.OutputTPS))
	}
	if ratio, known := r.Usage.CacheRatio(); known {
		parts = append(parts, fmt.Sprintf("%.1f%%", 100*ratio))
	}
	return strings.Join(parts, " · ")
}

// roundedNumber is number without decimals: 83.4k → 83k, 1.2m → 1m.
func roundedNumber(n int64) string {
	switch {
	case n >= 1000000:
		return fmt.Sprintf("%.0fm", float64(n)/1000000)
	case n >= 1000:
		return fmt.Sprintf("%.0fk", float64(n)/1000)
	}
	return fmt.Sprint(n)
}

func currentChildOperation(r viewer.Row) (string, bool) {
	if !observed(r) {
		return "", false
	}
	var latest *viewer.OperationRow
	for i := range r.Operations {
		op := &r.Operations[i]
		if !operationVisualState(op.Status).ended() && (latest == nil || op.Sequence > latest.Sequence) {
			latest = op
		}
	}
	if latest != nil {
		name, target := displayTool(latest.Tool, latest.Target)
		return safeCardText(strings.TrimSpace(name + " " + target)), false
	}
	activity := strings.TrimPrefix(r.Activity, "tool: ")
	if strings.HasPrefix(activity, "input: ") {
		activity = "受信: " + strings.TrimPrefix(activity, "input: ")
	}
	return safeCardText(activity), r.ActivityIsModel
}

// Use ten consecutive one-minute buckets ending now, matching viewer's rolling
// ten-minute history. A bucket overlapping creation can contain real activity.
func activityBuckets(r viewer.Row, now time.Time) (bins [10]int) {
	start := now.Add(-10 * time.Minute)
	for i := range bins {
		end := start.Add(time.Duration(i+1) * time.Minute)
		if !r.CreatedAt.IsZero() && (end.Before(r.CreatedAt) || i < 9 && end.Equal(r.CreatedAt)) {
			bins[i] = -1
		}
	}
	for _, at := range r.RecentActivity {
		if at.Before(start) || at.After(now) || !r.CreatedAt.IsZero() && at.Before(r.CreatedAt) {
			continue
		}
		i := min(9, int(at.Sub(start)/time.Minute))
		if bins[i] >= 0 {
			bins[i]++
		}
	}
	return bins
}

func activityBars(card workCard, t Theme) line {
	if !card.observed {
		return nil
	}
	var out line
	role := stateRun
	if card.main {
		role = stateMain
	}
	for _, count := range card.activity {
		mark, color := " ", dimColor
		switch {
		case count >= 8:
			mark, color = "▇", role
		case count >= 5:
			mark, color = "▅", role
		case count >= 3:
			mark, color = "▃", role
		case count == 2:
			mark, color = "▂", role
		case count == 1:
			mark, color = "▁", role
		case count == 0:
			mark = t.symbol("─", "-")
		}
		out = append(out, textLine(t.chrome(mark), visualStyle(color))...)
	}
	return out
}

type cardTiming struct {
	value          time.Duration
	known, running bool
}
type workCardIndex struct {
	cards            []workCard
	beads            []workBead
	rows             []viewer.Row
	timings          []cardTiming
	activeDescendant map[session.ID]bool
	main             viewer.Row
	source           Snapshot
	at               time.Time
}

func buildWorkCards(s Snapshot, panel viewer.PanelSnapshot, now time.Time, names ...map[string]string) ([]workCard, []workBead) {
	index := newWorkCardIndex(s, panel, now, names...)
	return index.cards, index.beads
}

// Ordering, retention, safe strings and completion beads depend on data, not
// the clock. Keep them until the source projection changes.
func newWorkCardIndex(s Snapshot, panel viewer.PanelSnapshot, now time.Time, names ...map[string]string) *workCardIndex {
	u := UIState{Viewer: panel, Now: now}
	rows := children(u, s)
	marks := childMarks(rows)
	states := make(map[session.ID]visualState, len(rows))
	activeDescendant := activeChildAncestors(rows, s)
	for _, r := range rows {
		states[r.ID] = childVisualState(r, s)
	}
	var main viewer.Row
	for _, r := range panel.Rows {
		if r.ID == s.ID {
			main = r
			break
		}
	}
	if main.Selection == nil {
		main.Selection = s.Selection
	}
	cards := []workCard{{id: s.ID, title: "◆ メイン", main: true, model: cardModel(main, names...), now: mainCardPulse(s, main, rows, now), observed: observed(main), activity: activityBuckets(main, now)}}
	cards[0].cardFace = mainFace(s, main, names...)
	cards[0].state = stateWorking
	switch {
	case !s.Connected || main.NeedsResync:
		cards[0].state = stateUnknown
		cards[0].retry = false
		cards[0].resting = false
	case runtime(s) == "failed":
		cards[0].state = stateFailed
		cards[0].retry = false
		cards[0].resting = false
	case !s.Running:
		cards[0].state = stateEnded
		cards[0].retry = false
		cards[0].resting = false
	case len(s.Permissions.Pending) > 0:
		cards[0].state = stateApproval
		cards[0].resting = false
		cards[0].retry = false
	case modelWaitText(s.Progress) != "":
		cards[0].state = stateUsageWait
		cards[0].resting = false
		cards[0].retry = false
	}
	cards[0].foreground = !main.NeedsResync && runtime(s) == "running" && mainBusy(s) &&
		modelWaitText(s.Progress) == "" && !backgroundActive(s, u)
	if main.Elapsed.Known {
		cards[0].elapsed = coarseDuration(main.Elapsed.Value)
	}
	slices.SortFunc(rows, func(a, b viewer.Row) int {
		if n := a.CreatedAt.Compare(b.CreatedAt); n != 0 {
			return n
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	lineage := map[session.ID][]viewer.Row{}
	retained := map[session.ID]bool{}
	var beads []workBead
	for _, r := range rows {
		state := states[r.ID]
		keep := !state.ended() || state == stateFailed && activeDescendant[r.ID]
		retained[r.ID] = keep
		if keep {
			lineage[r.ParentID] = append(lineage[r.ParentID], r)
		} else {
			// Only explicit end times can order completion records.
			var at time.Time
			if r.Finish != nil {
				at = r.Finish.RecordedAt
			} else if r.End != nil {
				at = r.End.EndedAt
			}
			beads = append(beads, workBead{id: r.ID, state: state, at: at})
		}
	}
	cardRows := []viewer.Row{main}
	seen := map[session.ID]bool{}
	var walk func(viewer.Row, int)
	walk = func(r viewer.Row, depth int) {
		if seen[r.ID] {
			return
		}
		seen[r.ID] = true
		depth = max(depth, max(0, r.Depth-1))
		nowText, fromModel := currentChildOperation(r)
		card := workCard{id: r.ID, mark: marks[r.ID], title: childTitle(r), state: states[r.ID], depth: depth, elapsed: childElapsed(r, s, u), stats: cardStats(r), now: nowText, observed: observed(r), activity: activityBuckets(r, now)}
		card.model, card.compactModel = cardModelLabels(r, names...)
		card.cardFace = childFace(s, r, names...)
		if fromModel {
			card.nowModelBytes = len(card.now)
		} else {
			// Use the already-sanitized task before adding detail-only status
			// prefixes. Model prose must never be interpreted as a tool name.
			if task, ok := strings.CutPrefix(nowText, "SubagentStart "); ok {
				card.delegatedTask = task
			}
		}
		if card.state == stateWorking {
			card.modelPhase = r.ModelPhase
		}
		if states[r.ID] == stateUsageWait {
			card.now, card.nowModelBytes = llm.UsageLimitWaiting(r.UsageWaitUntil), 0
		} else if states[r.ID] == stateWorking && activeDescendant[r.ID] {
			if card.now == "" {
				card.now = "子が作業中"
			} else {
				card.now = "子が作業中 / " + card.now
			}
		}
		if !activeDescendant[r.ID] && childStalled(r, s, now) {
			card.stalled = true
			card.now, card.nowModelBytes = fmt.Sprintf("動きなし %d分", int(now.Sub(r.LastActivityAt)/time.Minute)), 0
		}
		cards = append(cards, card)
		cardRows = append(cardRows, r)
		for _, child := range lineage[r.ID] {
			walk(child, depth+1)
		}
	}
	// A retained ancestor stays immediately above its descendants, including a
	// failed ancestor. Independent failures follow the working lineages.
	for _, failed := range []bool{false, true} {
		for _, r := range rows {
			if !retained[r.ID] || retained[r.ParentID] || (states[r.ID] == stateFailed && !activeDescendant[r.ID]) != failed {
				continue
			}
			walk(r, 0)
		}
	}
	// Handle incomplete/cyclic observation without inventing a parent edge.
	for _, r := range rows {
		if retained[r.ID] && !seen[r.ID] {
			walk(r, 0)
		}
	}
	countCardSlots(cards, cardRows)
	slices.SortFunc(beads, func(a, b workBead) int {
		if n := a.at.Compare(b.at); n != 0 {
			return n
		}
		return strings.Compare(string(a.id), string(b.id))
	})
	index := &workCardIndex{cards: cards, beads: beads, rows: cardRows, activeDescendant: activeDescendant, main: main, source: s, at: now}
	// Freeze the history-derived mode and the active tool target fallback
	// without keeping conversation bodies or the old Operation map alive.
	index.source.TailBackground = backgroundTurn(s)
	index.source.Entries = nil
	index.source.HistoryWorkPrefix = nil
	index.source.Operations = nil
	index.source.operationReasons = nil
	for _, op := range s.Operations {
		if !operationVisualState(op.Status).ended() && op.ToolName != "SubagentStart" {
			index.source.Operations = append(index.source.Operations, op)
			receipt := Receipt{Operations: []operation.ID{op.ID}, Target: mainCardTarget(s.Entries, op.ID)}
			index.source.Entries = append(index.source.Entries, Entry{Calls: []Receipt{receipt}})
		}
	}
	for _, r := range cardRows {
		timing := cardTiming{value: r.Elapsed.Value, known: r.Elapsed.Known, running: r.Finish == nil && r.Runtime == viewer.RuntimeRunning}
		if !s.Connected && r.Finish == nil {
			timing.known = false
		}
		if !cards[len(index.timings)].main {
			for _, parent := range panel.Rows {
				if parent.ID != r.ParentID {
					continue
				}
				for _, op := range parent.Operations {
					if op.ID == childAttemptID(r) && op.Elapsed.Known {
						timing = cardTiming{value: op.Elapsed.Value, known: true, running: !terminalStatus(op.Status) && parent.Runtime == viewer.RuntimeRunning}
						break
					}
				}
				break
			}
		}
		index.timings = append(index.timings, timing)
	}
	return index
}

func (index *workCardIndex) snapshot(now time.Time) ([]workCard, []workBead) {
	cards := append([]workCard(nil), index.cards...)
	delta := now.Sub(index.at)
	main := index.main
	main.Operations = append([]viewer.OperationRow(nil), main.Operations...)
	for i := range main.Operations {
		if main.Runtime == viewer.RuntimeRunning && main.Operations[i].Elapsed.Known && !terminalStatus(main.Operations[i].Status) {
			main.Operations[i].Elapsed.Value += delta
		}
	}
	for i := range cards {
		c, r := &cards[i], index.rows[i]
		timing := index.timings[i]
		if timing.known {
			elapsed := timing.value
			if timing.running {
				elapsed += delta
			}
			c.elapsed = coarseDuration(elapsed)
		}
		c.activity = activityBuckets(r, now)
		if c.main {
			c.now = mainCardPulse(index.source, main, index.rows[1:], now)
		} else if !index.activeDescendant[r.ID] && childStalled(r, index.source, now) {
			c.stalled = true
			c.now, c.nowModelBytes = fmt.Sprintf("動きなし %d分", int(now.Sub(r.LastActivityAt)/time.Minute)), 0
		}
	}
	return cards, index.beads
}

func mainCardTarget(entries []Entry, id operation.ID) string {
	for i := len(entries) - 1; i >= 0; i-- {
		calls := entries[i].Calls
		for j := len(calls) - 1; j >= 0; j-- {
			if slices.Contains(calls[j].Operations, id) {
				return calls[j].Target
			}
		}
	}
	return ""
}

// This pulse is local to cards; chat pulse/stateDock migrate in later steps.
func mainCardPulse(s Snapshot, main viewer.Row, rows []viewer.Row, now time.Time) string {
	if !s.Connected {
		return "接続が切れています"
	}
	if main.NeedsResync {
		return "状態を更新中"
	}
	if !s.Running {
		return "停止済み"
	}
	if text := modelWaitText(s.Progress); text != "" {
		return text
	}
	phase := ""
	elapsed, known := time.Duration(0), false
	if p := s.Progress; p != nil {
		switch {
		case p.Mode == "compacting":
			phase = "会話を圧縮中"
		case p.Mode == llm.PhaseRunningTools:
			if running, ok := runningToolsPhase(p.RunningTools); ok {
				phase = running
			} else {
				phase = "考え中"
			}
		case p.Attempt >= 2 && p.Text == "":
			phase = fmt.Sprintf("再試行中（%d回目）", p.Attempt)
		case p.Mode == "streaming" && p.Text != "":
			phase = "生成中"
			if p.Attempt >= 2 {
				phase += fmt.Sprintf("（%d回目）", p.Attempt)
			}
		case p.Mode == "streaming":
			phase = "考え中"
		default:
			phase = "応答待ち"
		}
	} else {
		var tools []string
		for _, op := range s.Operations {
			if operationVisualState(op.Status).ended() || op.ToolName == "SubagentStart" {
				continue
			}
			target := ""
			for _, r := range main.Operations {
				if r.ID == op.ID {
					target = r.Target
					if r.Elapsed.Known && (!known || r.Elapsed.Value > elapsed) {
						known, elapsed = true, r.Elapsed.Value
					}
				}
			}
			if target == "" {
				target = mainCardTarget(s.Entries, op.ID)
			}
			name, _ := displayTool(op.ToolName, target)
			tools = append(tools, safeCardText(name))
		}
		switch {
		case len(tools) == 1:
			phase = tools[0] + " 実行中"
		case len(tools) > 1:
			phase = fmt.Sprintf("ツール%d件 実行中", len(tools))
		case s.WaitingForModel:
			phase = "考え中"
		default:
			n := 0
			for _, r := range rows {
				if state := childVisualState(r, s); state == stateWorking || state == stateCanceling {
					n++
				}
			}
			if n > 0 {
				return fmt.Sprintf("待機中（子 %d件 作業中）", n)
			}
		}
		if len(tools) > 0 {
			if known {
				phase += " " + duration(elapsed)
			}
			return phase
		}
	}
	if phase != "" && !s.LatestAt.IsZero() && !now.Before(s.LatestAt) {
		phase += " " + duration(now.Sub(s.LatestAt))
	}
	return phase
}

func cardColorStyle(c workCard) style {
	if c.main {
		return visualStyle(stateMain)
	}
	if c.stalled {
		return visualStyle(stateStall)
	}
	_, _, color := c.state.presentation(Theme{})
	return color
}

func workCardRows(c workCard, width int, t Theme, alternate bool) []line {
	if c.face != 0 {
		return compactCardRows(c, width, t)
	}
	indent := min(max(0, c.depth*2), max(0, width-1))
	room := max(0, width-indent-1)
	bg := cardColor
	if alternate {
		bg = cardAltColor
	}
	base := visualStyle(bg)
	stripe := cardColorStyle(c)
	stripe.bg = bg
	bar := textLine(t.symbol("▌", "|"), stripe)
	prefix := joined(textLine(strings.Repeat(" ", indent), normal), bar)
	finish := func(left, right line) line {
		if right.width() > room {
			right = right.clip(room)
		}
		left = left.clip(max(0, room-right.width()))
		body := joined(left, textLine(strings.Repeat(" ", max(0, room-left.width()-right.width())), base), right)
		for i := range body {
			if body[i].style.fg == colorNone {
				body[i].style.fg = colorDefault
			}
			if body[i].style.bg == colorNone {
				body[i].style.bg = bg
			}
		}
		return joined(prefix, body).clip(width)
	}
	badge := line(nil)
	if !c.main {
		badge = textLine("["+c.mark+"]", visualStyle(badgeColor))
	}
	right := textLine(c.elapsed, visualStyle(dimColor))
	if c.state == stateFailed && !c.main {
		mark, word, st := c.state.presentation(t)
		right = textLine(mark+" "+word, st)
	}
	// Keep the badge and status intact. Give a long task up to eight
	// full-width characters before allowing a model to consume the rest.
	if c.model != "" && !c.main {
		available := room - badge.width() - 2 // gaps around the title
		if right.width() > 0 {
			available -= right.width() + 1
		}
		reserve := min(uniseg.StringWidth(c.title), 16, max(0, available/2))
		budget := available - reserve
		model := strings.ReplaceAll(c.model, " · ", t.symbol("·", "/"))
		if uniseg.StringWidth(model) > budget {
			if c.compactModel != "" {
				model = strings.ReplaceAll(c.compactModel, " · ", t.symbol("·", "/"))
			}
			model = middle(model, budget, t)
		}
		if model != "" {
			if right.width() > 0 {
				model += " "
			}
			right = joined(textLine(model, visualStyle(dimColor)), right)
		}
	}
	if right.width() > 0 {
		right = joined(textLine(" ", base), right)
	}
	title := c.title
	if c.main {
		title = t.chrome(title)
	}
	left := joined(badge, textLine(" "+tail(title, max(0, room-badge.width()-1-right.width()), t), normal))
	if c.main {
		left = textLine(tail(title, max(0, room-right.width()), t), normal)
	}
	out := []line{finish(left, right)}
	activity := activityBars(c, t)
	if len(activity) > 0 {
		activity = joined(textLine(" ", base), activity)
	}
	if c.stats != "" && !c.main && room >= 40 {
		activity = joined(textLine(" "+strings.ReplaceAll(c.stats, " · ", t.symbol(" · ", " / ")), visualStyle(dimColor)), activity)
	}
	currentStyle := visualStyle(dimColor)
	value, modelBytes := c.now, c.nowModelBytes
	if c.stalled {
		currentStyle = visualStyle(stateStall)
	} else if !c.main && c.state != stateWorking {
		mark, word, color := c.state.presentation(t)
		currentStyle = color
		if c.state != stateFailed {
			value, modelBytes = mark+" "+word, 0
		}
	}
	widthNow := max(0, room-4-activity.width())
	if modelBytes > 0 && !t.Plain {
		prefix, model := value[:len(value)-modelBytes], value[len(value)-modelBytes:]
		widthModel := max(0, widthNow-textLine(prefix, normal).width())
		value = prefix + markdown.Preview(terminaltext.Clean(model), widthModel, false)
	}
	out = append(out, finish(textLine("    "+tail(value, widthNow, t), currentStyle), activity))
	return out
}

func finishedBeads(beads []workBead, width int, t Theme) line {
	if len(beads) == 0 {
		return nil
	}
	prefix := textLine("終了 ", visualStyle(dimColor))
	// Choose the largest suffix of recent completions that fits together with
	// the exact remaining count. Rightmost is always the newest completion.
	count := min(len(beads), max(0, width-prefix.width()))
	for count >= 0 {
		hidden := len(beads) - count
		suffix := ""
		if hidden > 0 {
			suffix = fmt.Sprintf("  ほか %d", hidden)
		}
		if prefix.width()+count+textLine(suffix, normal).width() <= width || count == 0 {
			out := append(line(nil), prefix...)
			for _, bead := range beads[len(beads)-count:] {
				mark, _, st := bead.state.presentation(t)
				out = append(out, textLine(mark, st)...)
			}
			return joined(out, textLine(suffix, visualStyle(dimColor))).clip(width)
		}
		count--
	}
	return nil
}

func workCardPane(snapshot OrchestrationSnapshot, u UIState, width, height int, compact bool) ([]line, int, int) {
	if height <= 0 {
		return nil, 0, 0
	}
	cards := snapshot.cards
	beads := finishedBeads(snapshot.beads, width, u.Theme)
	reserved := 0
	if len(beads) > 0 {
		reserved = 1
	}
	const block = 2
	spaced := len(cards)*block+max(0, len(cards)-1)+reserved <= height
	if compact && len(cards)*block+reserved > height {
		count := min(len(cards), max(0, height-reserved-1)/block)
		var rows []line
		for i, c := range cards[:count] {
			rows = append(rows, cardRows(c, width, u, i%2 == 1)...)
		}
		if reserved > 0 && len(rows) < height {
			rows = append(rows, beads)
		}
		if len(rows) < height {
			text := fmt.Sprintf("＋%d 件  /view orchestration", len(cards)-count)
			if u.Theme.ASCII {
				text = strings.Replace(text, "＋", "+", 1)
			}
			rows = append(rows, textLine(tail(text, width, u.Theme), visualStyle(dimColor)))
		}
		return rows, 0, max(0, len(cards)*2+reserved-height)
	}
	stride := block
	if spaced {
		stride++
	}
	cardHeight := block*len(cards) + (stride-block)*max(0, len(cards)-1)
	total := cardHeight + reserved
	maxOffset := max(0, total-height)
	start := 0
	if !compact {
		start = min(max(0, u.OrchestrationScroll), maxOffset)
	}
	end := min(total, start+height)
	rows := make([]line, 0, end-start)
	// Only paint cards intersecting this viewport. Offscreen cards remain
	// represented by metadata, not a second set of laid-out rows.
	for i := start / stride; i < len(cards) && i*stride < end; i++ {
		at := i * stride
		from, to := max(0, start-at), min(block, end-at)
		if from < to {
			lines := cardRows(cards[i], width, u, !spaced && i%2 == 1)
			rows = append(rows, lines[from:to]...)
		}
		if spaced && at+block < cardHeight && at+block >= start && at+block < end {
			rows = append(rows, nil)
		}
	}
	if reserved > 0 && end > cardHeight {
		rows = append(rows, beads)
	}
	return rows, start, maxOffset
}

// Protect focus-sheet labels too; operation targets and titles are never raw
// tool state or credential bindings.
func protectedCardText(value string) string {
	if secretguard.Sensitive(value) {
		return "[protected]"
	}
	return SafeText(value)
}
