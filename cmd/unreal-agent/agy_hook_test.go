//go:build linux || darwin

package main

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func runHookForTest(t *testing.T, stdin string) (string, error) {
	t.Helper()
	var stdout bytes.Buffer
	err := runAgyHook(nil, strings.NewReader(stdin), &stdout)
	return stdout.String(), err
}

func startSteeringSocket(t *testing.T, reply func(string) string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ua-hook-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, _ := bufio.NewReader(conn).ReadBytes('\n')
		if reply != nil {
			_, _ = conn.Write([]byte(reply(strings.TrimSpace(string(line)))))
		}
	}()
	return path
}

func TestAgyHookPreInvocationPrintsEmptyWithoutEnvironment(t *testing.T) {
	t.Setenv("UNREAL_AGENT_AGY_STEERING", "")
	stdout, err := runHookForTest(t, `{"hookEventName":"PreInvocation","conversationId":"sess-1"}`)
	if err != nil || stdout != "{}\n" {
		t.Fatalf("hook = %q, %v; want {}\\n, nil", stdout, err)
	}
}

func TestAgyHookPreInvocationInjectsSocketMessages(t *testing.T) {
	var got string
	socket := startSteeringSocket(t, func(request string) string {
		got = request
		return `{"messages":["first","second"]}` + "\n"
	})
	t.Setenv("UNREAL_AGENT_AGY_STEERING", socket)
	stdout, err := runHookForTest(t, `{"hookEventName":"PreInvocation","conversationId":"sess-1"}`)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"injectSteps":[{"userMessage":"first"},{"userMessage":"second"}]}` + "\n"
	if stdout != want {
		t.Fatalf("hook = %q, want %q", stdout, want)
	}
	var query map[string]string
	if err := json.Unmarshal([]byte(got), &query); err != nil || query["conversationId"] != "sess-1" {
		t.Fatalf("socket request = %q (%v), want conversationId sess-1", got, err)
	}
}

func TestAgyHookPreInvocationPrintsTerminate(t *testing.T) {
	socket := startSteeringSocket(t, func(string) string {
		return `{"messages":["ignored"],"terminate":true}` + "\n"
	})
	t.Setenv("UNREAL_AGENT_AGY_STEERING", socket)
	stdout, err := runHookForTest(t, `{"hookEventName":"PreInvocation","conversationId":"sess-1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"terminationBehavior":"terminate"}` + "\n"; stdout != want {
		t.Fatalf("hook = %q, want %q", stdout, want)
	}
}

func TestAgyHookPreInvocationErrorsPrintEmpty(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"socket missing", func(t *testing.T) {
			t.Setenv("UNREAL_AGENT_AGY_STEERING", filepath.Join(t.TempDir(), "missing"))
		}},
		{"socket garbage", func(t *testing.T) {
			t.Setenv("UNREAL_AGENT_AGY_STEERING", startSteeringSocket(t, func(string) string { return "not json\n" }))
		}},
		{"socket empty", func(t *testing.T) {
			t.Setenv("UNREAL_AGENT_AGY_STEERING", startSteeringSocket(t, func(string) string { return "{}\n" }))
		}},
		{"other event", func(t *testing.T) {
			dir, err := os.MkdirTemp("", "ua-hook-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			listener, err := net.Listen("unix", filepath.Join(dir, "s"))
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			t.Setenv("UNREAL_AGENT_AGY_STEERING", filepath.Join(dir, "s"))
		}},
		{"bad stdin", func(t *testing.T) {
			t.Setenv("UNREAL_AGENT_AGY_STEERING", startSteeringSocket(t, func(string) string { return `{"messages":["x"]}` + "\n" }))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t)
			stdin := `{"hookEventName":"PreInvocation","conversationId":"sess-1"}`
			if tc.name == "other event" {
				stdin = `{"hookEventName":"PostInvocation","conversationId":"sess-1"}`
			}
			if tc.name == "bad stdin" {
				stdin = `{`
			}
			stdout, err := runHookForTest(t, stdin)
			if err != nil || stdout != "{}\n" {
				t.Fatalf("hook = %q, %v; want {}\\n, nil", stdout, err)
			}
		})
	}
}

func TestAgyHookInstallWithoutAgy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var stdout bytes.Buffer
	if err := runAgyHook([]string{"install"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "agy was not found") {
		t.Fatalf("install output = %q, want agy was not found", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini")); !os.IsNotExist(err) {
		t.Fatalf(".gemini exists or stat failed: %v", err)
	}
}

func TestAgyHookInstallCreatesFileAndKeepsOtherMembers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := runAgyHook([]string{"install"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".gemini", "config", "hooks.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("new hooks.json mode = %o, want 0600", info.Mode().Perm())
	}
	var members map[string]struct {
		PreInvocation []agyHookCommandEntry `json:"PreInvocation"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &members); err != nil {
		t.Fatal(err)
	}
	entry, ok := members[agyHookMember]
	if !ok || len(entry.PreInvocation) != 1 ||
		entry.PreInvocation[0].Type != "command" || entry.PreInvocation[0].Command != agyHookCommand {
		t.Fatalf("unreal-agent entry = %+v", entry)
	}

	// Existing other members keep their content and the file keeps its mode.
	other := `{"PreToolUse":[{"type":"command","command":"echo hi","timeout":5}],"extra":{"n":9007199254740993}}`
	existing, err := json.Marshal(map[string]any{
		"other":        jsontext.Value(other),
		"unreal-agent": map[string]any{"old": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, existing, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runAgyHook([]string{"install"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("existing hooks.json mode = %o, want 0644", info.Mode().Perm())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(after, &parsed); err != nil {
		t.Fatal(err)
	}
	var wantOther map[string]any
	if err := json.Unmarshal([]byte(other), &wantOther); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(parsed["other"], wantOther) {
		t.Fatalf("other member = %#v, want %#v", parsed["other"], wantOther)
	}
	if _, ok := parsed["unreal-agent"].(map[string]any)["old"]; ok {
		t.Fatal("install kept the old unreal-agent member")
	}

	// Installing twice leaves one identical member.
	first := append([]byte(nil), after...)
	if err := runAgyHook([]string{"install"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("second install changed hooks.json:\n%s\n%s", first, second)
	}
	var rawMembers map[string]jsontext.Value
	if err := json.Unmarshal(second, &rawMembers); err != nil {
		t.Fatal(err)
	}
	if len(rawMembers) != 2 {
		t.Fatalf("hooks members = %d, want 2", len(rawMembers))
	}
}

func TestAgyHookInstallRefusesNonObject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "hooks.json")
	for _, content := range []string{"[]\n", "null\n", "{broken\n", `"text"`} {
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
		var stdout bytes.Buffer
		err := runAgyHook([]string{"install"}, strings.NewReader(""), &stdout)
		if err == nil || !strings.Contains(err.Error(), "not a JSON object") {
			t.Fatalf("content %q: err = %v, want not a JSON object", content, err)
		}
		got, readErr := os.ReadFile(path)
		if readErr != nil || string(got) != content {
			t.Fatalf("content %q changed to %q (%v)", content, got, readErr)
		}
		info, statErr := os.Stat(path)
		if statErr != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("content %q mode = %o (%v)", content, info.Mode().Perm(), statErr)
		}
		entries, readDirErr := os.ReadDir(dir)
		if readDirErr != nil || len(entries) != 1 {
			t.Fatalf("content %q left temp files: %v (%v)", content, entries, readDirErr)
		}
	}
}

func TestAgyHookUninstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var stdout bytes.Buffer
	// Missing file is a no-op.
	if err := runAgyHook([]string{"uninstall"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "hooks.json")
	if err := os.WriteFile(path, []byte(`{"other":{"x":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Missing member leaves the file untouched.
	before, _ := os.ReadFile(path)
	if err := runAgyHook([]string{"uninstall"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatalf("uninstall without member changed file: %s", after)
	}
	// Our member is removed and other members stay.
	if err := runAgyHook([]string{"install"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	if err := runAgyHook([]string{"uninstall"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(after, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 1 || parsed["other"] == nil {
		t.Fatalf("after uninstall = %#v, want only other", parsed)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("mode after uninstall = %o, want 0644", info.Mode().Perm())
	}
	// Removing the last member deletes the file.
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runAgyHook([]string{"install"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	if err := runAgyHook([]string{"uninstall"}, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("hooks.json exists after removing last member: %v", err)
	}
}

func TestAgyHookStaticCommand(t *testing.T) {
	t.Run("without hook env", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", agyHookCommand)
		cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
			return strings.HasPrefix(kv, "UNREAL_AGENT_AGY_HOOK=")
		})
		cmd.Stdin = strings.NewReader(`{"hookEventName":"PreInvocation","conversationId":"sess-1"}`)
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != "{}\n" {
			t.Fatalf("sh -c = %q, %v; want {}\\n, nil", out, err)
		}
	})
	t.Run("with hook env", func(t *testing.T) {
		dir := t.TempDir()
		argsPath := filepath.Join(dir, "args")
		stdinPath := filepath.Join(dir, "stdin")
		stub := filepath.Join(dir, "stub")
		script := "#!/bin/sh\nprintf '%s' \"$1\" > \"$STUB_ARGS\"\ncat > \"$STUB_STDIN\"\nprintf '{\"injectSteps\":[]}\\n'\n"
		if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", agyHookCommand)
		cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
			return strings.HasPrefix(kv, "UNREAL_AGENT_AGY_HOOK=")
		}), "UNREAL_AGENT_AGY_HOOK="+stub, "STUB_ARGS="+argsPath, "STUB_STDIN="+stdinPath)
		cmd.Stdin = strings.NewReader(`{"hookEventName":"PreInvocation","conversationId":"sess-1"}`)
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != "{\"injectSteps\":[]}\n" {
			t.Fatalf("sh -c = %q, %v", out, err)
		}
		gotArgs, _ := os.ReadFile(argsPath)
		if string(gotArgs) != "agy-hook" {
			t.Fatalf("stub args = %q, want agy-hook", gotArgs)
		}
		gotStdin, _ := os.ReadFile(stdinPath)
		if string(gotStdin) != `{"hookEventName":"PreInvocation","conversationId":"sess-1"}` {
			t.Fatalf("stub stdin = %q", gotStdin)
		}
	})
}

func TestAgyHookSubcommandRoute(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".gemini"), 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := runExecutableWithStreams(t.Context(), "unreal-agent", []string{"agy-hook", "install"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini", "config", "hooks.json")); err != nil {
		t.Fatalf("route did not install: %v", err)
	}
}

func TestAgyHookAutoInstallProtectsOtherConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	path := agyHooksPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) error { return runAgyHook(args, strings.NewReader(""), &bytes.Buffer{}) }
	if err := run("install", "--if-present"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unrelated Gemini setup changed: %v", err)
	}
	writeFakeAgy(t, home, "exit 1\n")
	if err := run("install", "--if-present"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte(agyHookMember)) {
		t.Fatalf("missing hook: %v", err)
	}
	other := []byte(`{"unreal-agent":{"PreInvocation":[{"type":"command","command":"custom"}]}}`)
	if err := os.WriteFile(path, other, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"install", "--if-present"}, {"uninstall"}} {
		if err := run(args...); err == nil {
			t.Fatal("expected a conflicting hook warning")
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, other) {
			t.Fatalf("custom entry changed by %s: %v", args, err)
		}
	}
}
