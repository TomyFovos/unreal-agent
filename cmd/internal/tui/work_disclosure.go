package tui

import (
	"path"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// The event loop replaces this set on edits so cached frames can compare
// snapshots by identity. A work group is anchored to its first loaded item.
type workDisclosure map[sessionstore.Sequence]bool

func (d *workDisclosure) contains(seq sessionstore.Sequence) bool {
	return d != nil && (*d)[seq]
}

func (c *conversationCache) workChanged(u UIState) bool {
	return c.details != u.ToolDetails || c.hiddenWork != u.splitConfig.HideWorkHistory || c.opened != u.opened
}

// Only rows from the frame the user saw are eligible. Use screen cells,
// excluding the rail, footer, modal input, loading rows and the empty gap.
func (u UIState) visibleWork(f Frame) []displayRow {
	if u.cache == nil || u.ToolDetails || u.splitConfig.HideWorkHistory || f.View == ViewOrchestration ||
		u.Picker != nil || u.Sheet != nil || u.analysis != nil || u.Secret || len(u.MenuOptions) != 0 {
		return nil
	}
	rows := u.cache.conversation.rows
	if f.ConversationRows != len(rows) {
		return nil
	}
	end := len(rows) - min(max(0, u.Scroll), f.ScrollMax)
	return rows[max(0, end-f.ConversationHeight):end]
}

func (u UIState) workClick(f Frame, k Key) sessionstore.Sequence {
	rows := u.visibleWork(f)
	x, y := k.MouseX-f.ConversationX, k.MouseY-f.ConversationY-1
	if k.Paste || y < 0 || y >= len(rows) || rows[y].role != "work" || x < 1 ||
		x > f.ConversationWidth || x > rows[y].content.width()+2 {
		return 0
	}
	return rows[y].historyBoundary
}

func (u UIState) workPicker(f Frame) *Picker {
	p := &Picker{Kind: "work-history", Title: "作業履歴", Hint: "Esc 戻る　Enter 開閉"}
	rows := u.visibleWork(f)
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		if r.role != "work" {
			continue
		}
		action := "開く"
		if u.opened.contains(r.historyBoundary) {
			action = "閉じる"
		}
		p.workRows = append(p.workRows, r.historyBoundary)
		p.Options = append(p.Options, action+"　"+r.content.plain())
	}
	if len(p.workRows) == 0 {
		return nil
	}
	return p
}

// Recheck picker targets by sequence after a live update. Dropped pages
// cannot leave an ever-growing list of open items in a long conversation.
func (u *UIState) toggleWork(id sessionstore.Sequence) bool {
	next := workDisclosure{}
	found := false
	for _, row := range u.cache.conversation.rows {
		if row.role != "work" {
			continue
		}
		seq := row.historyBoundary
		if seq == id {
			found = true
		}
		if u.opened.contains(seq) != (seq == id) {
			next[seq] = true
		}
	}
	if found {
		u.opened = &next
		if len(next) == 0 {
			u.opened = nil
		}
	}
	return found
}

// A long expansion at the live tail can push its own header out of view.
// Keep the header and first detail reachable without moving a visible one.
func (u UIState) revealedScroll(f Frame, id sessionstore.Sequence) int {
	top := f.ScrollMax - min(u.Scroll, f.ScrollMax)
	for i, r := range u.cache.conversation.rows {
		if r.role == "work" && r.historyBoundary == id {
			if i < top || i+1 >= top+f.ConversationHeight {
				return max(0, f.ScrollMax-i)
			}
			break
		}
	}
	return u.Scroll
}

// The ordinary Ctrl+O renderer supplies status, failure reasons, sanitised
// targets and live updates. A mixed response keeps its dispatch chip and
// main answer outside this block, exactly once.
func appendWorkDetails(out []displayRow, group []Entry, s Snapshot, u UIState, l layout, marks map[session.ID]string) []displayRow {
	u.ToolDetails = true
	for _, e := range group {
		if e.Role == "peer" || e.Role == "child" {
			label := "報告"
			if mark := marks[session.ID(e.PeerID)]; mark != "" {
				label += " [" + mark + "]"
			}
			preview := topologyText(e.Text, l.text)
			row := textLine(strings.TrimSpace(label+" "+preview), meta).clip(l.text)
			out = append(out, displayRow{content: row, historyBoundary: e.Sequence})
			continue
		}
		calls := e.Calls
		e.Calls = nil
		for _, r := range calls {
			if r.Name != "SubagentStart" && !r.nativeAgent() {
				e.Calls = append(e.Calls, r)
			}
		}
		if len(e.Calls) == 0 {
			continue
		}
		var chips []bodyLine
		var timed bool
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
			u.collect.patches = append(u.collect.patches, chipPatch{workDetails: true, start: start, end: len(out), entry: e, rangeIndex: len(u.collect.entryRanges), timed: timed})
			id := scrollEntryID{sequence: e.Sequence, ordinal: -2}
			u.collect.entryRanges = append(u.collect.entryRanges, scrollEntryRange{id: id, start: start, end: len(out)})
		}
	}
	return out
}

// Never derive a title from the child's free-form text. Its viewer label
// and mark are already public in the work pane.
func workLabels(s Snapshot, u UIState) map[session.ID]string {
	rows := children(u, s)
	labels := make(map[session.ID]string, len(rows))
	for _, r := range rows {
		labels[r.ID] = r.Label
	}
	return labels
}

func reportTitle(label, mark string) string {
	label = safeCardText(strings.SplitN(label, "\n", 2)[0])
	if label == "" || mark == "" {
		return ""
	}
	return "報告 [" + mark + "] " + label
}

// The latest visible receipt is authoritative for its target. Only file
// tools have a safe file name in this field, never print a shell command.
func fileWorkLabel(calls []Receipt) string {
	for i := len(calls) - 1; i >= 0; i-- {
		r := calls[i]
		if r.Name == "SubagentStart" || r.nativeAgent() {
			continue
		}
		name, target := displayTool(r.Name, r.Target)
		action := ""
		switch strings.ToLower(name) {
		case "read":
			action = "ファイルの確認"
		case "edit", "write", "multiedit":
			action = "ファイルの編集"
		case "viewimage":
			action = "画像の確認"
		default:
			return ""
		}
		if target == "" {
			return ""
		}
		base := path.Base(strings.ReplaceAll(protectedCardText(target), "\\", "/"))
		return action + "　" + safeCardText(base)
	}
	return ""
}

// A renamed child changes one line per report, never the surrounding
// conversation's height or entry ranges. Skip the scan on ordinary ticks.
func (v *conversationCache) refreshWorkTitles(s Snapshot, u UIState, l layout) {
	changed := false
	for _, r := range children(u, s) {
		if previous, ok := v.workTitles[r.ID]; ok && previous != r.Label {
			v.workTitles[r.ID] = r.Label
			changed = true
		}
	}
	if !changed {
		return
	}
	marks := marksFor(u, s)
	for i := range v.rows {
		r := &v.rows[i]
		if r.work == nil || r.work.tools != 0 || len(r.work.reports) != 1 {
			continue
		}
		for id := range r.work.reports {
			r.work.label = reportTitle(v.workTitles[id], marks[id])
		}
		r.content = r.work.row(marks, l.text, u.Theme)
	}
}
