package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	ledgerusage "github.com/unreallabsai/unreal-agent/harness/usage"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/usertext"
)

type Notification struct {
	Text, Kind, Hint string
	Until            time.Time
}
type Sheet struct {
	usage  bool
	Title  string
	Lines  []string
	Offset int
}

// UIState is disposable presentation state, owned by the terminal event loop.
type UIState struct {
	cardUI
	Review                *reviewView
	Spend                 []ledgerusage.Spend
	spendStatus           spendStatus
	spendUpdatedAt        time.Time
	Theme                 Theme
	Now                   time.Time
	Input                 string
	Cursor                int // byte boundary in Input; never a grapheme interior
	Pasted                bool
	Selected, Secret      bool
	HistoryLoading        bool
	Busy                  bool
	Outbox                string
	Notification          Notification
	attachments           string
	Sheet                 *Sheet
	Picker                *Picker
	Scroll, MenuSelection int
	HistoryTop            bool
	Transcript            *transcriptPage
	MenuOffset            int
	MenuNavigated         bool
	MenuOptions           []commandCandidate
	Parent                *viewer.Row
	Viewer                viewer.PanelSnapshot
	View                  ViewMode
	ToolDetails           bool
	opened                *workDisclosure
	OrchestrationScroll   int
	analysis              *analysisScreen
	cache                 *bodyCache
	index                 *renderIndex
	collect               *conversationCache
	displayNames          map[string]string
	displayRouteMarks     map[string]string
	splitConfig           displayConfig
}

type Frame struct {
	cardLayout
	ReviewHit                                       func(x, y int) (kind string, index int)
	ReviewMaxOffset                                 int
	ReviewBodyHeight                                int
	links                                           []linkHit
	Lines                                           []string
	CursorX, CursorY                                int  // zero-based hardware cursor coordinates
	HideCursor                                      bool // a modal picker owns the keyboard
	Width, Height                                   int
	ConversationHeight, ScrollMax                   int
	ConversationRows                                int
	ConversationX, ConversationY, ConversationWidth int
	MenuOffset                                      int
	PickerOffset                                    int
	SheetOffset                                     int
	SheetHeight                                     int
	View                                            ViewMode
	OrchestrationY                                  int
	OrchestrationHeight                             int
	OrchestrationOffset                             int
	OrchestrationMax                                int
}

// Mouse coordinates are one-based, frame offsets are zero-based.
func (f Frame) overHistory(x, y int) bool {
	// A wheel scrolls the whole Chat pane, including its blank margins.
	// Clicks use the narrower content bounds in workClick.
	return (f.View == ViewChat || x <= f.ConversationWidth) &&
		y > f.ConversationY && y <= f.ConversationY+f.ConversationHeight
}

func (f Frame) overSplitWork(x, y int) bool {
	return f.View == ViewSplit && x > f.ConversationWidth+3 &&
		y > f.OrchestrationY && y <= f.OrchestrationY+f.OrchestrationHeight
}

type displayRow struct {
	content    line
	role, seam string
	work       *backgroundWork
	// A boundary or folded row has no ordinary entry range. Keep the
	// page of the first entry contributing to a visible fold.
	historyBoundary sessionstore.Sequence
}

const chatReadingColumns = 84

type layout struct {
	width, height, main, text int
	tiny                      bool
	rail                      int
}

func makeLayout(width, height int) layout {
	w, h := max(0, min(width-1, 511)), max(0, min(height, 200))
	l := layout{width: w, height: h, main: w, tiny: width < 50}
	l.text = min(100, max(1, w-2))
	return l
}

// applySplitWidths narrows a layout to Split: the conversation side keeps
// the chat columns plus the 2 gutter columns, so l.main = chat + gap + 2,
// l.text = chat and l.rail = work. Input and command rows use full width.
// The screen width here is l.width, so chat+gap+work+5 == l.width.
func applySplitWidths(l layout, c displayConfig) layout {
	chat, gap, work, _ := resolveSplitWidths(l.width, c)
	l.rail = work
	l.main = chat + gap + 2
	l.text = max(1, chat)
	return l
}
func (l layout) gutter(label, seam string, text line) line {
	if label != "" {
		text = joined(textLine(SafeText(label)+" ", roleStyle(label)), text)
	}
	return l.markedGutter(seam, seamStyle(seam), text)
}
func (l layout) markedGutter(mark string, color style, text line) line {
	return joined(textLine(mark+strings.Repeat(" ", max(0, 2-uniseg.StringWidth(mark))), color), text).clip(l.main)
}
func seamStyle(s string) style {
	switch s {
	case "✗", "x":
		return failureStyle
	case "!", "?":
		return warningStyle
	case "✓", "+":
		return successStyle
	case "▶", "›", "*":
		return visualStyle(stateYou)
	case "▸", ">":
		return liveStyle
	case "⠁", "⠈", "⠐", "⠠", "⢀", "⡀", "⠄", "⠂", "|", "/", "\\":
		return liveStyle
	default:
		return meta
	}
}
func (l layout) row(r displayRow) line {
	mark, color := r.seam, seamStyle(r.seam)
	switch r.role {
	case "you":
		mark, color = r.seam, visualStyle(stateYou)
		// Paint the full-width band only for visible rows. The wrapped
		// glyphs are shared by the body cache and must stay untouched.
		band := make(line, len(r.content)+max(0, l.text-r.content.width()))
		copy(band, r.content)
		for i := range band {
			if i >= len(r.content) {
				band[i] = glyph{text: " ", width: 1, style: normal}
			}
			band[i].style.bg = youBlock
			if band[i].style.fg == colorNone {
				band[i].style.fg = colorDefault
			}
		}
		r.content = band
	case "agent":
		color = visualStyle(stateMain)
		if mark == "↪" || mark == ">" {
			color = style{fg: codeColor}
		}
	case "draft":
		color = visualStyle(dimColor)
		if mark == "↪" || mark == ">" {
			color = style{fg: codeColor}
		}
	case "error":
		color = visualStyle(stateBad)
	case "host":
		color = visualStyle(dimColor)
	}
	return l.markedGutter(mark, color, r.content)
}

func connection(s Snapshot, now time.Time) string {
	if s.Connected {
		return "connected"
	}
	if strings.Contains(s.Status, "resync") || strings.Contains(s.Status, "gap") {
		return "resyncing"
	}
	if s.Status == "connecting" {
		return "connecting"
	}
	if !s.OfflineSince.IsZero() && now.Sub(s.OfflineSince) < 2*time.Second {
		return "reconnecting"
	}
	return "disconnected"
}
func runtime(s Snapshot) string {
	if !s.Connected {
		return "unknown"
	}
	if s.Failure != "" || strings.Contains(s.Status, "failed") {
		return "failed"
	}
	if !s.Running {
		return "stopped"
	}
	return "running"
}
func duration(d time.Duration) string {
	n := max(0, int(d.Seconds()))
	if n < 60 {
		return fmt.Sprintf("%ds", n)
	}
	if n < 3600 {
		return fmt.Sprintf("%dm%02ds", n/60, n%60)
	}
	return fmt.Sprintf("%dh%02dm", n/3600, n/60%60)
}
func number(n int64) string {
	if n >= 1000000 {
		return fmt.Sprintf("%.1fm", float64(n)/1000000)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprint(n)
}
func usage(u viewer.Usage) string {
	if !u.Known {
		return ""
	}
	prefix := ""
	if u.Partial {
		prefix = "~"
	}
	field := func(v int64, f llm.UsageField) string {
		if v == 0 && slices.Contains(u.Unknown, f) {
			return "unknown"
		}
		return number(v)
	}
	return prefix + "in " + field(u.Input, llm.UsageInput) + " out " + field(u.Output, llm.UsageOutput)
}
func header(s Snapshot, u UIState, l layout) line {
	// Determine the view from the terminal width, before reserving the
	// outer padding. At exactly 120 columns Split is still visible.
	view := u.View.effective(l.width + 1)
	if u.Theme.Plain || u.Theme.NoColor {
		return headerFields(s, u, view, l.width)
	}
	inset := 0
	if l.width >= 40 {
		inset = 1
	}
	fields := headerFields(s, u, view, l.width-2*inset)
	edge := visualStyle(headerBand)
	row := joined(textLine(strings.Repeat(" ", inset), edge), fields, textLine(strings.Repeat(" ", l.width-inset-fields.width()), edge))
	// Only the header gets a continuous background. Approval and error
	// notices elsewhere keep their own palette.
	for i := range row {
		st := &row[i].style
		st.bg = headerBand
		switch st.fg {
		case bandSession:
			st.bold = true
		case bandNeutral:
			st.fg = headerBand
		case bandOK:
			st.fg = stateMain
		}
	}
	return row
}

func headerFields(s Snapshot, u UIState, view ViewMode, width int) line {
	name := SafeText(string(s.ID))
	state, role := "入力待ち", bandNeutral
	switch connection(s, u.Now) {
	case "connecting":
		state, role = u.Theme.spinner(u.Now.UnixMilli())+" 接続中", bandWarn
	case "reconnecting":
		state, role = u.Theme.spinner(u.Now.UnixMilli())+" 再接続中", bandWarn
	case "resyncing":
		state, role = u.Theme.spinner(u.Now.UnixMilli())+" 状態を再同期中", bandWarn
	case "disconnected":
		state, role = "✗ 切断", bandBad
	default:
		switch runtime(s) {
		case "stopped":
			state, role = u.Theme.symbol("▪", "#")+" 停止済み", bandNeutral
		case "failed":
			state, role = "✗ 失敗", bandBad
		default:
			if mainBusy(s) {
				state, role = "● 稼働中", bandOK
			}
			if backgroundActive(s, u) {
				state, role = "", bandNeutral
				if view == ViewChat {
					state = backgroundLabel(workingChildren(s, u))
				}
			}
			if s.Progress != nil && s.Progress.Mode == "compacting" {
				state, role = u.Theme.spinner(u.Now.UnixMilli())+" 会話を圧縮中", bandOK
			}
			if text := modelWaitText(s.Progress); text != "" {
				state, role = text, bandWarn
			}
		}
	}
	permissions, shortPermission := "", ""
	if s.Permissions.Enabled {
		switch s.Permissions.Mode {
		case permission.FullAccess:
			permissions, shortPermission = "Full Access", "FULL"
		case permission.Ask:
			permissions, shortPermission = "Ask", "ASK"
		case permission.ReadOnly:
			permissions, shortPermission = "Read Only", "RO"
		}
	}
	model := ""
	if s.Selection != nil {
		sel := *s.Selection
		alias, mark := modelAlias(u.displayNames, sel.Model), u.displayRouteMarks[sel.Provider]
		if alias != "" || mark != "" {
			if alias != "" {
				sel.Name = displayModelAlias(alias)
			}
			sel.Provider = ""
		}
		model = topologyText(mark+headerModelLabel(sel, u.Theme), 256)
	}
	// Keep session and permission on the left, model and status on the
	// right. Only draw dividers between visible fields.
	field := func(value string, role colorRole) line {
		if value == "" {
			return nil
		}
		return u.Theme.roleLine(value, role)
	}
	pair := func(a, b line) line {
		if len(a) == 0 {
			return b
		}
		if len(b) == 0 {
			return a
		}
		return joined(a, textLine(u.Theme.symbol(" │ ", " | "), visualStyle(headerRule)), b)
	}
	session := field(name, bandSession)
	access := field(permissions, bandNeutral)
	status := field(state, role)
	var badge line
	if r := u.Review; r != nil && r.Badge != "" {
		label := r.Badge
		if width < 58 {
			label = strings.TrimPrefix(strings.TrimPrefix(label, "? "), "! ")
		}
		badge = textLine(label, visualStyle(modalWarn))
	}
	leftFields := func() line {
		base := pair(session, access)
		if len(badge) == 0 {
			return base
		}
		if len(base) == 0 {
			return badge
		}
		return joined(base, textLine("   ", normal), badge)
	}
	left := leftFields()
	modelField := func(label string) line {
		part := field(label, bandNeutral)
		if s.Selection != nil && s.Selection.Fast && len(part) > 0 && part[len(part)-1].text == u.Theme.symbol("↑", "^") {
			part[len(part)-1].style = style{fg: stateMain, bold: true}
		}
		return part
	}
	right := pair(modelField(model), status)
	// Keep the identifying ends of long model names, including the
	// active effort and Fast indicator. Status takes priority on resize.
	if excess := left.width() + 2 + right.width() - width; model != "" && excess > 0 {
		budget := uniseg.StringWidth(model) - excess
		if budget >= 16 {
			right = pair(modelField(middle(model, budget, u.Theme)), status)
		} else {
			right = status
		}
	}
	gap := 0
	if len(right) > 0 {
		gap = 2
	}
	if left.width()+gap+right.width() > width && shortPermission != "" {
		access = field(shortPermission, bandNeutral)
		left = leftFields()
	}
	if excess := left.width() + gap + right.width() - width; excess > 0 {
		session = field(middle(name, uniseg.StringWidth(name)-excess, u.Theme), bandSession)
		left = leftFields()
	}
	if len(badge) > 0 && left.width()+gap+right.width() > width {
		left = badge
		if left.width()+gap+right.width() > width {
			return textLine(middle(badge.plain(), width, u.Theme), visualStyle(modalWarn))
		}
	}
	if len(right) == 0 {
		return left.clip(width)
	}
	if left.width()+1+right.width() > width {
		return right.clip(width)
	}
	return joined(left, textLine(strings.Repeat(" ", width-left.width()-right.width()), normal), right)
}

func headerModelLabel(s sessionstore.RuntimeSelection, t Theme) string {
	name := s.Name
	if name == "" {
		name = s.Model
	}
	provider := modelcatalog.ProviderName(s.Provider)
	if s.Provider == "" {
		provider = ""
	}
	switch s.Provider {
	case "openai-codex":
		provider = "Codex"
	case "claude-code":
		provider = "Claude"
	}
	if provider != "" && !strings.HasPrefix(name, provider) {
		name = provider + " " + name
	}
	if s.Effort != "" {
		name += "/" + string(s.Effort)
	}
	if s.Fast {
		name += t.symbol("↑", "^")
	}
	return topologyText(name, 256)
}

func conversation(s Snapshot, u UIState, l layout) []displayRow {
	entries := s.Entries
	if u.Transcript != nil {
		entries = u.Transcript.Entries
		s.OlderDropped = u.Transcript.Older
	}
	draft := s.replyDraft
	if u.Transcript != nil || !s.Connected || !s.Running {
		draft = nil
	}
	entries = conversationReplies(entries, draft)
	var out []displayRow
	switch {
	case u.HistoryLoading:
		out = append(out, displayRow{content: textLine("古い履歴を読み込み中", meta)})
	case s.OlderDropped:
		out = append(out, displayRow{content: textLine(olderMessage, meta), historyBoundary: s.HistoryFirst})
	case s.Connected && s.LazyHistory:
		out = append(out, displayRow{content: textLine("ここが会話の始まり", meta), historyBoundary: s.HistoryFirst})
	}
	gap := func() {
		// A user band or a reserved work summary also occupies a line.
		if len(out) > 0 && (len(out[len(out)-1].content) > 0 || out[len(out)-1].role == "you" || out[len(out)-1].role == "work") {
			out = append(out, displayRow{})
		}
	}
	lastRole := ""
	hideWork := u.splitConfig.HideWorkHistory && !u.ToolDetails
	work := backgroundPrefix(s.HistoryWorkPrefix)
	if hideWork {
		work = backgroundWork{}
	}
	var reportLabels map[session.ID]string
	var workFrom sessionstore.Sequence
	marks := marksFor(u, s)
	// Reserve one line at the first activity after a user input. Fill it
	// once at the next boundary so interleaved replies stay readable and
	// later receipts never shift earlier scroll ranges or chip patches.
	workRow := -1
	reserveWork := func() {
		gap()
		workRow = len(out)
		out = append(out, displayRow{role: "work"})
		lastRole = "background"
	}
	if work.entries > 0 {
		reserveWork() // The loaded page starts inside a run of work.
	}
	track := func(e Entry) {
		if workRow < 0 {
			reserveWork()
		}
		if workFrom == 0 {
			workFrom = e.Sequence
		}
		if !u.ToolDetails && u.opened.contains(workFrom) {
			// Expand in source order, including work between two replies.
			if lastRole != "background" {
				gap()
			}
			out = appendWorkDetails(out, []Entry{e}, s, u, l, marks)
		}
		lastRole = "background"
	}
	flush := func(active bool) {
		if workRow >= 0 {
			if len(work.reports) == 1 && work.tools == 0 {
				if reportLabels == nil {
					reportLabels = workLabels(s, u)
				}
				for id := range work.reports {
					work.label = reportTitle(reportLabels[id], marks[id])
					if u.collect != nil {
						if u.collect.workTitles == nil {
							u.collect.workTitles = make(map[session.ID]string)
						}
						u.collect.workTitles[id] = reportLabels[id]
					}
				}
			}
			boundary := workFrom
			if boundary == 0 {
				boundary = s.HistoryFirst // A prefix-only row belongs to this page.
			}
			if u.collect != nil && len(work.reports) > 0 {
				// Track only the senders in this conversation, including any
				// whose badge hasn't appeared in the viewer yet.
				if u.collect.reportMarks == nil {
					u.collect.reportMarks = make(map[session.ID]string, len(work.reports))
				}
				for id := range work.reports {
					u.collect.reportMarks[id] = marks[id]
				}
			}
			row := displayRow{historyBoundary: boundary}
			if !u.ToolDetails && workFrom != 0 {
				row.role = "work"
				work.disclosure = u.Theme.symbol("▷", ">")
				if u.opened.contains(workFrom) {
					work.disclosure = u.Theme.symbol("▽", "v")
				}
			}
			row.content = work.row(marks, l.text, u.Theme)
			if active || (len(work.reports) == 1 && work.tools == 0) {
				value := work
				value.active = active
				row.work = &value
			}
			out[workRow] = row
			workRow = -1
			work = backgroundWork{}
			workFrom = 0
		}
	}
	// Count from the source group's tail, even for entries folded out of view.
	groupEnd := 0
	for i, e := range entries {
		if u.collect != nil && i == groupEnd {
			groupEnd = i + 1
			for groupEnd < len(entries) && entries[groupEnd].Sequence == e.Sequence {
				groupEnd++
			}
		}
		if e.Role == "error" && (s.Selection != nil || e.Code == llm.ActivityModelFailure) {
			provider := ""
			if s.Selection != nil {
				provider = s.Selection.Provider
			}
			if e.Code == llm.ActivityModelFailure {
				e.Text = usertext.TurnFailure(e.Text, provider)
			} else {
				e.Text = usertext.Failure(e.Code, e.Text, provider)
			}
			e.Code = "user_message"
		}
		// Children's messages fold into the background line; a ready note is
		// not a report, while progress counts as one. The main agent's text
		// stays in the chat, also in turns that a child's message started.
		if e.Role == "peer" || e.Role == "child" {
			if hideWork || e.PeerKind == "ready" {
				continue
			}
			work.add(e)
			track(e)
			continue
		}
		// The main agent's own tool runs (Bash, Read, ...) fold into the
		// background line; child dispatches stay visible as chips. Ctrl+O
		// tool details keeps every call visible on its own line.
		if hideWork && e.Role == "agent" && len(e.Calls) > 0 {
			// Visibility affects history only. Keep errors, approval requests,
			// alerts and the main agent's own message outside this filter.
			e.Calls = nil
			if e.Text == "" {
				continue
			}
		}
		if !u.ToolDetails && e.Role == "agent" && len(e.Calls) > 0 {
			var keep []Receipt
			for _, c := range e.Calls {
				if c.Name == "SubagentStart" || c.nativeAgent() {
					keep = append(keep, c)
				}
			}
			if folded := len(e.Calls) - len(keep); folded > 0 {
				work.addTools(e, folded)
				track(e)
				e.Calls = keep
				if e.Text == "" && len(keep) == 0 {
					continue
				}
			}
		}
		// Ctrl+O shows every call inline and keeps its original report runs.
		if e.Role == "you" || u.ToolDetails {
			flush(false)
		}
		// Dispatch receipts and tool-only responses follow their agent message
		// without an extra blank line or another agent marker.
		callOnly := e.Text == "" && len(e.Calls) > 0
		if !callOnly || lastRole != "agent" {
			gap()
		}
		show := e.Role != lastRole
		entryStart := len(out)
		var content []bodyLine
		if !callOnly {
			if u.cache != nil {
				content = u.cache.get(e, l.text, u.Theme)
			} else {
				content = entryBody(e, l.text, u.Theme)
			}
		}
		for i, b := range content {
			mark := b.seam
			switch e.Role {
			case "you":
				mark = u.Theme.symbol("▎", "|")
			case "agent":
				if show && i == 0 {
					mark = u.Theme.symbol("●", "*")
				}
			case "error":
				if i == 0 {
					mark = u.Theme.symbol("✗", "x")
				}
			case "host":
				if i == 0 {
					mark = u.Theme.symbol("·", ".")
				}
			}
			out = append(out, displayRow{content: b.text, role: e.Role, seam: mark})
		}
		if len(e.Calls) > 0 {
			var chips []bodyLine
			timed := false
			if u.cache != nil {
				chips, timed = u.cache.chipRows(e, s, u, l)
			} else {
				chips = toolChips(e, s, u, l)
			}
			start := len(out)
			for _, b := range chips {
				out = append(out, displayRow{content: b.text})
			}
			if u.collect != nil && len(chips) > 0 {
				u.collect.patches = append(u.collect.patches, chipPatch{start: start, end: len(out), entry: e, rangeIndex: len(u.collect.entryRanges), timed: timed})
			}
		}
		if u.collect != nil && len(out) > entryStart {
			id := scrollEntryID{sequence: e.Sequence, ordinal: groupEnd - i}
			u.collect.entryRanges = append(u.collect.entryRanges, scrollEntryRange{id: id, start: entryStart, end: len(out)})
		}
		lastRole = e.Role
		if e.Code == "reply" {
			lastRole = "reply"
		}
		if e.Role == "you" {
			gap()
		}
	}
	flush(lastRole == "background" && backgroundTurn(s) && mainBusy(s) && s.Connected && s.Running && u.Transcript == nil)
	if p := s.Progress; u.Transcript == nil && s.Connected && s.Running && draftPhase(p) && (p.Text != "" || p.Truncated) {
		gap()
		start := len(out)
		e := Entry{Role: "draft", Text: p.Text, Clipped: p.Truncated, UnsafeLinks: s.progressUnsafeLinks}
		var content []bodyLine
		if u.cache != nil {
			content = u.cache.draftRows(e, l.text, u.Theme)
		} else {
			content = entryBody(e, l.text, u.Theme)
		}
		for _, b := range content {
			mark := b.seam
			if mark == "" {
				mark = u.Theme.symbol("⋮", ":")
			}
			out = append(out, displayRow{content: b.text, role: "draft", seam: mark})
		}
		if u.collect != nil && len(out) > start {
			u.collect.entryRanges = append(u.collect.entryRanges, scrollEntryRange{id: scrollEntryID{ordinal: -1}, start: start, end: len(out)})
		}
	} else if u.cache != nil {
		u.cache.draft = cachedDraft{}
	}
	if len(out) == 0 && !s.Connected {
		out = append(out, displayRow{content: textLine("接続中…", meta)})
	}
	return out
}

// The chat composer and question editor use the same grapheme and cursor
// geometry, including the empty row after a trailing newline.
func editorLines(input string, cursor, textWidth int, color style) ([]line, int, int) {
	var parts []line
	row, col, pos, cursorRow, cursorCol := 0, 0, 0, 0, 0
	current := line(nil)
	// Cursor positions are byte offsets, wrapping uses cell widths. Avoid
	// sentence/word lookahead and splitting each glyph a second time.
	rest, state := SafeText(input), -1
	for len(rest) > 0 {
		str, tail, w, next := uniseg.FirstGraphemeClusterInString(rest, state)
		rest, state = tail, next
		start, end := pos, pos+len(str)
		if str == "\t" {
			w = 4
		}
		if str != "\n" && col+w > textWidth {
			parts = append(parts, current)
			current = nil
			row++
			col = 0
		}
		if cursor >= start && cursor < end {
			cursorRow, cursorCol = row, col
		}
		if str == "\n" {
			parts = append(parts, current)
			current = nil
			row++
			col = 0
		} else {
			if w > textWidth {
				str = "�"
				w = 1
			}
			if str == "\t" {
				for range 4 {
					current = append(current, glyph{text: " ", width: 1, style: color})
				}
			} else {
				current = append(current, glyph{text: str, width: w, style: color})
			}
			col += w
		}
		pos = end
		if cursor == end {
			cursorRow, cursorCol = row, col
		}
	}
	if pos == 0 {
		cursorRow, cursorCol = 0, 0
	}
	parts = append(parts, current)
	if cursorCol >= textWidth {
		cursorRow++
		cursorCol = 0
	}
	for cursorRow >= len(parts) {
		parts = append(parts, nil)
	}
	return parts, cursorRow, cursorCol
}

func composer(s Snapshot, u UIState, l layout) ([]line, int, int, int, string) {
	label := "you"
	command := strings.HasPrefix(u.Input, "/") && !u.Pasted
	if command && len(menuOptions(s, u)) == 0 {
		// A path or a literal slash-prefixed message is still a chat input.
		_, command = submittedCommand(u.Input)
	}
	if command {
		label = "cmd"
	}
	input, cursor := u.Input, min(max(0, u.Cursor), len(u.Input))
	if u.Secret {
		maskedCursor := min(64, uniseg.GraphemeClusterCount(input[:cursor]))
		input = strings.Repeat("*", min(64, uniseg.GraphemeClusterCount(input)))
		cursor = maskedCursor
	}
	prompt := textLine(u.Theme.symbol("›", ">")+" ", visualStyle(stateYou))
	if label == "cmd" {
		prompt = joined(u.Theme.roleLine(" "+label+" ", chipColor), textLine(" ", normal), prompt)
	}
	textWidth := max(1, l.main-prompt.width()-1)
	placeholder := ""
	if input == "" {
		placeholder = "Input or /"

		switch {
		case !s.Connected && s.Status == "connecting":
			placeholder = "接続中"
		case !s.Connected:
			placeholder = "接続が切れています。入力は続けられます"
		case runtime(s) == "stopped":
			placeholder = "停止済み　/resume で再開"
		case runtime(s) == "failed":
			placeholder = "会話の開始に失敗しました。原因を確認してください"
		}
	}
	color := normal
	color.reverse = u.Selected
	parts, cursorRow, cursorCol := editorLines(input, cursor, textWidth, color)
	limit := max(1, min(8, l.height/5))
	start := max(0, cursorRow-limit+1)
	end := min(len(parts), start+limit)
	if placeholder != "" {
		parts[0] = textLine(placeholder, visualStyle(dimColor)).clip(textWidth)
	}
	rows := make([]line, 0, end-start+1)
	// Keep transferred files on the same surface as the draft. They
	// must never appear inside a password field or a command picker.
	if u.attachments != "" && !u.Secret && u.Picker == nil && u.Sheet == nil && !command && l.height >= 6 {
		rows = append(rows, textLine("  "+tail(u.attachments, max(1, l.main-3), u.Theme), meta).clip(l.main))
		cursorRow++
	}
	for i, p := range parts[start:end] {
		prefix := textLine(strings.Repeat(" ", prompt.width()), normal)
		if i == 0 {
			prefix = prompt
		}
		rows = append(rows, joined(prefix, p).clip(l.main))
	}
	panelBackground(rows, u.Theme, l.main)
	return rows, cursorRow - start, min(l.main-1, prompt.width()+cursorCol), len(parts) - (end - start), label
}

func rule(u UIState, l layout, overflow int, label string) line {
	value := ""
	switch {
	case u.Selected:
		if l.height < 16 {
			value = "入力・貼り付けで置換  Esc 選択を解除"
		}
	case u.Pasted:
		value = "pasted: Enter submits; registered commands run"

	case u.Scroll > 0 || u.Transcript != nil:
		value = fmt.Sprintf("scrollback: %d lines below; PgDn returns", u.Scroll)
		if u.Transcript != nil && u.Transcript.Newer {
			value = fmt.Sprintf("scrollback: %d lines below in page; PgDn continues", u.Scroll)
		}
	case u.View == ViewSplit && l.width < 119:
		value = "現在は会話のみ。120列以上で分割表示に戻ります。"
	}

	if overflow > 0 {
		if value != "" {
			value += "  "
		}
		value += fmt.Sprintf("+%d lines", overflow)
	}
	mark := u.Theme.symbol("─", "-")
	if value == "" {
		return nil
	}
	value = tail(value, max(0, l.width-4), u.Theme)
	return textLine(mark+" "+value+" "+strings.Repeat(mark, max(0, l.width-uniseg.StringWidth(value)-3)), meta).clip(l.width)
}
func keybar(s Snapshot, u UIState, l layout) line {
	var value string
	switch {
	case u.Selected:
		value = "入力・貼り付けで置換  Esc 選択を解除"
	case u.Busy:
		value = "Ctrl+C 待機を中止　Ctrl+D 画面を閉じる"

	default:
		return nil
	}
	return l.gutter("", "", textLine(value, meta)).clip(l.width)
}

// A slash menu or picker has one boundary, above its choices and input.
// Keep the actions with the title so they never separate items from input.
func panelRule(u UIState, l layout, overflow int, hasCandidates bool) line {
	if u.Picker == nil && u.Selected {
		return panelHeading(&Picker{Title: "コマンド", keys: "入力・貼り付けで置換  Esc 選択を解除"}, u.Theme, l.width, true)
	}
	return panelHeading(u.Picker, u.Theme, l.width, hasCandidates)
}

// Group the command input and its choices even when conversation text
// happens to look like a list. The heading and markers also work in plain
// terminals, where padding for a background would have no benefit.
func panelBackground(rows []line, t Theme, width int) {
	if t.NoColor || t.Plain || t.Depth == Color16 {
		return
	}
	for i, row := range rows {
		row = row.clip(width)
		for j := range row {
			if row[j].style.bg == colorNone {
				row[j].style.bg = chipColor
				if row[j].style.fg == colorNone {
					row[j].style.fg = chipColor
				}
			}
		}
		rows[i] = append(row, textLine(strings.Repeat(" ", width-row.width()), visualStyle(chipColor))...)
	}
}

func RenderFrame(s Snapshot, u UIState, width, height int) Frame {
	l := makeLayout(width, height)
	if p := u.Picker; p != nil && p.Kind == "command" && len(p.Commands) > 0 && p.Commands[0] == "/stop main" {
		next := stopPicker(s, u)
		next.Selection, next.Offset = p.Selection, p.Offset
		u.Picker = next
	}
	if u.Now.IsZero() {
		u.Now = time.Now()
	}
	view := u.View.effective(width)
	if u.Picker != nil && u.Picker.Kind == "purposes" {
		return renderPurposeEditor(u, l, view)
	}
	if u.Parent == nil {
		for i := range u.Viewer.Rows {
			if u.Viewer.Rows[i].ID == s.ID {
				u.Parent = &u.Viewer.Rows[i]
				break
			}
		}
	}
	if u.analysis != nil {
		return renderAnalysisScreen(u, l, view)
	}
	if u.usageOpen() {
		return renderUsageScreen(s, u, l, view)
	}
	if u.cache != nil {
		if f, ok := u.cache.inputFrame(s, u, width, height); ok {
			return f
		}
		u.cache.cardFrame++
		defer u.cache.pruneCardRows()
		if view == ViewOrchestration && u.cache.conversation.valid {
			u.cache.releaseConversation()
		}
		if view == ViewChat {
			u.cache.releaseWorkCards()
		}
		u.index = u.cache.prepare(s, u)
	} else {
		var temporary bodyCache
		u.index = temporary.prepare(s, u)
	}
	f := Frame{Width: l.width, Height: l.height}
	f.View = view
	f.HideCursor = u.Picker != nil && u.Picker.Kind != "file"
	if l.height == 0 {
		return f
	}
	if width < 20 || height < 6 {
		if u.Review != nil && u.Review.Open {
			f.paintReview(make([]line, f.Height), u)
			return f
		}
		hasCandidates := len(menuOptions(s, u)) > 0
		if (u.Picker != nil || hasCandidates) && l.height >= 3 {
			// This compact layout has no transcript. Replace the ordinary
			// header with the active panel to preserve its current choice.
			f.Lines = append(f.Lines, panelRule(u, l, 0, hasCandidates).paint(u.Theme))
			budget := l.height - 3
			var rows []line
			if f.HideCursor {
				budget++ // no composer
			}
			if u.Picker != nil {
				rows, f.PickerOffset = pickerOptions(u.Picker, u, l, budget)
			} else {
				rows, f.MenuOffset = commandSheetWithin(s, u, l, budget)
			}
			for _, row := range rows {
				f.Lines = append(f.Lines, row.clip(l.width).paint(u.Theme))
			}
		} else {
			heading := header(s, u, l)
			if l.height > 1 && u.Review != nil && u.Review.Badge != "" {
				f.reviewBadgeHit(heading)
			}
			f.Lines = append(f.Lines, heading.paint(u.Theme))
		}
		if f.HideCursor {
			for len(f.Lines) < l.height-1 {
				f.Lines = append(f.Lines, "")
			}
			f.CursorY = max(0, l.height-2)
		} else if l.height > 1 {
			for len(f.Lines) < l.height-2 {
				f.Lines = append(f.Lines, "")
			}
			text := u.Input
			cursor := uniseg.StringWidth(text[:min(len(text), max(0, u.Cursor))])
			if u.Secret {
				cursor = min(64, uniseg.GraphemeClusterCount(text[:min(len(text), max(0, u.Cursor))]))
				text = strings.Repeat("*", min(64, uniseg.GraphemeClusterCount(text)))
			}
			color := normal
			if u.Selected {
				color.reverse = true
			}
			f.Lines = append(f.Lines, textLine(text, color).clip(l.width).paint(u.Theme))
			f.CursorX = min(max(0, l.width-1), cursor)
			f.CursorY = len(f.Lines) - 1
		}
		f.Lines = append(f.Lines, statisticsBar(s, u, l).paint(u.Theme))
		if len(f.Lines) > l.height {
			drop := len(f.Lines) - l.height
			f.Lines = f.Lines[drop:]
			f.CursorY = max(0, f.CursorY-drop)
		}
		return f
	}
	input, cy, cx, overflow, label := composer(s, u, l)
	panel := u.Picker != nil || (label == "cmd" && u.Sheet == nil)
	if f.HideCursor {
		// Only file completion still edits the underlying composer.
		input, cy, cx, overflow = nil, 0, 0, 0
	}
	full := l
	if f.View == ViewChat {
		// Center the reading column, never individual lines. The two-cell
		// gutter travels with the body. Header, dock and editor stay full width.
		l.text = min(chatReadingColumns, max(1, l.main-2))
		f.ConversationX = max(0, (l.main-l.text-2)/2)
	}
	if f.View == ViewSplit {
		l = applySplitWidths(l, u.splitConfig)
	}
	// Chat is the conversation alone; children show in its one-line dock.
	// The work pane belongs to Split.
	var attention []line
	if u.cache != nil {
		attention = u.cache.attentionRows(s, u, full)
	} else {
		attention = attentionBand(s, u, full)
	}
	footer := len(attention) + 2 + len(input) // rule, composer, permanent statistics row
	var hints line
	if l.height >= 16 && !panel {
		hints = keybar(s, u, full)
		if len(hints) > 0 {
			footer++
		}
	}
	dockUI := u
	if f.View == ViewOrchestration && dockUI.Busy {
		dockUI.Outbox = "処理結果を待っています。"
	}
	states := stateDock(s, dockUI, l)
	notifications := notificationDock(dockUI, l)

	// Both Split panes start on the same row below the header gap.
	blank := 0
	if l.height >= 20 {
		blank = 1
	}
	minimum := 3
	if l.height >= 20 {
		minimum = l.height * 2 / 5
	}
	if u.Picker != nil && u.Picker.Kind == "permission-once" {
		// Permission scopes take priority over old conversation and dock rows.
		minimum = 1
		states = nil
		notifications = nil
	}
	if panel {
		// Even a short terminal needs room for the current selection.
		minimum = min(minimum, max(0, l.height-1-blank-footer-1))
	}
	maxDock := max(0, l.height-1-blank-footer-minimum)
	// Sheets and child detail yield room to state/errors above the Rule. Keeping
	// an old conversation on screen never hides an uncertain-send retry notice.
	statusBudget := maxDock
	if panel {
		statusBudget = max(0, maxDock-1)
	}
	if len(states)+len(notifications) > statusBudget {
		states = states[:min(len(states), max(0, statusBudget-len(notifications)))]
	}
	if len(notifications) > statusBudget {
		notifications = notifications[:statusBudget]
	}
	available := max(0, maxDock-len(states)-len(notifications))
	clipDock := func(rows []line, limit int, title string) []line {
		if len(rows) <= limit {
			return rows
		}
		if limit == 0 {
			return nil
		}
		hidden := len(rows) - limit + 1
		rows = rows[:limit]
		rows[len(rows)-1] = l.gutter(title, "", textLine(fmt.Sprintf("+%d more; type / to search", hidden), meta))
		return rows
	}
	var dock []line
	if f.View == ViewChat && u.Picker == nil {
		dock = childDock(s, u, l, u.Sheet != nil || label == "cmd")
	}
	childBudget := available
	hasCandidates := len(menuOptions(s, u)) > 0
	if hasCandidates {
		childBudget = max(0, available-1)
	}
	dock = clipDock(dock, childBudget, "")
	var choices, extra []line
	if panel {
		budget := max(0, available-len(dock))
		if u.Picker != nil {
			choices, f.PickerOffset = pickerOptions(u.Picker, u, full, budget)
		} else {
			choices, f.MenuOffset = commandSheetWithin(s, u, full, budget)
		}
	}
	title := ""
	if u.Sheet != nil {
		title = u.Sheet.Title
		if u.Theme.ASCII {
			title = strings.ReplaceAll(title, " · ", " / ")
		}
		limit := max(3, min(10, l.height/3))
		limit = min(limit, max(0, available-len(dock)))
		f.SheetHeight = limit
		start := min(u.Sheet.Offset, max(0, len(u.Sheet.Lines)-max(1, limit)))
		f.SheetOffset = start
		for i, v := range u.Sheet.Lines[start:min(len(u.Sheet.Lines), start+limit)] {
			role := ""
			if i == 0 {
				role = title
			}
			extra = append(extra, l.gutter(role, "", textLine(v, normal)))
		}
	}
	dock = append(dock, clipDock(extra, max(0, available-len(dock)), title)...)
	dock = append(dock, states...)
	dock = append(dock, notifications...)
	gap := 0
	if l.height >= 24 && len(dock) > 0 && len(dock)+len(choices) < maxDock {
		gap = 1
	}
	room := max(0, l.height-1-blank-footer-len(dock)-len(choices)-gap)
	var topology OrchestrationSnapshot
	if f.View != ViewChat {
		if u.cache != nil {
			topology.cards, topology.beads = u.cache.workCards(s, u)
		} else {
			topology.cards, topology.beads = buildWorkCards(s, u.Viewer, u.Now, u.displayNames, u.displayRouteMarks)
		}
	}
	// Compact Split always starts with the main card. Leave the chat
	// status in place if the card cannot fit or has no reliable state.
	railHeight := room + gap + len(dock)
	mainVisible := f.View == ViewSplit && railHeight >= 4 && len(topology.cards) > 0 &&
		topology.cards[0].foreground && topology.cards[0].now != ""
	var pulseRow line
	if f.View == ViewChat || (f.View == ViewSplit && !mainVisible) {
		pulseRow = pulse(s, u, l)
	}
	conversationRoom := room
	if pulseRow != nil {
		conversationRoom = max(0, room-1)
	}
	f.ConversationHeight = conversationRoom
	f.ConversationY, f.ConversationWidth = 1+blank, l.main
	if f.View == ViewChat {
		f.ConversationWidth = min(l.main, l.text+2)
	}
	var body []displayRow
	if f.View != ViewOrchestration {
		if u.cache != nil {
			body = u.cache.conversationRows(s, u, l)
		} else {
			body = conversation(s, u, l)
		}
	}
	f.ConversationRows = len(body)
	f.ScrollMax = max(0, len(body)-conversationRoom)
	scroll := min(max(0, u.Scroll), f.ScrollMax)
	end := max(0, len(body)-scroll)
	start := max(0, end-conversationRoom)
	visible := body[start:end]
	var headerRow line
	if u.cache != nil {
		headerRow = u.cache.header(s, u, l)
	} else {
		headerRow = header(s, u, l)
	}
	rows := []line{headerRow}
	for range blank {
		rows = append(rows, nil)
	}
	if f.View == ViewOrchestration {
		var pane []line
		f.OrchestrationY, f.OrchestrationHeight = f.ConversationY, conversationRoom
		pane, f.OrchestrationOffset, f.OrchestrationMax = f.cardPane(topology, u, l.main, conversationRoom, false)
		u.OrchestrationScroll = f.OrchestrationOffset
		rows = append(rows, pane...)
	} else {
		for _, r := range visible {
			if r.work != nil && r.work.active {
				if r.role == "work" {
					// Keep the disclosure control and click target stationary
					// while the work starts, animates and completes.
					r.seam = u.Theme.spinner(u.Now.UnixMilli())
				} else {
					r.content = r.work.rowWithMark(marksFor(u, s), l.text, u.Theme, true, u.Now.UnixMilli())
				}
			}
			rows = append(rows, l.row(r))
		}
	}
	for len(rows) < 1+blank+conversationRoom {
		rows = append(rows, nil)
	}
	if pulseRow != nil {
		rows = append(rows, pulseRow)
	}
	if gap > 0 {
		rows = append(rows, nil)
	}
	rows = append(rows, dock...)
	if l.rail > 0 {
		railTop := 1 + blank
		var rail []line
		if f.View == ViewSplit {
			f.OrchestrationY, f.OrchestrationHeight = railTop, len(rows)-railTop
			rail, f.OrchestrationOffset, f.OrchestrationMax = f.cardPane(topology, u, l.rail, f.OrchestrationHeight, true)
		} else {
			rail = childRail(s, u, l, len(rows)-railTop)
		}
		for i, right := range rail {
			at := railTop + i
			left := rows[at].clip(l.main)
			rows[at] = joined(left, textLine(strings.Repeat(" ", l.main-left.width()+3), normal), right.clip(l.rail))
		}
	}
	rows = append(rows, attention...)
	if len(hints) > 0 {
		rows = append(rows, hints)
	}
	if panel {
		rows = append(rows, panelRule(u, full, overflow, hasCandidates))
		panelBackground(choices, u.Theme, full.width)

		rows = append(rows, choices...)
	} else {
		rows = append(rows, rule(u, full, overflow, label))
	}
	f.CursorY = len(rows) + cy
	f.CursorX = max(0, cx)
	if f.HideCursor {
		f.CursorY = max(0, len(rows)-1)
	}
	rows = append(rows, input...)
	if u.cache != nil {
		rows = append(rows, u.cache.statistics(s, u, full))
	} else {
		rows = append(rows, statisticsBar(s, u, full))
	}
	// Reuse one plain inset for the frame instead of allocating a row
	// of styled padding cells for each visible history line.
	inset := strings.Repeat(" ", f.ConversationX)
	if u.Review != nil && u.Review.Open {
		if inset != "" {
			margin := textLine(inset, normal)
			for i := f.ConversationY; i < f.ConversationY+len(visible); i++ {
				rows[i] = joined(margin, rows[i].clip(f.ConversationWidth))
			}
		}
		f.paintReview(rows, u)
		return f
	}
	if u.cardUI.selected != "" && f.paintCardDetail(rows, topology.cards, s, u) {
		return f
	}
	if u.Review != nil && u.Review.Badge != "" {
		f.reviewBadgeHit(headerRow)
	}
	for i, r := range rows[:min(len(rows), l.height)] {
		if inset != "" && i >= f.ConversationY && i < f.ConversationY+len(visible) {
			f.Lines = append(f.Lines, inset+r.clip(f.ConversationWidth).paint(u.Theme))
		} else {
			f.Lines = append(f.Lines, r.clip(l.width).paint(u.Theme))
		}
		// No extra glyph walk for the ordinary, link-free row. Restrict hits
		// to visible conversation text, excluding persistent UI and overlays.
		if u.Theme.Hyperlinks && !panel && i >= f.ConversationY && i < f.ConversationY+len(visible) &&
			strings.Contains(f.Lines[i], "\x1b]8;;") {
			f.recordLinks(i+1, r)
		}
	}
	f.CursorY = min(f.CursorY, l.height-1)
	if u.cache != nil {
		u.cache.rememberFrame(s, u, width, height, f, f.CursorY-cy, len(input), overflow)
	}
	return f
}

func selectionLabel(s sessionstore.RuntimeSelection, t Theme) string {
	name := s.Name
	if name == "" {
		name = s.Model
	}
	provider := modelcatalog.ProviderName(s.Provider)
	if s.Provider == "openai-codex" {
		provider = "Codex"
	}
	if provider != "" {
		name = provider + t.symbol(" · ", " / ") + name
	}
	if s.Effort != "" {
		name += t.symbol(" · ", " / ") + string(s.Effort)
	}
	if s.Fast {
		name += t.symbol(" · ", " / ") + "fast on"
	}
	return SafeText(name)
}
