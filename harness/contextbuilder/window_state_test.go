package contextbuilder

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// Sixty repetitive automatic permission events must not crowd out earlier
// events or push a small child state into L3.
func TestWindowCompactsPermissionRoutedAndKeepsChildSelfArtifacts(t *testing.T) {
	f := newContextFixture(t, "openai-codex", contextengine.Config{
		WindowThresholdTokens: 2_000, L2TargetTokens: 1_000, InputBudget: 50_000,
	})
	f.turn(t, "earlier", "older request", strings.Repeat("completed work ", 1_000))
	f.user(t, "active", "active request")
	active := record.Input("fixture", uint64(f.sequence), record.UserMessage)
	userLoc := record.Item("fixture", uint64(f.sequence))
	at := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	events := []contextstate.RecentEvent{
		{Kind: "user_message", FirstLine: "active request", Locator: userLoc, After: uint64(f.sequence), TS: at},
		{Kind: "child_ready", FirstLine: "ready", Locator: record.Item("fixture", 10), TS: at},
	}
	for i := range 60 {
		events = append(events, contextstate.RecentEvent{
			Kind: "permission_routed", FirstLine: "Bash", Handle: "child-1", RuleID: "A1",
			Locator: record.Item("fixture", uint64(11+i)), TS: at.Add(time.Duration(i) * time.Second),
		})
	}
	state := contextstate.State{
		Session: contextstate.Session{ID: "fixture", Parent: "parent-session"},
		Requests: contextstate.Entries[contextstate.Request]{Current: map[string]contextstate.Request{
			"active": {ID: "active", Origin: contextstate.HumanInput, Status: contextstate.RequestActive, Locator: active},
		}},
		Artifacts: contextstate.Entries[contextstate.Artifact]{Current: map[string]contextstate.Artifact{
			"artifact.md": {Path: "artifact.md", LastWriter: "self", Locator: record.Item("fixture", 5), TS: at, After: 5},
		}},
		RecentEvents: events,
	}
	f.b.SetWindowSource("fixture", func(context.Context) (contextstate.State, sessionstore.Sequence, error) {
		return state, f.sequence, nil
	})
	var records []sessionstore.ContextRecord
	if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), false); err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Kind != sessionstore.ContextWindowBoundary || records[0].Window.L2Tokens > records[0].Window.L2TargetTokens {
		t.Fatalf("expected one in-budget boundary, got %d records: %+v", len(records), records)
	}
	if strings.Contains(records[0].Text, "More recorded state is in L3") {
		t.Fatalf("compact child state still displaced into L3: %s", records[0].Text)
	}
	_, body, _ := strings.Cut(records[0].Text, "\n")
	var rendered contextstate.State
	if err := json.Unmarshal([]byte(body), &rendered); err != nil {
		t.Fatal(err)
	}
	if rendered.Session.Parent != "parent-session" || len(rendered.RecentEvents) != 3 {
		t.Fatalf("state lost parent or kept repeated permissions: parent=%q events=%+v", rendered.Session.Parent, rendered.RecentEvents)
	}
	if rendered.RecentEvents[0].Kind != "user_message" || rendered.RecentEvents[1].Kind != "child_ready" ||
		rendered.RecentEvents[2].Kind != "permission_routed" || rendered.RecentEvents[2].Locator != record.Item("fixture", 70) {
		t.Fatalf("compaction changed surviving events: %+v", rendered.RecentEvents)
	}
	if got := rendered.Artifacts.Current["artifact.md"]; got.LastWriter != "self" || got.Locator != record.Item("fixture", 5) {
		t.Fatalf("child self artifact settled across the boundary: %+v", rendered.Artifacts)
	}
	built, err := f.b.Build()
	if err != nil {
		t.Fatal(err)
	}
	if text := requestText(built); !strings.Contains(text, `"parent":"parent-session"`) || !strings.Contains(text, "artifact.md") {
		t.Fatalf("model input lost child parent or artifact:\n%s", text)
	}
	copied, _, err := f.b.windowState(t.Context(), f.b.contextConfig.ForRole(f.b.provider, f.b.contextRole))
	if err != nil {
		t.Fatal(err)
	}
	if copied.Session.Parent != "parent-session" || len(copied.RecentEvents) != 3 || copied.Artifacts.Current["artifact.md"].Path != "artifact.md" {
		t.Fatalf("window state lost compact events or child artifact: parent=%q events=%d artifacts=%+v",
			copied.Session.Parent, len(copied.RecentEvents), copied.Artifacts)
	}
}

// The model-facing copy is built before committing WindowRebuilt. A write
// carried by the previous rebuild must not get a second free window.
func TestWindowChildRetentionUsesEffectivePolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		override int
		keep     bool
	}{{"default", 0, false}, {"extended", 2, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newContextFixture(t, "openai-codex", contextengine.Config{
				WindowThresholdTokens: 2_000, L2TargetTokens: 1_000, InputBudget: 50_000,
				Routes: map[string]contextengine.RouteConfig{"openai-codex": {ChildArtifactWindows: &tc.override}},
			})
			f.turn(t, "earlier", "older request", strings.Repeat("completed work ", 1_000))
			f.user(t, "active", "active request")
			var p contextstate.Projection
			apply := func(id string, k contextstate.EventKind, seq uint64, value any) {
				t.Helper()
				e, err := contextstate.NewEvent(id, k, value)
				if err != nil {
					t.Fatal(err)
				}
				e.Record = record.Item("fixture", seq)
				if err = p.Apply(e); err != nil {
					t.Fatal(err)
				}
			}
			apply("start", contextstate.SessionChanged, 1, contextstate.Session{ID: "fixture", Parent: "parent"})
			apply("write", contextstate.ArtifactChanged, 2, contextstate.Artifact{Path: "earlier.md", LastWriter: "self", After: 2, Locator: record.Item("fixture", 2)})
			apply("first", contextstate.WindowRebuilt, 3, contextstate.Boundary{Locator: record.Item("fixture", 3)})
			f.b.SetWindowSource("fixture", func(context.Context) (contextstate.State, sessionstore.Sequence, error) {
				return p.State, f.sequence, nil
			})
			var records []sessionstore.ContextRecord
			if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), false); err != nil {
				t.Fatal(err)
			}
			if len(records) != 1 || records[0].Window == nil || records[0].Policy == nil {
				t.Fatalf("missing window %+v", records)
			}
			r := records[0]
			if want := max(1, tc.override); r.Window.ChildArtifactWindows != want || r.Policy.ForProvider("openai-codex").ChildArtifactWindows != want {
				t.Fatalf("wrong applied policy: %+v, %+v", r.Window, r.Policy)
			}
			if strings.Contains(r.Text, "earlier.md") != tc.keep || (!tc.keep && !strings.Contains(r.Text, "rec:fixture/context/artifacts")) {
				t.Fatalf("bad child artifact projection: %s", r.Text)
			}
			if len(p.State.Artifacts.Current) != 1 {
				t.Fatal("render changed the replay state")
			}
		})
	}
}
