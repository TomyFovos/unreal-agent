//go:build darwin

package main

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/usage"
)

func mobileMacFloat(v float64) *float64 { return &v }

// Mac folder targets take display.json from the launch options: the default
// folder's own state, and the shared default state for another folder.
func TestMobileMacDisplayFileFromLaunchOptions(t *testing.T) {
	home := mobileTestShortHome(t)
	getenv := mobileTestEnvironment(home)
	workspace, state := mobileTestFolderHome(t, home)
	key := folderID(workspace)
	known := mobileTestKnownFolder(t, home, "second", "work", time.Now())
	mobileTestSession(t, state, "work", time.Now())

	for _, tc := range []struct {
		name, state, session, want string
	}{
		{"default", key, "work", filepath.Join(state, "display.json")},
		{"folder", folderID(known.Folder), "work", filepath.Join(state, "display.json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := mobileFindTarget(t.Context(), getenv, tc.state, tc.session)
			if err != nil {
				t.Fatal(err)
			}
			options, err := mobileLaunchOptions(target, getenv)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := parseLaunchOptions(mobileFolderArguments(target), io.Discard, getenv)
			if err != nil {
				t.Fatal(err)
			}
			if target.displayFile != options.displayFile || target.displayFile != parsed.displayFile || target.displayFile != tc.want {
				t.Errorf("target.displayFile = %q, launch options = %q, parseLaunchOptions = %q, want %q", target.displayFile, options.displayFile, parsed.displayFile, tc.want)
			}
			if got := mobileTargetDisplayFile(target); got != target.displayFile {
				t.Errorf("view display file = %q, want the target's %q", got, target.displayFile)
			}
		})
	}
}

// The view keeps the target's display file, and falls back to the shared
// state and then the folder state before launch options set it.
func TestMobileMacTargetDisplayFileFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target mobileTarget
		want   string
	}{
		{"displayFile", mobileTarget{displayFile: "/a/display.json", shared: "/b", dir: "/c"}, "/a/display.json"},
		{"shared", mobileTarget{shared: "/b", dir: "/c"}, "/b/display.json"},
		{"dir", mobileTarget{dir: "/c"}, "/c/display.json"},
		{"none", mobileTarget{}, ""},
	} {
		if got := mobileTargetDisplayFile(tc.target); got != tc.want {
			t.Errorf("%s: display file = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// OpenCode Go's subscription and spend rows carry its display name.
func TestMobileMacOpenCodeGoStatusRows(t *testing.T) {
	now := time.Date(2026, 12, 17, 3, 4, 5, 0, time.UTC)
	snapshot := tui.Snapshot{SubscriptionUsage: llm.SubscriptionObservations{
		{Provider: "opencode-go", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "five_hour", UsedPercent: mobileMacFloat(58), ResetsAt: now.Add(2 * time.Hour)}},
		{Provider: "opencode-go", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "seven_day", UsedPercent: mobileMacFloat(20), ResetsAt: now.Add(48 * time.Hour)}},
		{Provider: "opencode-go", ObservedAt: now, SubscriptionUsage: llm.SubscriptionUsage{Window: "monthly", UsedPercent: mobileMacFloat(10), ResetsAt: now.Add(240 * time.Hour)}},
	}}
	rows := mobileSubscriptionRows(snapshot, nil, now)
	want := []mobileSubscriptionData{
		{Provider: "OpenCode Go", Window: "5h", Text: "5h 残り42%", RemainingPercent: mobilePercentValue{Value: 42, Set: true}, ResetsAt: now.Add(2 * time.Hour).UTC().Format(time.RFC3339)},
		{Provider: "OpenCode Go", Window: "週", Text: "週 残り80%", RemainingPercent: mobilePercentValue{Value: 80, Set: true}, ResetsAt: now.Add(48 * time.Hour).UTC().Format(time.RFC3339)},
		{Provider: "OpenCode Go", Window: "月", Text: "月 残り90%", RemainingPercent: mobilePercentValue{Value: 90, Set: true}, ResetsAt: now.Add(240 * time.Hour).UTC().Format(time.RFC3339)},
	}
	if len(rows) != len(want) {
		t.Fatalf("subscription rows = %#v, want %#v", rows, want)
	}
	for _, w := range want {
		found := false
		for _, row := range rows {
			if row == w {
				found = true
			}
		}
		if !found {
			t.Errorf("subscription rows = %#v, missing %#v", rows, w)
		}
	}
	spend := mobileSpendRows([]usage.Spend{{
		Provider: "opencode-go", Currency: "USD",
		Today: mobileMacFloat(1.5), Hourly: mobileMacFloat(0.5),
	}})
	if len(spend) != 1 || spend[0].Provider != "OpenCode Go" {
		t.Errorf("spend rows = %#v, want OpenCode Go", spend)
	}
}

// OpenCode Go models never offer Fast, and mobileChooseFast commits with fast
// off instead of opening the Fast picker.
func TestMobileMacFastSkippedForOpenCodeGo(t *testing.T) {
	fastOn := true
	const provider = "opencode-go"
	model := modelcatalog.Model{ID: "m", Name: "M", FastMode: &fastOn, ContextWindow: 1000}
	if model.AllowsFast(provider) {
		t.Fatalf("AllowsFast(%q) = true, want false", provider)
	}
	host := &mobileTestPickerHost{}
	current := &sessionstore.RuntimeSelection{
		Version: 1, Revision: 41, Provider: provider, Model: "m", Name: "M", Effort: llm.ReasoningEffortMedium,
	}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(current) })
	stage := mobileModelStage{provider: provider, revision: 41}
	part := mobileChooseFast(t.Context(), view, stage, model, llm.ReasoningEffortMedium, nil)
	notice, ok := part.(mobileNoticeReply)
	if !ok || notice.Level != mobileLevelInfo {
		t.Fatalf("mobileChooseFast = %#v, want the committed notice without Fast", part)
	}
	requests := host.recorded()
	last := requests[len(requests)-1]
	if last.Action != "model.select" || last.Selection.Provider != provider || last.Selection.Fast {
		t.Errorf("last request = %#v, want model.select with fast off", last)
	}
}
