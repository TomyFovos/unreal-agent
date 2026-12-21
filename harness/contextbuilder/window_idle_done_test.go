package contextbuilder

import (
	"context"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// The parent reads a child's accepted notice in the window state it gets with
// its next request, so the row must survive into the copied L2.
func TestWindowStateShowsDoneWhileIdle(t *testing.T) {
	f := newContextFixture(t, "openai-codex", contextengine.Config{
		WindowThresholdTokens: 8_000, L2TargetTokens: 4_000, InputBudget: 50_000,
	})
	f.user(t, "first", "Do the work")
	report := record.Address{Session: "s", Kind: record.ChildReport, Handle: "worker", Offset: 0}.Locator()
	state := contextstate.State{DoneWhileIdle: contextstate.Entries[contextstate.IdleDone]{Current: map[string]contextstate.IdleDone{
		"worker": {Handle: "worker", Title: "checked work", Line: "Child worker passed the machine check and the harness accepted it", Report: report},
	}}}
	f.b.SetWindowSource("s", func(context.Context) (contextstate.State, sessionstore.Sequence, error) {
		return state, f.sequence, nil
	})
	copied, seq, err := f.b.windowState(t.Context(), f.b.contextConfig.ForRole(f.b.provider, f.b.contextRole))
	if err != nil || seq != f.sequence {
		t.Fatal(err, seq)
	}
	row, ok := copied.DoneWhileIdle.Current["worker"]
	if !ok || row.Line != state.DoneWhileIdle.Current["worker"].Line || row.Report != report {
		t.Fatalf("the window state lost the accepted notice: %+v", copied.DoneWhileIdle)
	}
	raw, err := copied.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"done_while_idle"`) || !strings.Contains(string(raw), "passed the machine check") {
		t.Fatalf("the copied L2 does not carry done_while_idle: %s", raw)
	}
}

// The L2 item the model receives carries the row too, not just the state copy.
func TestWindowStateFitsDoneWhileIdleIntoTheModelCopy(t *testing.T) {
	f := newContextFixture(t, "openai-codex", contextengine.Config{
		WindowThresholdTokens: 8_000, L2TargetTokens: 4_000, InputBudget: 50_000,
	})
	f.user(t, "first", "Do the work")
	report := record.Address{Session: "s", Kind: record.ChildReport, Handle: "worker", Sequence: 3}.Locator()
	state := contextstate.State{DoneWhileIdle: contextstate.Entries[contextstate.IdleDone]{Current: map[string]contextstate.IdleDone{
		"worker": {Handle: "worker", Title: "checked work", Line: "Child worker passed the machine check and the harness accepted it", Report: report},
	}}}
	f.b.SetWindowSource("s", func(context.Context) (contextstate.State, sessionstore.Sequence, error) {
		return state, f.sequence, nil
	})
	item, _, err := f.b.fitWindowState(state, "Session state", 4_000)
	if err != nil {
		t.Fatal(err)
	}
	if text := contextengine.Text(item); !strings.Contains(text, "done_while_idle") ||
		!strings.Contains(text, "passed the machine check") || !strings.Contains(text, string(report)) {
		t.Fatalf("the model's L2 copy lost the unread row:\n%s", text)
	}
}
