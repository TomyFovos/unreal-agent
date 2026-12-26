package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestBackgroundActivityOnceInChatAndInWorkPaneElsewhere(t *testing.T) {
	s, u := idleSnapshot(), childUI(1)
	s.Version, u.Viewer.Version = 1, 1
	u.cache = &bodyCache{}
	u.Viewer.Rows[0].Elapsed = viewer.Duration{Known: true, Value: time.Minute}
	for _, g := range header(s, u, makeLayout(160, 30)) {
		if g.text == "裏" && g.style != visualStyle(bandNeutral) {
			t.Fatal("background label must be neutral")
		}
	}
	// Same projection, clock and width while the view changes. A narrow
	// Split must switch to the Chat header and back without additional input.
	for _, tc := range []struct {
		view  ViewMode
		width int
		chat  bool
	}{
		{ViewSplit, 160, false}, {ViewChat, 160, true}, {ViewOrchestration, 160, false},
		{ViewChat, 160, true}, {ViewSplit, 160, false}, {ViewSplit, 119, true},
		{ViewSplit, 120, false}, {ViewSplit, 80, true},
	} {
		u.View = tc.view
		first := cachedFrameOracle(t, s, u, tc.width, 30)
		text := frameText(first)
		if tc.chat {
			if strings.Count(text, "裏で作業中") != 1 || !strings.Contains(first.Lines[0], "裏で作業中 子1") || strings.Contains(text, "子  [A]") {
				t.Fatalf("%v/%d: expected a single header label: %s", tc.view, tc.width, text)
			}
		} else if strings.Contains(text, "裏で作業中") || first.Lines[0] != u.Theme.roleLine(string(s.ID), bandSession).plain() || !strings.Contains(text, "作業者 1人") || !strings.Contains(text, "Task 0") || strings.Contains(text, "待機中（子") {
			t.Fatalf("%v/%d: work belongs to the pane: %s", tc.view, tc.width, text)
		}
		if strings.Contains(text, u.Theme.spinner(u.Now.UnixMilli())) {
			t.Fatal("static child wait has a spinner", text)
		}
		later := u
		later.Now = u.Now.Add(120 * time.Millisecond)
		if next := cachedFrameOracle(t, s, later, tc.width, 30); frameText(next) != text {
			t.Fatal("child wait still animates", frameText(next))
		}
		if tc.view == ViewSplit && (tc.width == 80 || tc.width == 160) {
			writeVisualFrame(t, first, "background-child-"+number(int64(tc.width)))
		}
	}
}

func TestBackgroundSpinnerOnlyInActiveTranscriptGroup(t *testing.T) {
	s, u := idleSnapshot(), childUI(1)
	s.Version, u.Viewer.Version = 1, 1
	u.cache = &bodyCache{}
	u.View = ViewSplit
	for _, phase := range []string{"waiting", "streaming", "tools"} {
		s.Entries = []Entry{{Role: "peer", PeerID: "child", Text: "finished"}, {Role: "agent", TurnID: "background", Calls: []Receipt{{Name: "Bash", Status: operation.StatusCompleted}}}}
		s.Progress = &host.Progress{Mode: phase}
		if phase == "streaming" {
			s.Progress.Text = "処理中"
		}
		if phase == "tools" {
			s.Progress = nil
			s.Operations = []operation.Operation{{ID: "tool", ToolName: "Bash", Status: operation.StatusAwaiting}}
		}
		s.Version++
		f := RenderFrame(s, u, 80, 24)
		spin := u.Theme.spinner(u.Now.UnixMilli())
		if !strings.Contains(frameText(f), spin+" 裏の作業") || strings.Count(frameText(f), "裏で作業中") != 1 || !strings.Contains(f.Lines[0], "裏で作業中 子1") || strings.Contains(f.Lines[0], spin) {
			t.Fatal(phase, frameText(f))
		}
		later := u
		later.Now = u.Now.Add(120 * time.Millisecond)
		next := RenderFrame(s, later, 80, 24)
		if !strings.Contains(frameText(next), later.Theme.spinner(later.Now.UnixMilli())+" 裏の作業") {
			t.Fatal("aggregate spinner cache", frameText(next))
		}
	}
}

func TestBackgroundClockKeepsLiveCardAnimation(t *testing.T) {
	s, u := idleSnapshot(), childUI(1)
	second := u.Now.Truncate(time.Second).Add(time.Second)
	for _, view := range []ViewMode{ViewChat, ViewSplit, ViewOrchestration} {
		if got := nextRender(s, u, view); !got.Equal(second) {
			t.Fatal("static wait must only tick for elapsed time", view, got)
		}
	}
	u.Viewer.Rows[1].ModelPhase = host.ModelStreaming
	tick := u.Now.Truncate(120 * time.Millisecond).Add(120 * time.Millisecond)
	if got := nextRender(s, u, ViewSplit); !got.Equal(tick) {
		t.Fatal("generating worker lost its animation", got, tick)
	}
	if got := nextRender(s, u, ViewChat); !got.Equal(second) {
		t.Fatal("hidden card animation woke Chat", got)
	}
}

func TestIdleHeaderIsNeutralInputReady(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	row := header(s, u, makeLayout(80, 24))
	if !strings.Contains(row.plain(), "入力待ち") || row[len(row)-1].style != visualStyle(bandNeutral) || pulse(s, u, makeLayout(80, 24)) != nil {
		t.Fatal(row.plain())
	}
}
