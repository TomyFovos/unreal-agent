package claudeagent

import (
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestMainAgentToolUseRunningSignalClearedOnToolResult(t *testing.T) {
	h := newHarness(t, "edit")
	path := h.editScenario(t)
	h.client.config.Environ = appendEnv(h.client.config.Environ, "CLAUDEAGENT_FILE="+path, "CLAUDEAGENT_CWD="+h.workspace)
	ctx, _, _ := withMode(t, permission.FullAccess)
	if _, err := h.respond(ctx); err != nil {
		t.Fatal(err)
	}
	events := h.progressEvents()
	start := -1
	for i, p := range events {
		if p.Phase == llm.PhaseRunningTools && slices.Equal(p.RunningTools, []string{"Edit"}) {
			if start >= 0 {
				t.Fatalf("running Edit repeated: %+v", events)
			}
			start = i
			if p.Delta != "" {
				t.Fatalf("running Edit echoed a delta: %+v", p)
			}
		}
		if strings.Contains(p.Delta, "Claude Code Edit") {
			t.Fatalf("tool echoed into progress text: %+v", p)
		}
	}
	if start < 0 {
		t.Fatalf("no running Edit event: %+v", events)
	}
	if start+1 >= len(events) {
		t.Fatalf("no clear after running Edit: %+v", events)
	}
	if clear := events[start+1]; clear.Delta != "" || clear.Phase != "" || len(clear.RunningTools) != 0 {
		t.Fatalf("clear after tool_result = %+v, want empty phase and running tools", clear)
	}
}

func TestSubagentToolUseKeepsMainAgentRunningSignal(t *testing.T) {
	h := newHarness(t, "agent_progress")
	ctx, _, _ := withMode(t, permission.FullAccess)
	if _, err := h.respond(ctx); err != nil {
		t.Fatal(err)
	}
	events := h.progressEvents()
	agent, clear := -1, -1
	for i, p := range events {
		if p.Phase == llm.PhaseRunningTools && slices.Equal(p.RunningTools, []string{"Agent"}) {
			agent = i
		}
		for _, name := range p.RunningTools {
			if name == "Read" {
				t.Fatalf("subagent call entered main running tools: %+v", events)
			}
		}
		if p.Phase == "" && len(p.RunningTools) == 0 {
			clear = i
		}
		if p.Delta != "" || strings.Contains(p.Delta, "Claude Code") {
			t.Fatalf("subagent or tool echoed into progress text: %+v", p)
		}
	}
	if agent < 0 || clear < 0 || clear <= agent {
		t.Fatalf("agent=%d clear=%d events=%+v", agent, clear, events)
	}
	if len(events) != 2 || events[agent].RunningTools[0] != "Agent" || events[clear].Phase != "" || len(events[clear].RunningTools) != 0 {
		t.Fatalf("events = %+v, want running Agent then clear", events)
	}
}

func TestParallelToolUseRunningSignalTracksEachCall(t *testing.T) {
	h := newHarness(t, "parallel_tools")
	ctx, _, _ := withMode(t, permission.FullAccess)
	if _, err := h.respond(ctx); err != nil {
		t.Fatal(err)
	}
	events := h.progressEvents()
	want := []struct {
		phase   string
		running []string
	}{
		{llm.PhaseRunningTools, []string{"Read"}},
		{llm.PhaseRunningTools, []string{"Read", "Grep"}},
		{llm.PhaseRunningTools, []string{"Grep"}},
		{"", nil},
	}
	if len(events) != len(want) {
		t.Fatalf("events = %+v, want %d", events, len(want))
	}
	for i, w := range want {
		e := events[i]
		if e.Delta != "" || e.Phase != w.phase || !slices.Equal(e.RunningTools, w.running) {
			t.Fatalf("event %d = %+v, want delta %q phase %q running %v", i, e, "", w.phase, w.running)
		}
	}
}
