package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/markdown"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/secretguard"
)

func children(u UIState, s Snapshot) []viewer.Row {
	if u.index != nil {
		return u.index.children
	}
	var rows []viewer.Row
	parents := make(map[session.ID]viewer.Liveness, len(u.Viewer.Rows))
	parentResync := false
	for _, r := range u.Viewer.Rows {
		parents[r.ID] = r.Runtime
		if r.ID == s.ID && r.NeedsResync {
			parentResync = true
		}
	}
	for _, r := range u.Viewer.Rows {
		if r.ID != s.ID && r.ParentID != "" {
			if runtime := parents[r.ParentID]; runtime != "" && r.ParentRuntime != viewer.RuntimeStopped {
				r.ParentRuntime = runtime
			}
			if parentResync {
				r.NeedsResync = true
			}
			rows = append(rows, r)
		}
	}
	return rows // Preserve viewer lineage/ID ordering through every state update.
}
func focus(u UIState, s Snapshot) session.ID {
	if u.Viewer.Selected == s.ID {
		return ""
	}
	for _, r := range children(u, s) {
		if r.ID == u.Viewer.Selected {
			return r.ID
		}
	}
	return ""
}
func observed(r viewer.Row) bool { return r.Generation != "" || r.Cursor > 0 }

// Legacy chat receipts migrate with the chat redesign; cards and docks use visualState.
func childState(r viewer.Row, s Snapshot, t Theme) (string, string, style, bool) {
	if f := r.Finish; f != nil {
		switch f.Status {

		case "success":
			return t.symbol("✓", "+"), "finished: success", successStyle, true
		case "failure", "failed", "error":
			return t.symbol("✗", "x"), "finished: " + SafeText(f.Status), failureStyle, true
		default:
			return "!", "finished: " + SafeText(f.Status), warningStyle, true
		}
	}
	if !s.Connected || r.NeedsResync {
		return "?", "unknown", warningStyle, false
	}
	switch childVisualState(r, s) {
	case stateStarting, stateQueued:
		mark, text, style := childVisualState(r, s).presentation(t)
		return mark, text, style, false
	case stateUsageWait:
		return t.symbol("◌", "."), llm.UsageLimitWaiting(r.UsageWaitUntil), warningStyle, false
	case stateEnded:
		return t.symbol("▪", "#"), "ended (no Finish)", meta, true
	case stateCanceled:
		return t.symbol("⊘", "-"), "canceled", normal, true
	}
	switch r.ParentOperationStatus {
	case operation.StatusCompleted:
		return t.symbol("▪", "#"), "ended (no Finish)", meta, true
	case operation.StatusFailed:
		return t.symbol("✗", "x"), "failed", failureStyle, true
	case operation.StatusCanceled:
		return t.symbol("⊘", "-"), "canceled", normal, true
	case operation.StatusReady, operation.StatusCanceling:
		return t.symbol("▸", ">"), "running", liveStyle, false
	case operation.StatusAwaiting:
		return t.symbol("◌", "."), "queued", meta, false
	}
	return "?", "unknown", warningStyle, false
}
func childAttemptID(r viewer.Row) operation.ID {
	if r.ParentAttemptID != "" {
		return r.ParentAttemptID
	}
	return r.ParentOperationID
}
func childElapsed(r viewer.Row, s Snapshot, u UIState) string {
	if !s.Connected && r.Finish == nil {
		return ""
	}
	if r.End != nil && r.Elapsed.Known {
		return coarseDuration(r.Elapsed.Value)
	}
	for _, p := range u.Viewer.Rows {
		if p.ID == r.ParentID {
			for _, op := range p.Operations {
				if op.ID == childAttemptID(r) && op.Elapsed.Known {
					return coarseDuration(op.Elapsed.Value)
				}
			}
		}
	}
	if r.Elapsed.Known {
		return coarseDuration(r.Elapsed.Value)
	}
	return ""
}

// coarseDuration drops seconds past the first minute: cards show how long
// work has run, not a stopwatch.
func coarseDuration(d time.Duration) string {
	if d < time.Hour && d >= time.Minute {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return duration(d)
}
func focusRows(r viewer.Row, rows []viewer.Row, s Snapshot, u UIState, l layout) []line {
	state := childVisualState(r, s)
	_, word, st := state.presentation(u.Theme)
	if state == stateUsageWait {
		word = llm.UsageLimitWaiting(r.UsageWaitUntil)
	}
	marks := marksFor(u, s)
	identity := "[" + marks[r.ID] + "] " + childTitle(r)
	value := identity + "  " + word
	if r.Selection != nil {
		value += "  " + selectionLabel(*r.Selection, u.Theme)
	}
	if elapsed := childElapsed(r, s, u); elapsed != "" {
		value += "  " + elapsed
	}
	out := []line{l.gutter("子", u.Theme.symbol("›", "*"), textLine(tail(value, l.text, u.Theme), strong))}
	available := func(label string) int { return max(0, l.text-textLine(label, meta).width()-2) }
	addRow := func(label, text string, st style) {
		out = append(out, l.gutter("", "", joined(textLine(label+"  ", meta), textLine(tail(text, available(label), u.Theme), st))))
	}
	add := func(label, text string, st style) {
		addRow(label, protectedCardText(text), st)
	}
	addModel := func(label, prefix, text, suffix string, st style, foldSpace bool) {
		original := text
		if foldSpace {
			original = strings.Join(strings.Fields(text), " ")
		}
		// Keep the existing protection decision on the original complete row,
		// before removing syntax or shortening the model text.
		original = prefix + original + suffix
		if secretguard.Sensitive(original) {
			addRow(label, "[protected]", st)
			return
		}
		if u.Theme.Plain {
			addRow(label, SafeText(original), st)
			return
		}
		width := max(0, available(label)-textLine(prefix, normal).width())
		addRow(label, prefix+markdown.Preview(terminaltext.Clean(text), width, foldSpace)+suffix, st)
	}
	if page := u.Viewer.Transcript; page != nil && u.Viewer.Selected == r.ID {
		more := "履歴の末尾"
		if page.More {
			more = "続き: /child-next"
		}
		out[0] = l.gutter("子", u.Theme.symbol("›", "*"), textLine(tail(fmt.Sprintf("%s 履歴 %d件  %s", identity, len(page.Items), more), l.text, u.Theme), strong))
		var scopes llm.ToolScopes
		for _, item := range page.Items {
			for _, entry := range projectEntries(item, &scopes) {
				if entry.Text != "" {
					label, prefix := fmt.Sprint(item.Sequence), focusRole(entry.Role)+"  "
					if entry.Role == "agent" || entry.Role == "peer" && childHistoryPeerIsModel(item) {
						addModel(label, prefix, entry.Text, "", normal, true)
					} else {
						add(label, prefix+strings.Join(strings.Fields(entry.Text), " "), normal)
					}
				}
				for _, c := range entry.Calls {
					name := c.Name
					if name == "SubagentStart" {
						name = "spawn"
					}
					name, target := displayTool(name, c.Target)
					add("操作", name+" "+target, normal)
				}
			}
		}
		return out
	}
	if observed(r) {
		if r.Activity != "" {
			if r.ActivityIsModel {
				addModel("活動", "", r.Activity, "", normal, false)
			} else {
				add("活動", r.Activity, normal)
			}
		}
		if len(r.Operations) > 0 {
			counts := map[string]int{}
			var active []string
			for _, op := range r.Operations {
				m, w, _ := toolVisualState(Receipt{Status: op.Status, Operations: []operation.ID{op.ID}}, s).presentation(u.Theme)
				if op.Status == operation.StatusCompleted {
					name, _ := displayTool(op.Tool, op.Target)
					counts[name]++
				} else {
					name, _ := displayTool(op.Tool, op.Target)
					value := m + " " + name + " " + w
					if op.Elapsed.Known && s.Connected {
						value += " " + duration(op.Elapsed.Value)
					}
					active = append(active, value)
				}
			}
			var keys []string
			for k := range counts {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var parts []string
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s %s %d", u.Theme.symbol("✓", "+"), k, counts[k]))
			}
			parts = append(parts, active...)
			add("操作", strings.Join(parts, "  "), normal)
		}
		if value := usage(r.Usage); value != "" {
			add("使用量", value, meta)
			add("キャッシュ", strings.TrimPrefix(viewer.CacheLabel(r.LastUsage), "cache ")+" / "+strings.TrimPrefix(viewer.CacheLabel(r.Usage), "cache ")+" 累計", meta)
		}
	}
	if f := r.Finish; f != nil {
		counts := fmt.Sprintf("  変更%d件, テスト%d件, 支障%d件", len(f.ChangedFiles), len(f.Tests), len(f.Blockers))
		addModel("終了報告", word+": ", f.Summary, counts, st, false)
		if len(f.Blockers) > 0 {
			addModel("支障", "", f.Blockers[0], "", warningStyle, false)
		}
	} else {
		add("終了報告", "未記録", meta)
	}
	var other []string
	for _, row := range rows {
		if row.ID != r.ID {
			m, word, _ := childVisualState(row, s).presentation(u.Theme)
			other = append(other, m+" ["+marks[row.ID]+"] "+childTitle(row)+" "+word)
		}
	}
	if len(other) > 0 {
		add("ほか", strings.Join(other, "  "), meta)
	}
	add("", "/child-cancel  /child-history  /child ID", meta)
	return out
}

// SendParent produces send: peer input from a child to its parent. A send:
// in the reverse direction may instead carry user text from a Host control.
func childHistoryPeerIsModel(item host.HistoryItem) bool {
	input, ok := item.Data.(inbox.Input)
	if !ok || !strings.HasPrefix(string(input.ID), "send:") {
		return false
	}
	peer, err := input.DecodePeerMessage()
	return err == nil && (peer.Kind == "message" || peer.Kind == "progress") &&
		peer.Sender == string(identity.ChildID(session.ID(peer.Target), operation.ID(peer.Handle)))
}

func focusRole(role string) string {
	switch role {
	case "you":
		return "あなた"
	case "agent":
		return "応答"
	case "error":
		return "エラー"
	case "host":
		return "制御"
	case "peer":
		return "子"
	default:
		return role
	}
}

func childDock(s Snapshot, u UIState, l layout, compact bool) []line {
	rows := children(u, s)
	if len(rows) == 0 || l.rail > 0 {
		return nil
	}
	activeDescendant := activeChildAncestors(rows, s)
	id := focus(u, s)
	if id != "" && !compact && !l.tiny {
		limit := 7
		if l.height < 20 {
			limit = 2
		} else if l.height >= 35 {
			limit = 10
		}
		for _, r := range rows {
			if r.ID == id {
				out := focusRows(r, rows, s, u, l)
				if len(out) > limit && limit == 2 {
					return out[:2]
				}
				if len(out) > limit {
					last := out[len(out)-1]
					out = append(out[:limit-1], last)
				}
				return out
			}
		}
	}
	// Chat already counts normal activity in the header. Fold exceptions by
	// state instead of repeating every child's badge. Finished rows belong to
	// /children and completion history, even when the editor is idle.
	counts := map[visualState]int{}
	var failed, stalled int
	for _, r := range rows {
		state := childVisualState(r, s)
		switch {
		case state.ended():
			continue
		case !s.Connected || r.NeedsResync:
			counts[stateUnknown]++
		case r.Failure != "" || r.Problem != "":
			failed++
		case !activeDescendant[r.ID] && childStalled(r, s, u.Now):
			stalled++
		default:
			counts[state]++
		}
	}
	var summary line
	add := func(label string, n int, ink colorRole) {
		if n > 0 {
			summary = joined(summary, textLine(fmt.Sprintf("  %s %d", label, n), visualStyle(ink)))
		}
	}
	add("エラー", failed, stateBad)
	add("親の承認待ち", counts[stateApproval], modalWarn)
	add("停止処理中", counts[stateCanceling], dimColor)
	add("動きなし", stalled, stateStall)
	add("利用上限待ち", counts[stateUsageWait], dimColor)
	add("起動中", counts[stateStarting], dimColor)
	add("順番待ち", counts[stateQueued], dimColor)
	add("状態不明", counts[stateUnknown], dimColor)
	if counts[stateWorking] > 0 && !backgroundActive(s, u) {
		add("作業中", counts[stateWorking], dimColor)
	}
	if len(summary) == 0 {
		return nil
	}
	return []line{joined(textLine("子", strong), summary).clip(l.main)}
}

func childRail(s Snapshot, u UIState, l layout, height int) []line {
	if len(children(u, s)) == 0 || height <= 0 {
		return nil
	}
	var detail []line
	if id := focus(u, s); id != "" {
		for _, r := range children(u, s) {
			if r.ID == id {
				small := layout{width: l.rail, main: l.rail, text: l.rail - 2, height: l.height, tiny: true}
				detail = focusRows(r, children(u, s), s, u, small)
				detail = detail[:min(len(detail), min(10, height/2))]
				break
			}
		}
	}
	var snapshot OrchestrationSnapshot
	if u.cache != nil {
		snapshot.cards, snapshot.beads = u.cache.workCards(s, u)
	} else {
		snapshot.cards, snapshot.beads = buildWorkCards(s, u.Viewer, u.Now, u.displayNames, u.displayRouteMarks)
	}
	out, _, _ := workCardPane(snapshot, u, l.rail, height-len(detail), true)
	return append(out, detail...)
}
