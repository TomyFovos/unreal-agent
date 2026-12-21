package agyagent

import (
	"context"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
)

func testAgySubagents(available func(context.Context) bool, models func() clihost.SubagentModels) clihost.SubagentCLI {
	return clihost.SubagentCLI{
		Binary:    "/usr/local/bin/unreal-agent",
		Socket:    "/tmp/unreal-host.sock",
		Templates: []string{"lead", "worker-high"},
		Models:    models,
		Available: available,
	}
}

func TestAgySubagentGuidance(t *testing.T) {
	models := clihost.SubagentModels{Family: "OpenCode Go", Lead: "deepseek-v4.1-flash", Collector: "deepseek-v4.1-flash"}
	s := testAgySubagents(nil, func() clihost.SubagentModels { return models })
	c := &Client{config: Config{Subagents: s}}

	got, prompt := c.turnSubagents(context.Background(), "host-session")
	if got.Binary != s.Binary || got.Socket != s.Socket {
		t.Fatalf("turn subagents = %+v, want the configured CLI", got)
	}
	if want := clihost.Prompt(s, ""); prompt != want {
		t.Fatalf("prompt = %q, want %q", prompt, want)
	}
	for _, want := range []string{
		"Run these commands with Bash exactly in these forms.",
		"Use unreal-agent subagent for all delegation and waits.",
		"OpenCode Go does the work",
		"the collector template (deepseek-v4.1-flash)",
		"Templates: lead, worker-high",
		"/usr/local/bin/unreal-agent subagent start --template lead",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("guidance misses %q: %q", want, prompt)
		}
	}
	for _, unwanted := range []string{
		"Run these commands exactly in these forms.",
		"Claude Code Agent and Monitor are unavailable.",
		"Add --model ID and --effort LEVEL",
	} {
		if strings.Contains(prompt, unwanted) {
			t.Fatalf("agy guidance contains %q: %q", unwanted, prompt)
		}
	}
}

func TestAgySubagentGuidanceUnavailable(t *testing.T) {
	models := func() clihost.SubagentModels {
		return clihost.SubagentModels{Family: "OpenCode Go", Lead: "deepseek-v4.1-flash"}
	}
	unavailable := func(context.Context) bool { return false }
	tests := []struct {
		name      string
		config    clihost.SubagentCLI
		sessionID string
	}{
		{"availability false", testAgySubagents(unavailable, models), "host-session"},
		{"no session id", testAgySubagents(nil, models), ""},
		{"no cli", clihost.SubagentCLI{}, "host-session"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{config: Config{Subagents: tc.config}}
			got, prompt := c.turnSubagents(context.Background(), tc.sessionID)
			if got.Binary != "" {
				t.Fatalf("turn subagents = %+v, want none", got)
			}
			if prompt != childrenUnavailable {
				t.Fatalf("prompt = %q, want %q", prompt, childrenUnavailable)
			}
		})
	}
}

func TestAgySubagentGuidanceFollowsModelSub(t *testing.T) {
	models := clihost.SubagentModels{Family: "OpenCode Go", Lead: "deepseek-v4.1-flash", Collector: "deepseek-v4.1-flash"}
	c := &Client{config: Config{Subagents: testAgySubagents(nil, func() clihost.SubagentModels { return models })}}
	_, first := c.turnSubagents(context.Background(), "host-session")
	if !strings.Contains(first, "deepseek-v4.1-flash") {
		t.Fatalf("first guidance misses the first /model-sub model: %q", first)
	}
	models = clihost.SubagentModels{Family: "OpenCode Go", Lead: "glm-5", Collector: "glm-5"}
	_, second := c.turnSubagents(context.Background(), "host-session")
	if !strings.Contains(second, "glm-5") || strings.Contains(second, "deepseek-v4.1-flash") {
		t.Fatalf("second guidance = %q, want only the new /model-sub model", second)
	}
}

func TestAgySubagentEnvAndAppendPerTurn(t *testing.T) {
	h := newHarness(t, "basic",
		"UNREAL_AGENT_SOCKET=/stale.sock",
		"UNREAL_AGENT_SESSION=stale-session",
	)
	models := clihost.SubagentModels{Family: "OpenCode Go", Lead: "deepseek-v4.1-flash", Collector: "deepseek-v4.1-flash"}
	available := true
	h.client.config.Subagents = testAgySubagents(func(context.Context) bool { return available }, func() clihost.SubagentModels { return models })
	opt := llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "host-session"}}

	// Turn 1: a new agy session gets the guidance, the Host's socket and session.
	if _, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("hello")}}, opt); err != nil {
		t.Fatal(err)
	}
	want1 := clihost.Prompt(h.client.config.Subagents, "")
	newSession := paramsOf[newSessionParams](t, h.request(1, methodSessionNew))
	if newSession.Meta.Antigravity.SystemPrompt.Append != want1 {
		t.Fatalf("session/new append = %q, want %q", newSession.Meta.Antigravity.SystemPrompt.Append, want1)
	}
	record := h.launch(1)
	if record.Socket != "/tmp/unreal-host.sock" || record.Session != "host-session" {
		t.Fatalf("launch 1 env = socket %q session %q, want the Host's", record.Socket, record.Session)
	}

	// Turn 2: a resume carries the guidance built for the new /model-sub model.
	models = clihost.SubagentModels{Family: "OpenCode Go", Lead: "glm-5", Collector: "glm-5"}
	resumed := []llm.Item{agyTestUser("hello"), agyTestAssistant("ok", "sess-1"), agyTestUser("again")}
	if _, err := h.client.Respond(context.Background(), llm.Request{Input: resumed}, opt); err != nil {
		t.Fatal(err)
	}
	want2 := clihost.Prompt(h.client.config.Subagents, "")
	if want2 == want1 {
		t.Fatal("the guidance did not change after /model-sub")
	}
	resume := paramsOf[resumeSessionParams](t, h.request(2, methodSessionResume))
	if resume.Meta.Antigravity.SystemPrompt.Append != want2 {
		t.Fatalf("session/resume append = %q, want %q", resume.Meta.Antigravity.SystemPrompt.Append, want2)
	}
	record = h.launch(2)
	if record.Socket != "/tmp/unreal-host.sock" || record.Session != "host-session" {
		t.Fatalf("launch 2 env = socket %q session %q, want the Host's", record.Socket, record.Session)
	}

	// Turn 3: unavailable children replace the old append and set no env.
	available = false
	if _, err := h.client.Respond(context.Background(), llm.Request{Input: resumed}, opt); err != nil {
		t.Fatal(err)
	}
	resume = paramsOf[resumeSessionParams](t, h.request(3, methodSessionResume))
	if resume.Meta.Antigravity.SystemPrompt.Append != childrenUnavailable {
		t.Fatalf("unavailable resume append = %q, want %q", resume.Meta.Antigravity.SystemPrompt.Append, childrenUnavailable)
	}
	record = h.launch(3)
	if record.Socket != "" || record.Session != "" {
		t.Fatalf("launch 3 env = socket %q session %q, want none even with stale values inherited", record.Socket, record.Session)
	}

	// Turn 4: a new session without a Host Session ID sends the unavailable
	// append and no env, even though children are otherwise available.
	available = true
	if _, err := h.client.Respond(context.Background(), llm.Request{Input: []llm.Item{agyTestUser("fresh")}}, llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}
	newSession = paramsOf[newSessionParams](t, h.request(4, methodSessionNew))
	if newSession.Meta.Antigravity.SystemPrompt.Append != childrenUnavailable {
		t.Fatalf("no-session append = %q, want %q", newSession.Meta.Antigravity.SystemPrompt.Append, childrenUnavailable)
	}
	record = h.launch(4)
	if record.Socket != "" || record.Session != "" {
		t.Fatalf("launch 4 env = socket %q session %q, want none", record.Socket, record.Session)
	}
}

func TestNewClientClearsSubagentsUnlessAbsolute(t *testing.T) {
	workspace := t.TempDir()
	configured := clihost.SubagentCLI{Binary: "/opt/unreal/bin/unreal-agent", Socket: "/tmp/unreal-host.sock"}
	tests := []struct {
		name    string
		subs    clihost.SubagentCLI
		cleared bool
	}{
		{"relative binary", clihost.SubagentCLI{Binary: "unreal-agent", Socket: configured.Socket}, true},
		{"relative socket", clihost.SubagentCLI{Binary: configured.Binary, Socket: "host.sock", ContextCommand: "/opt/unreal/bin/unreal-context"}, true},
		{"empty", clihost.SubagentCLI{}, true},
		{"absolute both", configured, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient(Config{Binary: "/bin/true", Directory: workspace, Subagents: tc.subs})
			if err != nil {
				t.Fatal(err)
			}
			if tc.cleared {
				if c.config.Subagents.Binary != "" || c.config.Subagents.Templates != nil ||
					c.config.Subagents.ContextCommand != "" || c.approver.cli != "" || c.approver.contextCLI != "" {
					t.Fatalf("subagents = %+v approver cli %q context %q, want cleared", c.config.Subagents, c.approver.cli, c.approver.contextCLI)
				}
				return
			}
			if c.config.Subagents.Binary != configured.Binary || c.config.Subagents.Socket != configured.Socket {
				t.Fatalf("subagents = %+v, want configured", c.config.Subagents)
			}
			if c.approver.cli != configured.Binary {
				t.Fatalf("approver cli = %q, want %q", c.approver.cli, configured.Binary)
			}
		})
	}
}

func TestNewClientClearsRelativeHostCommands(t *testing.T) {
	workspace := t.TempDir()
	configured := clihost.SubagentCLI{
		Binary:          "/opt/unreal/bin/unreal-agent",
		Socket:          "/tmp/unreal-host.sock",
		SettingsCommand: "unreal-agent",
		ContextCommand:  "/opt/unreal/bin/unreal-context",
		ChildCommand:    "unreal-child",
	}
	c, err := NewClient(Config{Binary: "/bin/true", Directory: workspace, Subagents: configured})
	if err != nil {
		t.Fatal(err)
	}
	if c.config.Subagents.Binary != configured.Binary || c.config.Subagents.Socket != configured.Socket {
		t.Fatalf("subagents = %+v, want configured binary and socket", c.config.Subagents)
	}
	if c.config.Subagents.SettingsCommand != "" || c.config.Subagents.ChildCommand != "" {
		t.Fatalf("subagents = %+v, want relative settings and child commands cleared", c.config.Subagents)
	}
	if c.config.Subagents.ContextCommand != configured.ContextCommand || c.approver.contextCLI != configured.ContextCommand || c.approver.cli != configured.Binary {
		t.Fatalf("subagents = %+v approver cli = %q context = %q, want the configured context command", c.config.Subagents, c.approver.cli, c.approver.contextCLI)
	}

	// A Session with no child templates still keeps its Host context command.
	contextOnly := clihost.SubagentCLI{Socket: configured.Socket, ContextCommand: configured.ContextCommand, Models: func() clihost.SubagentModels { return clihost.SubagentModels{Lead: "x"} }}
	c, err = NewClient(Config{Binary: "/bin/true", Directory: workspace, Subagents: contextOnly})
	if err != nil {
		t.Fatal(err)
	}
	if c.config.Subagents.Binary != "" || c.config.Subagents.Templates != nil ||
		c.config.Subagents.ContextCommand != configured.ContextCommand || c.approver.contextCLI != configured.ContextCommand {
		t.Fatalf("context-only subagents = %+v approver cli = %q context = %q, want the context command with no child CLI", c.config.Subagents, c.approver.cli, c.approver.contextCLI)
	}
	if c.config.Subagents.Models == nil {
		t.Fatal("context-only subagents lost Models, want preserved")
	}
}
