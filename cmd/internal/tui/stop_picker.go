package tui

import (
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// This estimate is descriptive. The host selects the live children when
// executing the command, including children started after the last frame.
func stopPicker(s Snapshot, u UIState) *Picker {
	// CancelChildren is sent to the main coordinator. Distinguish its
	// direct operations from work under them and from unrelated rows.
	rows := children(u, s)
	active := make(map[session.ID]session.ID, len(rows))
	known := s.Connected && len(u.Viewer.Rows) > 0
	for _, r := range rows {
		state := childVisualState(r, s)
		if state == stateUnknown {
			known = false
			continue
		}
		if !state.ended() {
			active[r.ID] = r.ParentID
		}
	}
	direct, descendants := 0, 0
	for _, parent := range active {
		if parent == s.ID {
			direct++
			continue
		}
		for depth := 0; depth < len(active); depth++ {
			next, ok := active[parent]
			if !ok {
				break
			}
			if next == s.ID {
				descendants++
				break
			}
			parent = next
		}
	}
	target := "対象人数は未確認"
	if known {
		target = fmt.Sprintf("対象%d人", direct)
		if descendants > 0 {
			target += fmt.Sprintf("・配下%d人", descendants)
		}
	}
	return commandPicker("停止する対象を選択", []string{
		"メインの作業を中断（子は継続）",
		"子の作業を停止（メインは継続・" + target + "）",
		"メインと子の作業を中断（" + target + "）",
		"会話全体を停止（/resume で再開可能）",
	}, []string{"/stop main", "/stop sub", "/stop main+sub", "/stop session"})
}
