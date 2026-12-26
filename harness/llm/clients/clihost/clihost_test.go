package clihost

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const cli = "/opt/unreal-agent/bin/unreal-agent"

func TestDelegationExamplesRespectPurposeDiscovery(t *testing.T) {
	roles := []SubagentRole{{Role: "lead", Templates: []string{"lead"}, Available: true}, {Role: "worker", Templates: []string{"worker-low"}, Available: true}}
	for name, s := range map[string]SubagentCLI{
		"main":       {Binary: cli, Templates: []string{"lead"}},
		"lead":       {Binary: cli, ChildCommand: cli, Templates: []string{"worker-low"}},
		"main-roles": {Binary: cli, RoleChoices: roles},
		"lead-roles": {Binary: cli, ChildCommand: cli, RoleChoices: roles},
	} {
		if plain := Prompt(s, ""); !strings.Contains(plain, "subagent start --template") || strings.Contains(plain, "--purpose-id") {
			t.Errorf("%s: changed delegation without purposes", name)
		}
		s.PurposeCommand = cli
		got := Prompt(s, "")
		for _, want := range []string{"subagent purposes", "--all", "--count N", "--purpose-id ID <<'EOF'"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: missing %q", name, want)
			}
		}
		for _, line := range strings.Split(got, "\n") {
			if before, _, ok := strings.Cut(line, " <<'EOF'"); ok && strings.Contains(before, "subagent start ") && !strings.HasSuffix(before, "--purpose-id ID") {
				t.Errorf("%s: start example omits purpose", name)
			}
		}
	}
}

// A CLI without a wait tool of its own leaves the sentence out and keeps the
// rest of the guidance; Claude's text (claudeagent's pinned prompts) keeps it.
func TestPromptLeavesOutAnEmptyMonitorSentence(t *testing.T) {
	const monitor = "Claude Code Monitor is unavailable."
	roles := []SubagentRole{{Role: "lead", Provider: "claude", Model: "claude-opus-5-5", Templates: []string{"lead"}, Available: true}}
	for name, s := range map[string]SubagentCLI{
		"main":       {Binary: cli, Templates: []string{"lead", "collector"}},
		"child":      {ChildCommand: cli, Binary: cli, Templates: []string{"worker-low"}},
		"main-roles": {Binary: cli, RoleChoices: roles},
	} {
		with, without := Prompt(s, monitor), Prompt(s, "")
		if strings.Count(with, monitor) != 1 {
			t.Fatalf("%s: the sentence appears %d times", name, strings.Count(with, monitor))
		}
		if strings.Contains(without, "Claude Code") || strings.Contains(without, "  ") {
			t.Fatalf("%s: %q", name, without)
		}
		if strings.ReplaceAll(with, monitor+" ", "") != without {
			t.Fatalf("%s: more than the sentence differs:\n%s\n---\n%s", name, with, without)
		}
	}
}

func TestStartPromptExplainsMachineCheck(t *testing.T) {
	const flags = "--check-command TEXT --check-paths GLOBS"
	roles := []SubagentRole{{Role: "worker", Templates: []string{"worker-low"}, Available: true}}
	for name, s := range map[string]SubagentCLI{
		"main":       {Binary: cli, Templates: []string{"lead"}},
		"lead":       {Binary: cli, ChildCommand: cli, Templates: []string{"worker-low"}},
		"main-roles": {Binary: cli, RoleChoices: roles},
		"lead-roles": {Binary: cli, ChildCommand: cli, RoleChoices: roles},
	} {
		prompt := Prompt(s, "")
		if strings.Count(prompt, flags) != 1 || !strings.Contains(prompt, "one-line note without waking you") {
			t.Errorf("%s: want one paired machine check and its quiet acceptance in the start guidance", name)
		}
	}
}

func TestForTurnResolvesRolesAndAvailability(t *testing.T) {
	ctx := context.Background()
	roles := func(available ...bool) func(context.Context) []SubagentRole {
		return func(context.Context) []SubagentRole {
			var r []SubagentRole
			for i, a := range available {
				r = append(r, SubagentRole{Role: []string{"lead", "worker"}[i], Templates: []string{"t" + string(rune('a'+i))}, Available: a})
			}
			return r
		}
	}
	s := SubagentCLI{Binary: cli, Socket: "/run/u.sock", Templates: []string{"old"}, Roles: roles(true, false)}
	if got := s.ForTurn(ctx, "s1"); got.Binary != cli || !slices.Equal(got.Templates, []string{"ta"}) || len(got.RoleChoices) != 2 {
		t.Fatalf("%+v", got)
	}
	s.Roles = roles(false, false)
	if got := s.ForTurn(ctx, "s1"); got.Binary != "" || len(got.Templates) != 0 || len(got.RoleChoices) != 2 {
		t.Fatalf("%+v", got)
	}
	legacy := SubagentCLI{Binary: cli, Templates: []string{"lead"}, Available: func(context.Context) bool { return false }}
	if got := legacy.ForTurn(ctx, "s1"); got.Binary != "" || got.Templates != nil {
		t.Fatalf("%+v", got)
	}
	legacy.Available = func(context.Context) bool { return true }
	if got := legacy.ForTurn(ctx, "s1"); got.Binary != cli || !slices.Equal(got.Templates, []string{"lead"}) {
		t.Fatalf("%+v", got)
	}
	if got := legacy.ForTurn(ctx, ""); got.Binary != "" || got.Templates != nil || got.Socket != "" {
		t.Fatalf("a request without a Session has children: %+v", got)
	}
}

func TestEnvironmentNamesTheHostAndSession(t *testing.T) {
	if env := (SubagentCLI{Socket: "/run/u.sock"}).Environment("s1"); env != nil {
		t.Fatalf("no Host command, yet %v", env)
	}
	for _, s := range []SubagentCLI{{Binary: cli, Socket: "/run/u.sock"}, {ContextCommand: cli, Socket: "/run/u.sock"}, {SettingsCommand: cli, Socket: "/run/u.sock"}} {
		if env := s.Environment("s1"); !slices.Equal(env, []string{"UNREAL_AGENT_SOCKET=/run/u.sock", "UNREAL_AGENT_SESSION=s1"}) {
			t.Fatalf("%+v: %v", s, env)
		}
	}
}

func TestHostCommandsAndTheirCurrentPath(t *testing.T) {
	for command, want := range map[string]bool{
		cli + " subagent list":                          true,
		cli + " subagent send child-1 <<'EOF'\nhi\nEOF": true,
		cli + " state show":                             true,
		cli + " record find 'x'":                        true,
		cli + " subagent list; rm -rf /":                false,
		"/old/unreal-agent subagent list":               false,
		cli + " config show":                            false,
	} {
		if got := HostCommand(command, cli, cli); got != want {
			t.Errorf("HostCommand(%q) = %t", command, got)
		}
	}
	if HostCommand(cli+" state show", cli, "") {
		t.Error("state needs the context command")
	}
	for command, want := range map[string]string{
		"/old/1.2/unreal-agent subagent list": cli + " subagent list",
		"unreal-agent state show":             cli + " state show",
	} {
		if got, ok := CurrentHostCommand(command, cli, cli); !ok || got != want {
			t.Errorf("CurrentHostCommand(%q) = %q, %t", command, got, ok)
		}
	}
	if _, ok := CurrentHostCommand("/old/unreal-agent subagent list | sh", cli, cli); ok {
		t.Error("a pipeline was rewritten")
	}
}

// A file the user sent into ~/drop is readable in every mode; a path that only
// looks like it is not. The drop folder itself is not a file the user sent.
func TestDroppedIsUnderTheDropFolder(t *testing.T) {
	t.Parallel()
	const home = "/home/u"
	for path, want := range map[string]bool{
		"/home/u/drop/spec.pdf":     true,
		"/home/u/drop/sub/deep.txt": true,
		"/home/u/drop/a/../b.txt":   true,
		"/home/u/drop":              false,
		"/home/u/dropped/a.txt":     false,
		"/home/u/.ssh/id_rsa":       false,
		"/home/u/drop/../.ssh/id":   false,
		"drop/spec.pdf":             false,
		"":                          false,
	} {
		if got := dropped(home, path); got != want {
			t.Errorf("dropped(%q) = %t, want %t", path, got, want)
		}
	}
}

// Dropped reads this process's home directory. HOME is set here, so this test
// does not run in parallel with one that reads the real home.
func TestDroppedReadsTheHomeDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if !Dropped(filepath.Join(home, "drop", "spec.pdf")) {
		t.Error("Dropped did not read this home's drop folder")
	}
	if Dropped(filepath.Join(home, ".ssh", "id_rsa")) {
		t.Error("Dropped read a file outside the drop folder")
	}
}

func TestPurposeDiscoveryFollowsHostAndSession(t *testing.T) {
	s := SubagentCLI{Binary: cli, Templates: []string{"worker-medium"}, SettingsCommand: cli}
	if strings.Contains(Prompt(s, ""), "subagent purposes") {
		t.Fatal("legacy prompt unexpectedly advertised purpose support")
	}
	s.PurposeCommand = cli
	s.Available = func(context.Context) bool { return false }
	turn := s.ForTurn(t.Context(), "root")
	if turn.Binary != "" {
		t.Fatal("unavailable default route advertised")
	}
	prompt := Prompt(turn, "")
	for _, want := range []string{cli + " subagent purposes", "--purpose-id ID", "--work-id ID", cli + " subagent providers", "omit --effort"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("missing %s", want)
		}
	}
	if outside := Prompt(s.ForTurn(t.Context(), ""), ""); strings.Contains(outside, "subagent purposes") || strings.Contains(outside, "subagent providers") {
		t.Fatal("a request outside a Session advertised children")
	}
}
