package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// The sequences are what Windows Terminal 1.25 sent through sbx on
// 2026-11-28 with the kitty keyboard protocol on: the modifiers carry the
// Num Lock bit (128).
func TestKeyReportsFromWindowsTerminal(t *testing.T) {
	for raw, want := range map[string]Key{
		"\x1b[13;130u":  {Name: "newline", Text: "\n"},    // Shift+Enter
		"\x1b[13;133u":  {Name: "enter", CtrlEnter: true}, // Ctrl+Enter
		"\x1b[13;131u":  {Name: "newline", Text: "\n"},    // Alt+Enter
		"\x1b[13;2:1u":  {Name: "newline", Text: "\n"},
		"\x1b[99;133u":  {Name: "cancel"},    // Ctrl+C
		"\x1b[100;5u":   {Name: "detach"},    // Ctrl+D
		"\x1b[97;5u":    {Name: "selectall"}, // Ctrl+A
		"\x1b[27u":      {Name: "escape"},
		"\x1b[27;129u":  {Name: "escape"},
		"\x1b[127;133u": {Name: "backspace"},
		"\x1b[9;129u":   {Name: "tab"},
		"\x1b[27;2;13~": {Name: "newline", Text: "\n"},
		"\x1b[27;5;13~": {Name: "enter", CtrlEnter: true},
		"\x1b[27;5;99~": {Name: "cancel"},
		"\x1b[97;129u":  {Text: "a"},
	} {
		var d Decoder
		keys := d.Feed([]byte(raw))
		if len(keys) != 1 || keys[0] != want {
			t.Errorf("%q decoded as %+v, want %+v", raw, keys, want)
		}
	}
	for _, raw := range []string{"\x1b[13;2:3u", "\x1b[120;7u", "\x1b[57441;2u"} {
		var d Decoder
		if keys := d.Feed([]byte(raw)); len(keys) != 0 {
			t.Errorf("%q should be ignored, got %+v", raw, keys)
		}
	}
}

func TestTerminalFailuresLeaveTheDockWithoutInput(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	failed := func(id string, ended time.Time) viewer.Row {
		return viewer.Row{ID: session.ID("s/" + id), Label: id, ParentID: "s", CreatedAt: ended.Add(-time.Minute), ParentOperationStatus: operation.StatusFailed,
			Runtime: viewer.RuntimeStopped, Finish: &viewer.Finish{Status: "failure", RecordedAt: ended}}
	}
	s := Snapshot{ID: "s", Connected: true}
	u := UIState{Now: now, Viewer: viewer.PanelSnapshot{ParentID: "s", Rows: []viewer.Row{
		failed("old", now.Add(-2*time.Hour)), failed("new", now.Add(-5*time.Minute)),
		{ID: "s/ancient", Label: "ancient", ParentID: "s", ParentOperationStatus: operation.StatusFailed, Runtime: viewer.RuntimeStopped},
	}}}
	var text []string
	for _, l := range childDock(s, u, makeLayout(120, 32), false) {
		text = append(text, l.plain())
	}
	got := strings.Join(text, "\n")
	if got != "" {
		t.Fatalf("dock should not retain any ended failures:\n%s", got)
	}
}
