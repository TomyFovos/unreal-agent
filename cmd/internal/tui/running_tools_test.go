package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestPulseRunningToolsLabel(t *testing.T) {
	u := plainUI()
	for _, tc := range []struct {
		name     string
		progress host.Progress
		want     []string
		absent   []string
	}{
		{
			name:     "one CLI tool",
			progress: host.Progress{Mode: llm.PhaseRunningTools, Text: "draft", RunningTools: []string{"run_command"}},
			want:     []string{"run_command 実行中"},
			absent:   []string{"生成中", "考え中"},
		},
		{
			name:     "Claude tool",
			progress: host.Progress{Mode: llm.PhaseRunningTools, RunningTools: []string{"Bash"}},
			want:     []string{"Bash 実行中"},
		},
		{
			name:     "several CLI tools",
			progress: host.Progress{Mode: llm.PhaseRunningTools, Text: "draft", RunningTools: []string{"run_command", "read_file"}},
			want:     []string{"ツール2件 実行中"},
			absent:   []string{"生成中"},
		},
		{
			name:     "empty running list falls back",
			progress: host.Progress{Mode: llm.PhaseRunningTools},
			want:     []string{"考え中"},
		},
		{
			name:     "tool ended returns to streaming text",
			progress: host.Progress{Mode: "streaming", Text: "draft"},
			want:     []string{"生成中"},
			absent:   []string{"実行中"},
		},
		{
			name:     "tool ended without text",
			progress: host.Progress{Mode: "streaming"},
			want:     []string{"考え中"},
			absent:   []string{"実行中"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := idleSnapshot()
			s.Progress = &tc.progress
			got := pulse(s, u, makeLayout(80, 24)).plain()
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Fatalf("pulse = %q, want %q", got, want)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(got, absent) {
					t.Fatalf("pulse = %q, do not want %q", got, absent)
				}
			}
		})
	}
}

func TestMainCardPulseRunningToolsLabel(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, tc := range []struct {
		name     string
		progress host.Progress
		latest   time.Time
		want     string
	}{
		{
			name:     "one CLI tool",
			progress: host.Progress{Mode: llm.PhaseRunningTools, Text: "draft", RunningTools: []string{"run_command"}},
			want:     "run_command 実行中",
		},
		{
			name:     "Claude tool with elapsed",
			progress: host.Progress{Mode: llm.PhaseRunningTools, RunningTools: []string{"Bash"}},
			latest:   now.Add(-6 * time.Second),
			want:     "Bash 実行中 6s",
		},
		{
			name:     "several CLI tools",
			progress: host.Progress{Mode: llm.PhaseRunningTools, Text: "draft", RunningTools: []string{"run_command", "read_file"}},
			want:     "ツール2件 実行中",
		},
		{
			name:     "empty running list falls back",
			progress: host.Progress{Mode: llm.PhaseRunningTools},
			want:     "考え中",
		},
		{
			name:     "tool ended returns to streaming text",
			progress: host.Progress{Mode: "streaming", Text: "draft"},
			want:     "生成中",
		},
		{
			name:     "tool ended without text",
			progress: host.Progress{Mode: "streaming"},
			want:     "考え中",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := idleSnapshot()
			s.Progress, s.LatestAt = &tc.progress, tc.latest
			if got := mainCardPulse(s, viewer.Row{}, nil, now); got != tc.want {
				t.Fatalf("main card pulse = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunningToolsKeepsDraftInPlace(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.cache = &bodyCache{}
	s.Progress = &host.Progress{TurnID: "turn", Epoch: 2, Attempt: 1, Mode: "streaming", Text: "checking the changes"}
	id := scrollDraft(s)
	for _, phase := range []string{"streaming", llm.PhaseRunningTools, "streaming"} {
		s.Version++
		s.Progress.Mode = phase
		s.Progress.RunningTools = nil
		if phase == llm.PhaseRunningTools {
			s.Progress.RunningTools = []string{"Read"}
		}
		frame := RenderFrame(s, u, 100, 24)
		body := frameText(frame)
		if strings.Count(body, s.Progress.Text) != 1 || scrollDraft(s) != id {
			t.Fatalf("draft changed during %s: %s", phase, body)
		}
		if strings.Contains(body, "Read 実行中") != (phase == llm.PhaseRunningTools) {
			t.Fatalf("wrong progress during %s: %s", phase, body)
		}
	}
	s.Version++
	s.Progress = nil
	if body := frameText(RenderFrame(s, u, 100, 24)); strings.Contains(body, "checking the changes") {
		t.Fatalf("draft remained after completion: %s", body)
	}
}
