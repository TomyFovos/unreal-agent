//go:build linux

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// mobileTestShortHome creates a home under a short path, which the Host socket
// path budget needs (13.1).
func mobileTestShortHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(privateCLIDirectory(t), "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	return home
}

// mobileTestShortTarget creates a home with one bound workspace and one
// session, and returns the target the bridge looks up.
func mobileTestShortTarget(t *testing.T, name string) (string, mobileTarget) {
	t.Helper()
	home := mobileTestShortHome(t)
	workspace := mobileTestWorkspace(t, home, "project")
	key := mobileTestRepo(t, home, workspace, "default")
	state := mobileTestStateDirectory(t, home, key)
	mobileTestSession(t, state, name, time.Now())
	target, err := mobileFindTarget(t.Context(), home, key, name)
	if err != nil {
		t.Fatal(err)
	}
	return home, target
}

// mobileTestLauncherSettings writes the wrapper's launcher.json.
func mobileTestLauncherSettings(t *testing.T, home string, value any) string {
	t.Helper()
	path := filepath.Join(home, ".config", "unreal-agent-common", "launcher.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	mobileTestWriteJSON(t, path, value)
	return path
}

// mobileTestRuntimeConfig writes the runtime configuration a workspace has
// after it was opened once on the PC.
func mobileTestRuntimeConfig(t *testing.T, target mobileTarget, value any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(target.config), 0o700); err != nil {
		t.Fatal(err)
	}
	mobileTestWriteJSON(t, target.config, value)
}

// mobileTestFailureCode is the wire code of a failure of 3章.
func mobileTestFailureCode(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("no failure was returned")
	}
	_, reply := mobileErrorReplyFor(err)
	return reply.Error
}

// mobileTestNothing checks that a path and everything under it stays absent.
func mobileTestNothing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s exists after the call: %v", path, err)
	}
}

// mobileTestNoBinary is a binary hook that fails when it is called. The steps
// before starting a Host must not resolve the executable (5.3).
func mobileTestNoBinary(called *bool) func(string) (string, []string, error) {
	return func(string) (string, []string, error) {
		*called = true
		return "", nil, errors.New("the Host binary must not be resolved")
	}
}

// TestMobileParseID covers the accepted shapes of 4.1 and the rejected ones.
func TestMobileParseID(t *testing.T) {
	const state = "r-0123456789abcdef"
	accepted := []struct {
		id, state, name string
	}{
		{state + ".default", state, "default"},
		{state + ".session-1", state, "session-1"},
		{state + "-a1.default", state + "-a1", "default"},
		{state + "-a1.work-2", state + "-a1", "work-2"},
	}
	for _, test := range accepted {
		gotState, gotName, err := mobileParseID(test.id)
		if err != nil {
			t.Errorf("mobileParseID(%q) failed: %v", test.id, err)
			continue
		}
		if gotState != test.state || gotName != test.name {
			t.Errorf("mobileParseID(%q) = %q, %q; want %q, %q", test.id, gotState, gotName, test.state, test.name)
		}
	}
	rejected := []string{
		"",
		".",
		state,
		state + ".",
		".default",
		state + ".default.more",
		state + ".child-1",
		state + ".a_b",
		state + ".a/b",
		state + ".a b",
		strings.ToUpper(state) + ".default",
		"r-0123456789ABCDEF.default",
		"r-0123456789abcde.default",
		"R-" + "0123456789abcdef" + ".default",
	}
	for _, id := range rejected {
		_, _, err := mobileParseID(id)
		if code := mobileTestFailureCode(t, err); code != "invalid_id" {
			t.Errorf("mobileParseID(%q) failed with %q, want invalid_id", id, code)
		}
	}
}

// TestMobileFindTarget covers matching against the ledger before deduplication
// and the kit's paths of 4.3.
func TestMobileFindTarget(t *testing.T) {
	home := mobileTestShortHome(t)
	workspace := mobileTestWorkspace(t, home, "project")
	key := mobileTestRepo(t, home, workspace, "default")
	state := mobileTestStateDirectory(t, home, key)
	when := time.Now()
	mobileTestSession(t, state, "work", when)

	t.Run("match", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", "")
		target, err := mobileFindTarget(t.Context(), home, key, "work")
		if err != nil {
			t.Fatal(err)
		}
		want := mobileTarget{
			shared:     filepath.Join(home, ".local", "state", "unreal-agent"),
			state:      key,
			name:       "work",
			workspace:  workspace,
			root:       filepath.Join(home, ".config", "unreal-agent-common", "repos", key),
			configHome: filepath.Join(home, ".config", "unreal-agent-common", "repos", key, "native"),
			config:     filepath.Join(home, ".config", "unreal-agent-common", "repos", key, "native", "unreal-agent", "runtime.json"),
			dir:        filepath.Join(home, ".local", "state", "unreal-agent-common", key),
			socket:     filepath.Join(home, ".local", "state", "unreal-agent-common", key, "run", "host.sock"),
		}
		if target != want {
			t.Errorf("target = %#v, want %#v", target, want)
		}
		if target.workspace != workspace {
			t.Errorf("workspace = %q, want %q", target.workspace, workspace)
		}
	})

	t.Run("instance", func(t *testing.T) {
		instance := key + "-a1"
		instanceState := mobileTestStateDirectory(t, home, instance)
		mobileTestSession(t, instanceState, "work", when)
		target, err := mobileFindTarget(t.Context(), home, instance, "work")
		if err != nil {
			t.Fatal(err)
		}
		if target.state != instance || target.workspace != workspace {
			t.Errorf("target = %#v, want state %q in workspace %q", target, instance, workspace)
		}
		if want := filepath.Join(home, ".config", "unreal-agent-common", "repos", instance); target.root != want {
			t.Errorf("root = %q, want %q", target.root, want)
		}
		if want := filepath.Join(home, ".local", "state", "unreal-agent-common", instance, "run", "host.sock"); target.socket != want {
			t.Errorf("socket = %q, want %q", target.socket, want)
		}
	})

	t.Run("duplicate", func(t *testing.T) {
		// The same name in another instance is gone from GET /sessions but
		// stays reachable by its own ID (4.2).
		instance := key + "-b2"
		mobileTestSession(t, mobileTestStateDirectory(t, home, instance), "work", when)
		sessions, err := mobileListSessions(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(sessions))
		for _, item := range sessions {
			names = append(names, item.state+"."+item.name)
		}
		if !slices.Contains(names, key+".work") && !slices.Contains(names, instance+".work") {
			t.Fatalf("session work is not listed: %v", names)
		}
		if len(names) != 1 {
			t.Fatalf("listed sessions = %v, want the one copy the list keeps", names)
		}
		for _, name := range []string{key, instance} {
			target, err := mobileFindTarget(t.Context(), home, name, "work")
			if err != nil {
				t.Fatalf("state %q: %v", name, err)
			}
			if target.state != name {
				t.Errorf("target state = %q, want %q", target.state, name)
			}
		}
	})

	t.Run("unknown", func(t *testing.T) {
		_, err := mobileFindTarget(t.Context(), home, key, "missing")
		if code := mobileTestFailureCode(t, err); code != "session_not_found" {
			t.Errorf("missing name failed with %q, want session_not_found", code)
		}
		_, err = mobileFindTarget(t.Context(), home, "r-0000000000000000", "work")
		if code := mobileTestFailureCode(t, err); code != "session_not_found" {
			t.Errorf("missing state failed with %q, want session_not_found", code)
		}
	})
}

// TestMobileLaunchOptions covers the options of 5.2 and that the bridge's own
// XDG variables do not reach them (O8).
func TestMobileLaunchOptions(t *testing.T) {
	home, target := mobileTestShortTarget(t, "work")
	before, err := mobileLaunchOptions(target, home)
	if err != nil {
		t.Fatal(err)
	}
	if before.config != target.config {
		t.Errorf("config = %q, want %q", before.config, target.config)
	}
	if want := filepath.Join(target.dir, "sessions"); before.sessions != want {
		t.Errorf("sessions = %q, want %q", before.sessions, want)
	}
	if before.state != target.dir || before.socket != target.socket {
		t.Errorf("state, socket = %q, %q; want %q, %q", before.state, before.socket, target.dir, target.socket)
	}
	if before.id != session.ID(target.name) {
		t.Errorf("session = %q, want %q", before.id, target.name)
	}
	if !before.normal {
		t.Error("normal = false, want the normal runtime")
	}
	if before.credentials != "" || before.codexFile != "" {
		t.Errorf("credentials, codex file = %q, %q; want both empty", before.credentials, before.codexFile)
	}
	// The bridge's environment must not change the options (5.2).
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "elsewhere", "state"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "elsewhere", "run"))
	after, err := mobileLaunchOptions(target, home)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("options with XDG variables = %#v, want %#v", after, before)
	}
}

// TestMobileHostBinary covers the launcher.json lookup of 5.3.
func TestMobileHostBinary(t *testing.T) {
	home := mobileTestShortHome(t)
	if _, err := mobileHostBinary(home); err == nil {
		t.Error("a missing launcher.json resolved a binary")
	}
	mobileTestLauncherSettings(t, home, map[string]any{"BinaryDirectory": "bin"})
	if _, err := mobileHostBinary(home); err == nil {
		t.Error("a relative BinaryDirectory resolved a binary")
	}
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	mobileTestLauncherSettings(t, home, map[string]any{"BinaryDirectory": bin, "Home": home})
	if _, err := mobileHostBinary(home); err == nil {
		t.Error("a missing executable resolved a binary")
	}
	if err := os.MkdirAll(filepath.Join(bin, "unreal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := mobileHostBinary(home); err == nil {
		t.Error("a directory named unreal resolved a binary")
	}
	if err := os.Remove(filepath.Join(bin, "unreal")); err != nil {
		t.Fatal(err)
	}
	mobileTestWrite(t, filepath.Join(bin, "unreal"), []byte("#!/bin/sh\n"), 0o700)
	got, err := mobileHostBinary(home)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(bin, "unreal"); got != want {
		t.Errorf("binary = %q, want %q", got, want)
	}
}

// TestMobileHostCommand covers the command of 5.4 without starting it (O7).
func TestMobileHostCommand(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", filepath.Join("/elsewhere", "config"))
	t.Setenv("OPENAI_CODEX_ACCESS_TOKEN", "token")
	t.Setenv("OPENAI_CODEX_ACCOUNT_ID", "account")
	home, target := mobileTestShortTarget(t, "work")
	o, err := mobileLaunchOptions(target, home)
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(home, "bin", "unreal")
	prefix := []string{"--test-prefix", "one"}
	cmd := mobileHostCommand(binary, prefix, o, target.workspace, target.configHome)
	if cmd.Path != binary {
		t.Errorf("path = %q, want %q", cmd.Path, binary)
	}
	if cmd.Args[0] != "unreal-agent" {
		t.Errorf("argv[0] = %q, want unreal-agent", cmd.Args[0])
	}
	if want := append(slices.Clone(prefix), backgroundArguments(o)...); !slices.Equal(cmd.Args[1:], want) {
		t.Errorf("args = %q, want %q", cmd.Args[1:], want)
	}
	if cmd.Dir != target.workspace {
		t.Errorf("directory = %q, want %q", cmd.Dir, target.workspace)
	}
	var configHomes []string
	for _, entry := range cmd.Env {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "XDG_CONFIG_HOME":
			configHomes = append(configHomes, value)
		case "OPENAI_CODEX_ACCESS_TOKEN", "OPENAI_CODEX_ACCOUNT_ID":
			t.Errorf("environment carries %s", key)
		}
	}
	if len(configHomes) != 1 || configHomes[0] != target.configHome {
		t.Errorf("XDG_CONFIG_HOME values = %q, want [%q]", configHomes, target.configHome)
	}
}

// TestMobileEnsureHostConfigMissing covers O4: no configuration means
// config_missing, and nothing is created.
func TestMobileEnsureHostConfigMissing(t *testing.T) {
	home, target := mobileTestShortTarget(t, "work")
	bridge := newMobileBridge(home, io.Discard)
	defer bridge.close()
	called := false
	bridge.binary = mobileTestNoBinary(&called)
	client, err := bridge.ensureHost(t.Context(), target)
	if client != nil {
		t.Errorf("client = %v, want none", client)
	}
	if code := mobileTestFailureCode(t, err); code != "config_missing" {
		t.Errorf("failure = %q, want config_missing", code)
	}
	if called {
		t.Error("the Host binary was resolved")
	}
	mobileTestNothing(t, target.config)
	mobileTestNothing(t, target.configHome)
	mobileTestNothing(t, filepath.Join(target.dir, "run"))
}

// TestMobileEnsureHostLauncherMissing covers the first half of O14: a
// configuration without launcher.json cannot start a Host.
func TestMobileEnsureHostLauncherMissing(t *testing.T) {
	home, target := mobileTestShortTarget(t, "work")
	mobileTestRuntimeConfig(t, target, map[string]any{})
	bridge := newMobileBridge(home, io.Discard)
	defer bridge.close()
	called := false
	resolve := bridge.binary
	bridge.binary = func(home string) (string, []string, error) {
		called = true
		return resolve(home)
	}
	client, err := bridge.ensureHost(t.Context(), target)
	if client != nil {
		t.Errorf("client = %v, want none", client)
	}
	if code := mobileTestFailureCode(t, err); code != "host_failed" {
		t.Errorf("failure = %q, want host_failed", code)
	}
	if !called {
		t.Error("the Host binary was not resolved, so the start was not attempted")
	}
}

// TestMobileOpenInvalidID covers the first half of O11: a malformed ID stops
// before the ledger and the Host.
func TestMobileOpenInvalidID(t *testing.T) {
	home := mobileTestShortHome(t)
	bridge := newMobileBridge(home, io.Discard)
	defer bridge.close()
	called := false
	bridge.binary = mobileTestNoBinary(&called)
	for _, id := range []string{"", "r-0123456789abcdef", "r-0123456789abcdef.child-1", "no-dot"} {
		request := httptest.NewRequest(http.MethodPost, "/sessions/"+id+"/open", nil)
		if code := mobileTestFailureCode(t, bridge.open(request, id)); code != "invalid_id" {
			t.Errorf("open(%q) failed with %q, want invalid_id", id, code)
		}
	}
	if called {
		t.Error("the Host binary was resolved for an invalid ID")
	}
}

// TestMobileOpenSessionNotFound covers the second half of O11: a well formed
// ID that the ledger does not list.
func TestMobileOpenSessionNotFound(t *testing.T) {
	home := mobileTestShortHome(t)
	bridge := newMobileBridge(home, io.Discard)
	defer bridge.close()
	called := false
	bridge.binary = mobileTestNoBinary(&called)
	const id = "r-0123456789abcdef.default"
	request := httptest.NewRequest(http.MethodPost, "/sessions/"+id+"/open", nil)
	if code := mobileTestFailureCode(t, bridge.open(request, id)); code != "session_not_found" {
		t.Errorf("open failed with %q, want session_not_found", code)
	}
	if called {
		t.Error("the Host binary was resolved for a session that is not listed")
	}
	mobileTestNothing(t, filepath.Join(home, ".local", "state", "unreal-agent-common", "r-0123456789abcdef"))
}

// The tests below are the base of 13.1: the real Host runs in another process
// (the test binary runs TestLauncherServeProcess) and the bridge is driven over
// HTTP. Every Host is a child of this test process; each test stops only the
// Hosts that serve its own socket, so Hosts of other tests are left alone.

// mobileTestCodexToken and mobileTestCodexAccount are the external Codex
// credentials the fake model endpoint accepts (13.1).
const (
	mobileTestCodexToken   = "mobile-host-codex-token"
	mobileTestCodexAccount = "mobile-host-codex-account"
)

// mobileTestModelEndpoint answers one Codex Responses turn and checks the
// external Codex headers, like newLauncherFixture (13.1).
func mobileTestModelEndpoint(t *testing.T) *httptest.Server {
	t.Helper()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+mobileTestCodexToken {
			t.Errorf("model endpoint Authorization = %q, want the external Codex token", got)
		}
		if got := r.Header.Get("ChatGPT-Account-ID"); got != mobileTestCodexAccount {
			t.Errorf("model endpoint account = %q, want the external Codex account", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"mobile host response\"}]}]}}\n\n")
	}))
	t.Cleanup(endpoint.Close)
	return endpoint
}

// mobileTestHostSetup prepares the private home and environment of 13.1 and
// writes the runtime configuration that points the workspace at the fake model
// endpoint. It must run before any Host starts.
func mobileTestHostSetup(t *testing.T, home string, target mobileTarget) *httptest.Server {
	t.Helper()
	endpoint := mobileTestModelEndpoint(t)
	root := filepath.Dir(home)
	runtime, bin, codex := filepath.Join(root, "run"), filepath.Join(root, "bin"), filepath.Join(home, ".codex")
	for _, dir := range []string{runtime, bin, codex} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A stub keeps the Host from reaching a Claude Code install of this machine.
	mobileTestWrite(t, filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
	writeCodexAuth(t, filepath.Join(codex, "auth.json"), mobileTestCodexToken, mobileTestCodexAccount)
	mobileTestWrite(t, filepath.Join(codex, "models_cache.json"), []byte(normalCodexCache), 0o600)
	for key, value := range map[string]string{
		"UA_LAUNCHER_HELPER":          "1",
		"HOME":                        home,
		"XDG_CONFIG_HOME":             target.configHome,
		"XDG_STATE_HOME":              "",
		"XDG_RUNTIME_DIR":             runtime,
		"CODEX_HOME":                  "",
		"OPENAI_CODEX_AUTH_FILE":      "",
		"UNREAL_HARNESS_LLM_PROVIDER": "",
		"UNREAL_HARNESS_LLM_MODEL":    "",
		"CLAUDE_CONFIG_DIR":           "",
	} {
		t.Setenv(key, value)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	mobileTestRuntimeConfig(t, target, codexServeConfiguration(target.workspace, endpoint.URL))
	return endpoint
}

// mobileTestInstanceTarget creates the ledger entry of a session in an
// instance state directory (4.2, O13).
func mobileTestInstanceTarget(t *testing.T, home, name, instance string) mobileTarget {
	t.Helper()
	workspace := mobileTestWorkspace(t, home, "project")
	key := mobileTestRepo(t, home, workspace, instance)
	state := mobileTestStateDirectory(t, home, key)
	mobileTestSession(t, state, name, time.Now())
	target, err := mobileFindTarget(t.Context(), home, key, name)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

// mobileTestRemoveSession drops the placeholder session so the first wrapper
// run creates the canonical file (13.1).
func mobileTestRemoveSession(t *testing.T, target mobileTarget) {
	t.Helper()
	if err := os.Remove(filepath.Join(target.dir, "sessions", target.name+".session.jsonl")); err != nil {
		t.Fatal(err)
	}
}

// mobileTestWrapperRun reproduces one wrapper run of 13.1: the same arguments,
// the same XDG_CONFIG_HOME and the workspace as working directory. It returns
// the view the attach saw and how often the run had to start a Host.
func mobileTestWrapperRun(t *testing.T, target mobileTarget, submit bool) (host.View, int32) {
	t.Helper()
	t.Chdir(target.workspace)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var starts atomic.Int32
	var view host.View
	run := launcher{
		start: func(o launchOptions) (*backgroundHost, error) {
			starts.Add(1)
			return spawnBackgroundHost(os.Args[0], []string{"-test.run=^TestLauncherServeProcess$", "--"}, o)
		},
		attach: func(ctx context.Context, client *gateway.Client, id session.ID, _ string) error {
			current, err := client.Inspect(ctx, id, 0, 256)
			if err != nil {
				return err
			}
			if !current.Running {
				return fmt.Errorf("session %s is not running after the wrapper open", id)
			}
			if submit {
				input := inbox.Input{ID: "pc-input", Kind: inbox.InputExternal, Payload: []byte(`"こんにちは"`)}
				if _, err = client.Submit(ctx, id, current.Generation, input); err != nil {
					return err
				}
				// Wait for the turn's canonical record; Running is the Host's
				// ownership of the session, not the turn (6.4).
				current = inspectInteractive(t, client, id, func(v host.View) bool {
					return responseCount(v) > 0
				})
			}
			view = current
			return nil
		},
	}
	args := []string{"--state-directory", target.dir, "--socket", target.socket, "--", target.name}
	if err := run.run(ctx, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	return view, starts.Load()
}

// mobileTestServer is the bridge on a real HTTP server and the Host starts it
// made (13.1).
type mobileTestServer struct {
	bridge *mobileBridge
	server *httptest.Server
	starts atomic.Int32
}

// mobileTestServe starts the bridge with the wrapper's binary hook replaced by
// this test binary (13.1).
func mobileTestServe(t *testing.T, home string) *mobileTestServer {
	t.Helper()
	bridge := newMobileBridge(home, io.Discard)
	server := &mobileTestServer{bridge: bridge}
	bridge.binary = func(string) (string, []string, error) {
		server.starts.Add(1)
		return os.Args[0], []string{"-test.run=^TestLauncherServeProcess$", "--"}, nil
	}
	server.server = httptest.NewServer(bridge)
	t.Cleanup(func() {
		server.server.Close()
		bridge.close()
	})
	return server
}

// do is one POST /sessions/<id>/open. It does not fail the test, so concurrent
// opens can share it.
func (s *mobileTestServer) do(ctx context.Context, id string) (int, []byte, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.server.URL+"/sessions/"+id+"/open", nil)
	if err != nil {
		return 0, nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, nil, err
	}
	return response.StatusCode, body, nil
}

func (s *mobileTestServer) open(t *testing.T, id string) (int, []byte) {
	t.Helper()
	status, body, err := s.do(t.Context(), id)
	if err != nil {
		t.Fatalf("POST /sessions/%s/open: %v", id, err)
	}
	return status, body
}

// mobileTestOpenOK asserts the 200 reply of 6.3 carries nothing but the ID.
func mobileTestOpenOK(t *testing.T, server *mobileTestServer, id string) {
	t.Helper()
	status, body := server.open(t, id)
	if status != http.StatusOK {
		t.Fatalf("open(%s) = %d %s, want 200", id, status, body)
	}
	var reply map[string]string
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("open(%s) body %q: %v", id, body, err)
	}
	if len(reply) != 1 || reply["id"] != id {
		t.Errorf("open(%s) reply = %v, want only id %q", id, reply, id)
	}
}

// mobileTestOpenFailure asserts the status and the wire code of 3章.
func mobileTestOpenFailure(t *testing.T, server *mobileTestServer, id, code string, status int) {
	t.Helper()
	gotStatus, body := server.open(t, id)
	if gotStatus != status {
		t.Fatalf("open(%s) = %d %s, want %d %s", id, gotStatus, body, status, code)
	}
	var reply mobileErrorReply
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("open(%s) body %q: %v", id, body, err)
	}
	if reply.Error != code {
		t.Errorf("open(%s) failure = %q (%s), want %q", id, reply.Error, reply.Message, code)
	}
}

// mobileTestInspect reads the view from a client of its own (6.4).
func mobileTestInspect(t *testing.T, target mobileTarget, name string) host.View {
	t.Helper()
	client := gateway.NewClient(target.socket)
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	view, err := client.Inspect(ctx, session.ID(name), 0, 256)
	if err != nil {
		t.Fatalf("Inspect(%s): %v", name, err)
	}
	return view
}

// mobileTestTrackHosts stops the Hosts this test started, also when it fails.
// Register it after mobileTestHostSetup and before the bridge: cleanups run in
// reverse order, so the bridge closes first and the endpoint last (13.1, 7.5).
func mobileTestTrackHosts(t *testing.T, target mobileTarget) {
	t.Helper()
	t.Cleanup(func() { mobileTestStopHosts(t, target) })
}

// mobileTestSocketHosts lists the direct children of this test process that
// serve the target's socket. The wrapper passes no --state-directory to the
// Host, so the socket tells this test's Hosts from every other one.
func mobileTestSocketHosts(t *testing.T, target mobileTarget) []int {
	t.Helper()
	output, err := exec.Command("pgrep", "-P", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil
		}
		t.Fatalf("listing the children of this test: %v", err)
	}
	needle := "--socket " + target.socket
	var pids []int
	for _, field := range strings.Fields(string(output)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			continue
		}
		command, err := exec.Command("ps", "-ww", "-p", strconv.Itoa(pid), "-o", "command=").Output()
		if err != nil {
			continue // the child exited meanwhile
		}
		at := strings.Index(string(command), needle)
		if at < 0 {
			continue
		}
		if rest := string(command)[at+len(needle):]; rest != "" && rest[0] != ' ' && rest[0] != '\n' {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// mobileTestStopHosts stops this test's Hosts with SIGTERM, waits up to five
// seconds and kills what is left (13.1, 7.5).
func mobileTestStopHosts(t *testing.T, target mobileTarget) {
	t.Helper()
	pids := mobileTestSocketHosts(t, target)
	for _, pid := range pids {
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("stopping Host %d: %v", pid, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, pid := range pids {
		if mobileTestWaitGone(pid, deadline) {
			continue
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("killing Host %d: %v", pid, err)
		}
		if !mobileTestWaitGone(pid, time.Now().Add(time.Second)) {
			t.Errorf("Host %d did not stop", pid)
		}
	}
}

// mobileTestWaitGone reports whether the process was gone before the deadline.
func mobileTestWaitGone(pid int, deadline time.Time) bool {
	for {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// mobileTestConfigEntry is one file of the configuration root (O16).
type mobileTestConfigEntry struct {
	path string
	mode os.FileMode
	data []byte
}

// mobileTestConfigFiles lists the files below the configuration root with
// their path, mode and bytes, in walk order.
func mobileTestConfigFiles(t *testing.T, root string) []mobileTestConfigEntry {
	t.Helper()
	var files []mobileTestConfigEntry
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, mobileTestConfigEntry{path: relative, mode: info.Mode().Perm(), data: data})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestMobileOpenStartsHost covers O1: an open of a stopped workspace starts one
// Host and answers with the ID of 6.3.
func TestMobileOpenStartsHost(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, true); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	mobileTestStopHosts(t, target)

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	if got := server.starts.Load(); got != 1 {
		t.Errorf("the bridge started %d Hosts, want 1", got)
	}
	if view := mobileTestInspect(t, target, target.name); !view.Running {
		t.Errorf("session %s is not running after open", target.name)
	}
}

// TestMobileOpenRunningKeepsHost covers O2: an open of a running session starts
// no Host and keeps the generation.
func TestMobileOpenRunningKeepsHost(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	opened, starts := mobileTestWrapperRun(t, target, false)
	if !opened.Running || starts != 1 {
		t.Fatalf("the wrapper left running=%v after %d starts, want running after 1", opened.Running, starts)
	}

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	first := mobileTestInspect(t, target, target.name)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	second := mobileTestInspect(t, target, target.name)
	if got := server.starts.Load(); got != 0 {
		t.Errorf("the bridge started %d Hosts, want 0 for a running session", got)
	}
	if first.Generation != opened.Generation || second.Generation != opened.Generation {
		t.Errorf("generations = %q, %q; want %q unchanged", first.Generation, second.Generation, opened.Generation)
	}
}

// TestMobileOpenResumesStopped covers O3: after the PC talked and the Host is
// gone, the bridge starts a Host and resumes the session.
func TestMobileOpenResumesStopped(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	before, _ := mobileTestWrapperRun(t, target, true)
	mobileTestStopHosts(t, target)

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	if got := server.starts.Load(); got != 1 {
		t.Fatalf("the bridge started %d Hosts, want 1", got)
	}
	after := mobileTestInspect(t, target, target.name)
	if !after.Running {
		t.Errorf("session %s is not running after resume", target.name)
	}
	if after.Generation == before.Generation {
		t.Errorf("the generation did not change after the Host restart: %q", after.Generation)
	}
}

// TestMobileOpenHostMismatch covers O5: a Host started with another
// configuration keeps the socket and the bridge refuses with host_mismatch.
func TestMobileOpenHostMismatch(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	endpoint := mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	other := filepath.Join(filepath.Dir(home), "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	otherConfig := filepath.Join(other, "runtime.json")
	mobileTestWriteJSON(t, otherConfig, codexServeConfiguration(target.workspace, endpoint.URL))
	otherState := filepath.Join(other, "state")
	if err := os.MkdirAll(otherState, 0o700); err != nil {
		t.Fatal(err)
	}
	options, err := parseLaunchOptions([]string{"--config", otherConfig, "--state-directory", otherState, "--socket", target.socket, "--", target.name}, io.Discard, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	client := gateway.NewClient(target.socket)
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	start := func(o launchOptions) (*backgroundHost, error) {
		return spawnBackgroundHost(os.Args[0], []string{"-test.run=^TestLauncherServeProcess$", "--"}, o)
	}
	if err = (launcher{start: start}).ensureHost(ctx, client, options); err != nil {
		t.Fatalf("starting the other Host: %v", err)
	}
	opened, err := client.Open(ctx, host.Create, session.ID(target.name))
	if err != nil {
		t.Fatal(err)
	}

	server := mobileTestServe(t, home)
	mobileTestOpenFailure(t, server, target.state+"."+target.name, "host_mismatch", http.StatusConflict)
	if got := server.starts.Load(); got != 0 {
		t.Errorf("the bridge started %d Hosts, want 0 on a mismatch", got)
	}
	after := mobileTestInspect(t, target, target.name)
	if !after.Running || after.Generation != opened.Generation {
		t.Errorf("the other Host stopped answering: running=%v generation=%q, want running at %q", after.Running, after.Generation, opened.Generation)
	}
}

// TestMobileOpenConcurrentOnce covers O6: two opens of the same workspace start
// one Host and both answer 200.
func TestMobileOpenConcurrentOnce(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	mobileTestStopHosts(t, target)

	server := mobileTestServe(t, home)
	id := target.state + "." + target.name
	type result struct {
		status int
		body   []byte
		err    error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			status, body, err := server.do(t.Context(), id)
			results <- result{status: status, body: body, err: err}
		}()
	}
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatalf("concurrent open: %v", got.err)
		}
		if got.status != http.StatusOK {
			t.Errorf("concurrent open = %d %s, want 200", got.status, got.body)
		}
	}
	if got := server.starts.Load(); got != 1 {
		t.Errorf("the bridge started %d Hosts, want 1", got)
	}
	if view := mobileTestInspect(t, target, target.name); !view.Running {
		t.Errorf("session %s is not running after the concurrent opens", target.name)
	}
}

// TestMobileOpenAfterPCStart covers O9: the bridge connects to the Host a PC
// start left running and starts none of its own.
func TestMobileOpenAfterPCStart(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, true); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	if got := server.starts.Load(); got != 0 {
		t.Errorf("the bridge started %d Hosts, want 0 on the PC's Host", got)
	}
	if view := mobileTestInspect(t, target, target.name); !view.Running {
		t.Errorf("session %s is not running after open", target.name)
	}
}

// TestMobilePCStartAfterBridge covers O10: the PC's start connects to the Host
// the bridge started and does not start it again.
func TestMobilePCStartAfterBridge(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, true); starts != 1 {
		t.Fatalf("the first wrapper run started %d Hosts, want 1", starts)
	}
	mobileTestStopHosts(t, target)

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	if got := server.starts.Load(); got != 1 {
		t.Fatalf("the bridge started %d Hosts, want 1", got)
	}
	opened := mobileTestInspect(t, target, target.name)

	attached, starts := mobileTestWrapperRun(t, target, false)
	if starts != 0 {
		t.Errorf("the PC start started %d Hosts, want 0 against the bridge's Host", starts)
	}
	if !attached.Running {
		t.Errorf("the PC start did not attach to the running session")
	}
	if attached.Generation != opened.Generation {
		t.Errorf("the PC start changed the generation: %q, want %q", attached.Generation, opened.Generation)
	}
	if view := mobileTestInspect(t, target, target.name); !view.Running {
		t.Errorf("session %s is not running after the PC start", target.name)
	}
}

// TestMobileOpenListedSessionGone covers O12: a session the ledger lists but
// the Host cannot read is session_not_found and no session file is created.
func TestMobileOpenListedSessionGone(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	sessionPath := filepath.Join(target.dir, "sessions", target.name+".session.jsonl")
	server := mobileTestServe(t, home)
	// The ledger still lists the entry when the Host starts; the file is gone
	// by the time it opens the session.
	server.bridge.binary = func(string) (string, []string, error) {
		if err := os.Remove(sessionPath); err != nil {
			t.Errorf("removing the listed session: %v", err)
		}
		server.starts.Add(1)
		return os.Args[0], []string{"-test.run=^TestLauncherServeProcess$", "--"}, nil
	}
	mobileTestOpenFailure(t, server, target.state+"."+target.name, "session_not_found", http.StatusNotFound)
	if got := server.starts.Load(); got != 1 {
		t.Fatalf("the bridge started %d Hosts, want 1", got)
	}
	entries, err := os.ReadDir(filepath.Join(target.dir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".session.jsonl") {
			t.Errorf("the failed open created the session file %s", entry.Name())
		}
	}
}

// TestMobileOpenInstance covers O13: a session of an instance state directory
// opens with the configuration root of the same name.
func TestMobileOpenInstance(t *testing.T) {
	home := mobileTestShortHome(t)
	target := mobileTestInstanceTarget(t, home, "default", "a1")
	if !strings.HasSuffix(target.state, "-a1") {
		t.Fatalf("state directory %q carries no instance", target.state)
	}
	want := filepath.Join(home, ".config", "unreal-agent-common", "repos", target.state, "native")
	if target.configHome != want {
		t.Errorf("config root = %q, want %q", target.configHome, want)
	}
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, true); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	mobileTestStopHosts(t, target)

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	if view := mobileTestInspect(t, target, target.name); !view.Running {
		t.Errorf("session %s of the instance is not running after open", target.name)
	}
}

// TestMobileOpenRunningWithoutLauncher covers the second half of O14: without
// launcher.json a running Host is enough and the binary is never resolved.
func TestMobileOpenRunningWithoutLauncher(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	launcherPath := filepath.Join(home, ".config", "unreal-agent-common", "launcher.json")
	mobileTestNothing(t, launcherPath)

	server := mobileTestServe(t, home)
	var called bool
	server.bridge.binary = mobileTestNoBinary(&called)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	if called {
		t.Errorf("the bridge resolved the Host binary while a Host was running")
	}
	if view := mobileTestInspect(t, target, target.name); !view.Running {
		t.Errorf("session %s is not running after open", target.name)
	}
	mobileTestNothing(t, launcherPath)
}

// TestMobileCloseKeepsHost covers O15: closing the bridge leaves the Host and
// its session running.
func TestMobileCloseKeepsHost(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, true); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	mobileTestStopHosts(t, target)

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	server.server.Close()
	server.bridge.close()
	if view := mobileTestInspect(t, target, target.name); !view.Running {
		t.Errorf("session %s stopped with the bridge", target.name)
	}
}

// TestMobileOpenKeepsConfigRoot covers O16: open leaves every file below the
// configuration root unchanged.
func TestMobileOpenKeepsConfigRoot(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, true); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	mobileTestStopHosts(t, target)
	before := mobileTestConfigFiles(t, target.configHome)
	if len(before) == 0 {
		t.Fatalf("the configuration root %s is empty", target.configHome)
	}

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, target.state+"."+target.name)
	after := mobileTestConfigFiles(t, target.configHome)
	if len(before) != len(after) {
		t.Fatalf("the configuration root has %d files after open, %d before", len(after), len(before))
	}
	for i := range before {
		if before[i].path != after[i].path || before[i].mode != after[i].mode || !slices.Equal(before[i].data, after[i].data) {
			t.Errorf("configuration file %s changed by open: mode %v, %v; %d, %d bytes",
				before[i].path, before[i].mode, after[i].mode, len(before[i].data), len(after[i].data))
		}
	}
}

func TestMobileCommonKitState(t *testing.T) {
	for _, custom := range []bool{false, true} {
		xdg := ""
		if custom {
			xdg = filepath.Join(t.TempDir(), "shared state")
		}
		t.Setenv("XDG_STATE_HOME", xdg)
		home, target := mobileTestShortTarget(t, "work")
		root := xdg
		if root == "" {
			root = filepath.Join(home, ".local", "state")
		}
		shared := filepath.Join(root, "unreal-agent")
		opts, err := mobileLaunchOptions(target, home)
		if err != nil {
			t.Fatal(err)
		}
		for file, got := range map[string]string{
			"credentials":             opts.defaultCredentials,
			"subagent-model.json":     opts.subagentModel,
			"display.json":            opts.displayFile,
			"model-versions.json":     opts.modelVersions,
			"subscription-usage.json": opts.subscriptionUsage,
		} {
			if want := filepath.Join(shared, file); got != want {
				t.Errorf("%s: got %q, want %q", file, got, want)
			}
			if file != "display.json" && !slices.Contains(backgroundArguments(opts), got) {
				t.Errorf("Host did not receive %s", file)
			}
		}
		if mobileTargetDisplayFile(target) != opts.displayFile {
			t.Error("model aliases must match the PC launcher")
		}
		if custom && !strings.Contains(mobileUnitContent(home, "unreal-agent", 8787, "/bin"), mobileSystemdValue("XDG_STATE_HOME="+xdg, false)) {
			t.Error("service did not preserve shared state location")
		}
	}
}

func TestMobileCommonKitArchive(t *testing.T) {
	home, target := mobileTestShortTarget(t, "old")
	mobileTestSession(t, target.dir, "current", time.Now())
	if err := os.WriteFile(filepath.Join(target.dir, "old.session-archived"), []byte("archived\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sessions, err := mobileListSessions(t.Context(), home)
	if err != nil || len(sessions) != 1 || sessions[0].name != "current" {
		t.Fatalf("visible = %#v, err = %v", sessions, err)
	}
	if _, err := mobileFindTarget(t.Context(), home, target.state, "old"); err == nil {
		t.Fatal("archived session resolved by ID")
	}
}
