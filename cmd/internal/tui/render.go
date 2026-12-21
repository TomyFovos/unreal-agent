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
	Spend                 []ledgerusage.Spend
	spendStatus           spendStatus
	spendUpdatedAt        time.Time
	PermissionDismissed   string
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
	Lines                            []string
	CursorX, CursorY                 int  // zero-based hardware cursor coordinates
	HideCursor                       bool // a modal picker owns the keyboard
	Width, Height                    int
	ConversationHeight, ScrollMax    int
	ConversationRows                 int
	ConversationY, ConversationWidth int
	MenuOffset                       int
	PickerOffset                     int
	SheetOffset                      int
	SheetHeight                      int
	View                             ViewMode
	OrchestrationHeight              int
	OrchestrationOffset              int
	OrchestrationMax                 int
}

type displayRow struct {
	content    line
	role, seam string
	work       *backgroundWork
	// A boundary or folded row has no ordinary entry range. Keep the
	// page of the first entry contributing to a visible fold.
	historyBoundary sessionstore.Sequence
}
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
// l.text = chat and l.rail = work. The composer (which renders before the
// body) reads this same layout, so its wrapping follows the chat width.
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
	name := SafeText(string(s.ID))
	state, role := "入力待ち", bandNeutral
	elapsed := ""
	switch connection(s, u.Now) {
	case "connecting":
		state, role = u.Theme.spinner(u.Now.UnixMilli())+" 接続中", bandWarn
	case "reconnecting":
		state, role = u.Theme.spinner(u.Now.UnixMilli())+" 再接続中", bandWarn
	case "resyncing":
		state, role = u.Theme.spinner(u.Now.UnixMilli())+" 再同期中", bandWarn
	case "disconnected":
		state, role = "✗ 切断", bandBad
	default:
		switch runtime(s) {
		case "stopped":
			state, role = u.Theme.symbol("▪", "#")+" 停止", bandNeutral
		case "failed":
			state, role = "✗ 失敗", bandBad
		default:
			if mainBusy(s) {
				state, role = "● 稼働中", bandOK
			}
			if backgroundActive(s, u) {
				state, role = u.Theme.spinner(u.Now.UnixMilli())+" "+backgroundLabel(workingChildren(s, u)), bandOK
			}
			if s.Progress != nil && s.Progress.Mode == "compacting" {
				state, role = u.Theme.spinner(u.Now.UnixMilli())+" 会話を圧縮中", bandOK
			}
			if text := modelWaitText(s.Progress); text != "" {
				state, role = text, bandWarn
			}
			if u.Parent != nil && u.Parent.Elapsed.Known {
				elapsed = " " + coarseDuration(u.Parent.Elapsed.Value)
			}
		}
	}
	permissions, shortPermission, permissionRole := "", "", bandNeutral
	if s.Permissions.Enabled {
		switch s.Permissions.Mode {
		case permission.FullAccess:
			permissions, shortPermission, permissionRole = "Full Access", "FULL", bandWarn
		case permission.Ask:
			permissions, shortPermission = "Ask", "ASK"
		case permission.ReadOnly:
			permissions, shortPermission = "Read Only", "RO"
		}
	}
	model := ""
	if s.Selection != nil {
		model = headerModelLabel(*s.Selection, u.Theme)
	}
	build := func() line {
		out := u.Theme.roleLine(name, bandSession)
		for _, part := range []struct {
			text string
			role colorRole
		}{{state + elapsed, role}, {permissions, permissionRole}, {model, bandNeutral}} {
			if part.text != "" {
				out = joined(out, textLine(" ", normal), u.Theme.roleLine(part.text, part.role))
			}
		}
		return out
	}
	if build().width() > l.width {
		model = ""
	}
	if build().width() > l.width {
		elapsed = ""
	}
	if build().width() > l.width {
		permissions = shortPermission
	}
	if row := build(); row.width() > l.width {
		name = middle(name, max(0, textLine(name, normal).width()-(row.width()-l.width)), u.Theme)
	}
	return build().clip(l.width)
}

func headerModelLabel(s sessionstore.RuntimeSelection, t Theme) string {
	name := s.Name
	if name == "" {
		name = s.Model
	}
	provider := modelcatalog.ProviderName(s.Provider)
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
		name += t.symbol(" · ", " / ") + string(s.Effort)
	}
	if s.Fast {
		name += t.symbol(" · ", " / ") + "fast on"
	}
	return topologyText(name, 256)
}

func conversation(s Snapshot, u UIState, l layout) []displayRow {
	entries := s.Entries
	if u.Transcript != nil {
		entries = u.Transcript.Entries
		s.OlderDropped = u.Transcript.Older
	}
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
		// Even an empty user line occupies a colored band.
		if len(out) > 0 && (len(out[len(out)-1].content) > 0 || out[len(out)-1].role == "you") {
			out = append(out, displayRow{})
		}
	}
	lastRole := ""
	work := backgroundPrefix(s.HistoryWorkPrefix)
	var workFrom sessionstore.Sequence
	marks := marksFor(u, s)
	flush := func(active bool) {
		if work.entries > 0 {
			gap()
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
			row := displayRow{content: work.row(marks, l.text, u.Theme), historyBoundary: boundary}
			if active {
				animated := work
				row.work = &animated
			}
			out = append(out, row)
			lastRole = "background"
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
			if e.PeerKind == "ready" {
				continue
			}
			work.add(e)
			if workFrom == 0 {
				workFrom = e.Sequence
			}
			continue
		}
		// The main agent's own tool runs (Bash, Read, ...) fold into the
		// background line; child dispatches stay visible as chips. Ctrl+O
		// tool details keeps every call visible on its own line.
		if !u.ToolDetails && e.Role == "agent" && len(e.Calls) > 0 {
			var keep []Receipt
			for _, c := range e.Calls {
				if c.Name == "SubagentStart" || c.nativeAgent() {
					keep = append(keep, c)
				}
			}
			if folded := len(e.Calls) - len(keep); folded > 0 {
				work.addTools(e, folded)
				if workFrom == 0 {
					workFrom = e.Sequence
				}
				e.Calls = keep
				if e.Text == "" && len(keep) == 0 {
					continue
				}
			}
		}
		flush(false)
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
		if e.Role == "you" {
			gap()
		}
	}
	flush(backgroundTurn(s) && mainBusy(s) && s.Connected && s.Running && u.Transcript == nil)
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
		out = append(out, displayRow{content: textLine("connecting to the host", meta)})
	}
	return out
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
	textWidth := min(l.text, max(1, l.main-prompt.width()))
	placeholder := ""
	if input == "" {
		placeholder = "Ask, or type / for commands"
		if child := focus(u, s); child != "" {
			placeholder = "Message " + string(s.ID) + " about " + string(child)
		}
		switch {
		case !s.Connected && s.Status == "connecting":
			placeholder = "Connecting to the host"
		case !s.Connected:
			placeholder = "Offline; you can keep typing"
		case runtime(s) == "stopped":
			placeholder = "Session stopped; /resume continues it"
		case runtime(s) == "failed":
			placeholder = "Session failed; see above"
		}
	}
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
			color := normal
			if u.Selected {
				color.reverse = true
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
	limit := max(1, min(8, l.height/5))
	start := max(0, cursorRow-limit+1)
	end := min(len(parts), start+limit)
	if placeholder != "" {
		parts[0] = textLine(placeholder, meta).clip(textWidth)
	}
	rows := make([]line, 0, end-start)
	for i, p := range parts[start:end] {
		prefix := textLine(strings.Repeat(" ", prompt.width()), normal)
		if i == 0 {
			prefix = prompt
		}
		rows = append(rows, joined(prefix, p).clip(l.main))
	}
	return rows, cursorRow - start, min(l.main-1, prompt.width()+cursorCol), len(parts) - (end - start), label
}

func rule(u UIState, l layout, overflow int, label string) line {
	value := ""
	switch {
	case u.Selected:
		value = "Type/paste replace   Backspace/Delete erase   Esc/arrows deselect"
	case u.Pasted:
		value = "pasted: Enter submits; registered commands run"
	case u.View.effective(l.width+1) == ViewOrchestration:
		value = fmt.Sprintf("Orchestration: line %d; PgUp/PgDn scroll", u.OrchestrationScroll+1)
	case u.Scroll > 0 || u.Transcript != nil:
		value = fmt.Sprintf("scrollback: %d lines below; PgDn returns", u.Scroll)
		if u.Transcript != nil && u.Transcript.Newer {
			value = fmt.Sprintf("scrollback: %d lines below in page; PgDn continues", u.Scroll)
		}
	case u.View == ViewSplit && l.width < 119:
		value = "Chat; Split returns at 120 columns"
	case u.Viewer.Selected != "" && u.Viewer.Selected != u.Viewer.ParentID:
		value = "focus " + string(u.Viewer.Selected)
	}
	if l.tiny && value == "" {
		value = label
	}
	if overflow > 0 {
		if value != "" {
			value += "  "
		}
		value += fmt.Sprintf("+%d lines", overflow)
	}
	mark := u.Theme.symbol("─", "-")
	if value == "" {
		return textLine(strings.Repeat(mark, l.width), meta)
	}
	value = tail(value, max(0, l.width-4), u.Theme)
	return textLine(mark+" "+value+" "+strings.Repeat(mark, max(0, l.width-uniseg.StringWidth(value)-3)), meta).clip(l.width)
}
func keybar(s Snapshot, u UIState, l layout) line {
	var value string
	switch {
	case u.Selected:
		value = "Type/paste replace  Backspace/Delete erase  Esc/arrows deselect"
	case u.Busy:
		value = "^C cancel waiting   ^D detach"
	case focus(u, s) != "":
		value = u.Theme.symbol("⏎", "enter") + " send to " + string(s.ID) + "   /child-cancel"
	default:
		return nil
	}
	return l.gutter("", "", textLine(value, meta)).clip(l.width)
}

// A slash menu or picker has one boundary, above its choices and input.
// Keep the actions with the title so they never separate items from input.
func panelRule(u UIState, l layout, overflow int, hasCandidates bool) line {
	title, keys := "コマンド", "Enter 開く  Esc 閉じる"
	if p := u.Picker; p != nil {
		title = pickerTitle(p, u.Theme)
		keys = "Enter 決定  Esc 戻る"
		switch {
		case p.Kind == "response-export":
			keys = "Enter 書き出す  Esc 戻る"
		case p.Kind == "file" || p.Kind == "copy" || strings.Contains(p.Hint, "Enter") || strings.Contains(p.Hint, "Esc "):
			// These pickers have their own per-step actions.
			keys = ""
		}
	} else {
		if u.Busy {
			keys = "^C 待機を中止  ^D 切離"
		} else if u.Selected {
			keys = "入力・貼り付けで置換  Esc 選択を解除"
		} else if overflow > 0 {
			keys = fmt.Sprintf("+%d lines", overflow)
		} else if !hasCandidates {
			keys = "Enter 実行"
		} else if l.width >= 56 {
			keys += "  ^C 停止  ^D 切離"
		}
	}
	mark := u.Theme.symbol("─", "-")
	start := textLine(mark+" "+tail(title, max(0, l.width-4), u.Theme)+" ", warningStyle).clip(l.width)
	space := l.width - start.width()
	var end line
	if keys != "" && uniseg.StringWidth(keys)+4 <= space {
		end = textLine(" "+keys+" ", normal)
	}
	return joined(start, textLine(strings.Repeat(mark, space-end.width()), meta), end)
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
	if u.Now.IsZero() {
		u.Now = time.Now()
	}
	view := u.View.effective(width)
	if u.Picker != nil && u.Picker.Kind == "purposes" {
		return renderPurposeEditor(u, l, view)
	}
	if u.analysis != nil {
		return renderAnalysisScreen(u, l, view)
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
	if u.Parent == nil {
		for i := range u.Viewer.Rows {
			if u.Viewer.Rows[i].ID == s.ID {
				u.Parent = &u.Viewer.Rows[i]
				break
			}
		}
	}
	f := Frame{Width: l.width, Height: l.height}
	f.View = view
	f.HideCursor = u.Picker != nil && u.Picker.Kind != "file"
	if l.height == 0 {
		return f
	}
	if width < 20 || height < 6 {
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
			f.Lines = append(f.Lines, header(s, u, l).paint(u.Theme))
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
	inputLayout := l
	if view == ViewSplit {
		inputLayout = applySplitWidths(l, u.splitConfig)
	}
	input, cy, cx, overflow, label := composer(s, u, inputLayout)
	panel := u.Picker != nil || (label == "cmd" && u.Sheet == nil)
	if f.HideCursor {
		// Only file completion still edits the underlying composer.
		input, cy, cx, overflow = nil, 0, 0, 0
	}
	full := l
	if f.View == ViewChat {
		// Chat is the conversation alone: use the whole width, not the
		// 100-column reading width the other views keep.
		l.text = max(1, l.main-2)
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
		dockUI.Outbox = "request pending"
	}
	states := stateDock(s, dockUI, l)
	notifications := notificationDock(dockUI, l)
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
		if u.Sheet.usage {
			u.Sheet = usageSheet(s, u, l.main, u.Sheet.Offset)
		}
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
	pulseRow := pulse(s, u, l)
	if f.View == ViewOrchestration {
		pulseRow = nil
	}
	conversationRoom := room
	if pulseRow != nil {
		conversationRoom = max(0, room-1)
	}
	f.ConversationHeight = conversationRoom
	f.ConversationY, f.ConversationWidth = 1+blank, l.main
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
	if blank > 0 {
		rows = append(rows, nil)
	}
	var topology OrchestrationSnapshot
	if f.View != ViewChat {
		if u.cache != nil {
			topology.cards, topology.beads = u.cache.workCards(s, u)
		} else {
			topology.cards, topology.beads = buildWorkCards(s, u.Viewer, u.Now, u.displayNames, u.displayRouteMarks)
		}
	}
	if f.View == ViewOrchestration {
		var pane []line
		f.OrchestrationHeight = conversationRoom
		pane, f.OrchestrationOffset, f.OrchestrationMax = orchestrationPane(topology, u, l.main, conversationRoom, false)
		u.OrchestrationScroll = f.OrchestrationOffset
		rows = append(rows, pane...)
	} else {
		for _, r := range visible {
			if r.work != nil {
				r.content = r.work.rowWithMark(marksFor(u, s), l.text, u.Theme, true, u.Now.UnixMilli())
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
			railTop = 1
			if blank > 0 {
				rows[1] = textLine("Chat", strong)
			}
			f.OrchestrationHeight = len(rows) - railTop
			rail, f.OrchestrationOffset, f.OrchestrationMax = orchestrationPane(topology, u, l.rail, f.OrchestrationHeight, true)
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
		panelBackground(input, u.Theme, full.width)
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
	for _, r := range rows[:min(len(rows), l.height)] {
		f.Lines = append(f.Lines, r.clip(l.width).paint(u.Theme))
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
