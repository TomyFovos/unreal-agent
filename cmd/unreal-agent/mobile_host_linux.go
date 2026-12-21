//go:build linux

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"golang.org/x/sys/unix"
)

// mobileTarget is one session the bridge may open, with the kit's paths
// (4.2, 4.3).
type mobileTarget struct {
	state      string // state directory name r-<16 hex>[-<instance>]
	name       string // session name
	workspace  string // workspace path the ledger reported
	root       string // <home>/.config/unreal-agent-common/repos/<state>
	configHome string // <root>/native, the value passed as XDG_CONFIG_HOME
	config     string // <configHome>/unreal-agent/runtime.json
	dir        string // <home>/.local/state/unreal-agent-common/<state>
	socket     string // <dir>/run/host.sock
	shared     string // shared_state_directory in the common Kit
}

// mobileSessionNamePattern is the shape a session name may carry in an ID (4.1).
var mobileSessionNamePattern = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// mobileParseID splits an ID into the state directory and session names
// (4.1); the shape is checked, nothing else is read.
func mobileParseID(id string) (string, string, error) {
	dot := strings.LastIndex(id, ".")
	if dot < 0 {
		return "", "", mobileFail("invalid_id", fmt.Errorf("session ID %q has no state directory", id))
	}
	state, name := id[:dot], id[dot+1:]
	if !mobileLedgerStatePattern.MatchString(state) {
		return "", "", mobileFail("invalid_id", fmt.Errorf("session ID %q names no state directory", id))
	}
	if !mobileSessionNamePattern.MatchString(name) || strings.HasPrefix(name, "child-") {
		return "", "", mobileFail("invalid_id", fmt.Errorf("session ID %q names no session", id))
	}
	return state, name, nil
}

// mobileFindTarget matches both names against the ledger (4.2) and computes
// the kit's paths (4.3).
func mobileFindTarget(ctx context.Context, home, state, name string) (mobileTarget, error) {
	bindings := mobileDiscoverWorkspaces(home)
	// The order before deduplication keeps every instance addressed by ID (4.2).
	for _, item := range mobileDiscoverSessions(ctx, home, bindings) {
		if item.state != state || item.name != name {
			continue
		}
		root := filepath.Join(home, ".config", mobileLedgerNamespace, "repos", state)
		configHome := filepath.Join(root, "native")
		dir := filepath.Join(home, ".local", "state", mobileLedgerNamespace, state)
		// Resolve shared settings once, like common_development.command_for.
		// Workspace state and the Host socket remain instance-specific.
		stateHome := os.Getenv("XDG_STATE_HOME")
		if !filepath.IsAbs(stateHome) {
			stateHome = filepath.Join(home, ".local", "state")
		}
		return mobileTarget{
			shared:     filepath.Join(stateHome, "unreal-agent"),
			state:      state,
			name:       name,
			workspace:  item.workspace,
			root:       root,
			configHome: configHome,
			config:     filepath.Join(configHome, "unreal-agent", "runtime.json"),
			dir:        dir,
			socket:     filepath.Join(dir, "run", "host.sock"),
		}, nil
	}
	return mobileTarget{}, mobileFail("session_not_found", fmt.Errorf("session %s is not in the ledger", mobileSessionID(state, name)))
}

// mobileLaunchOptions builds the Host's options from the target (5.2).
func mobileLaunchOptions(target mobileTarget, home string) (launchOptions, error) {
	// The bridge's own environment never reaches the option parser, so the
	// state and socket arguments alone decide those paths.
	getenv := func(key string) string {
		switch key {
		case "HOME":
			return home
		case "XDG_CONFIG_HOME":
			return target.configHome
		}
		return ""
	}
	args := []string{"--state-directory", target.dir, "--socket", target.socket, "--shared-state-directory", target.shared, "--", target.name}
	o, err := parseLaunchOptions(args, io.Discard, getenv)
	if err != nil {
		return launchOptions{}, mobileFail("host_failed", err)
	}
	return o, nil
}

// mobileHostBinary resolves the wrapper's own binary from launcher.json
// (5.3); it is read only when a Host is started.
func mobileHostBinary(home string) (string, error) {
	path := filepath.Join(home, ".config", mobileLedgerNamespace, "launcher.json")
	data, err := mobileReadOwned(path)
	if err != nil {
		return "", err
	}
	var value map[string]any
	if err = json.Unmarshal(data, &value); err != nil {
		return "", err
	}
	directory, ok := value["BinaryDirectory"].(string)
	if !ok || !filepath.IsAbs(directory) {
		return "", errors.New("launcher.json must name an absolute BinaryDirectory")
	}
	binary := filepath.Join(directory, "unreal")
	info, err := os.Stat(binary)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("launcher binary %s is not a regular file", binary)
	}
	return binary, nil
}

// mobileHostEnvironment is backgroundEnvironment without XDG_CONFIG_HOME and
// with the kit's own value (5.4).
func mobileHostEnvironment(configHome string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range backgroundEnvironment() {
		if key, _, _ := strings.Cut(entry, "="); key == "XDG_CONFIG_HOME" {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "XDG_CONFIG_HOME="+configHome)
}

// mobileHostCommand builds the Host's command without starting it (5.4).
func mobileHostCommand(binary string, prefix []string, o launchOptions, workspace, configHome string) *exec.Cmd {
	args := append(append([]string(nil), prefix...), backgroundArguments(o)...)
	cmd := exec.Command(binary, args...)
	// The same executable serves both names; a background invocation always
	// enters the low-level serve implementation, as in launcher_unix.go.
	cmd.Args[0] = "unreal-agent"
	cmd.Env = mobileHostEnvironment(configHome)
	cmd.Dir = workspace
	return cmd
}

// mobileSpawnHost starts the Host in the background, the copy of
// spawnBackgroundHost of 5.4.
func mobileSpawnHost(binary string, prefix []string, o launchOptions, workspace, configHome string) (*backgroundHost, error) {
	log, err := privateLaunchFile(filepath.Join(o.state, "host.log"), unix.O_CREAT|unix.O_WRONLY|unix.O_APPEND)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	input, err := os.Open(os.DevNull)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	cmd := mobileHostCommand(binary, prefix, o, workspace, configHome)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Deliberately independent of the request's cancellation context.
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	child := &backgroundHost{process: cmd.Process, done: done}
	go func() { child.waitErr = cmd.Wait(); close(done) }()
	return child, nil
}

// ensureHost checks the configuration, starts the Host and compares it
// (5.1, 5.5).
func (b *mobileBridge) ensureHost(ctx context.Context, target mobileTarget) (*gateway.Client, error) {
	// ensureHost would create a missing configuration and write the bridge's
	// working directory as the workspace, so the check comes first (5.1).
	if _, err := os.Lstat(target.config); errors.Is(err, fs.ErrNotExist) {
		return nil, mobileFail("config_missing", err)
	} else if err != nil {
		return nil, mobileFail("host_failed", err)
	}
	client := b.client(target.socket)
	o, err := mobileLaunchOptions(target, b.home)
	if err != nil {
		return nil, err
	}
	start := func(options launchOptions) (*backgroundHost, error) {
		// The binary is resolved only when a Host is really started (5.3).
		binary, prefix, err := b.binary(b.home)
		if err != nil {
			return nil, err
		}
		return mobileSpawnHost(binary, prefix, options, target.workspace, target.configHome)
	}
	if err = (launcher{start: start}).ensureHost(ctx, client, o); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, mobileFail("host_failed", err)
	}
	if err = checkLauncherHost(ctx, client, o); err != nil {
		// A Host with another configuration keeps running; the bridge never
		// stops or restarts it (5.5).
		if strings.Contains(err.Error(), "Host configuration does not match") {
			return nil, mobileFail("host_mismatch", err)
		}
		return nil, mobileFail("host_failed", err)
	}
	return client, nil
}

// mobileOpenSession opens a session without creating one (6.2).
func mobileOpenSession(ctx context.Context, client *gateway.Client, id session.ID) error {
	for attempt := 0; attempt < 4; attempt++ {
		view, err := client.Inspect(ctx, id, 0, 1)
		if err == nil && view.Running {
			// A session the PC's TUI holds stays untouched.
			return nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return mobileFail("open_failed", err)
		}
		if _, err = client.Open(ctx, host.Resume, id); err == nil {
			return nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			return mobileFail("session_not_found", err)
		}
		if errors.Is(err, localfile.ErrWriterOwned) {
			current, inspectErr := client.Inspect(ctx, id, 0, 1)
			if inspectErr != nil {
				return mobileFail("session_in_use", inspectErr)
			}
			if current.Running {
				return nil
			}
			continue
		}
		return mobileFail("open_failed", err)
	}
	return mobileFail("session_in_use", localfile.ErrWriterOwned)
}

func mobileDefaultHostBinary(home string) (string, []string, error) {
	binary, err := mobileHostBinary(home)
	return binary, nil, err
}

func (b *mobileBridge) listSessions(ctx context.Context) ([]mobileSession, error) {
	return mobileListSessions(ctx, b.home)
}

func (b *mobileBridge) findTarget(ctx context.Context, state, name string) (mobileTarget, error) {
	return mobileFindTarget(ctx, b.home, state, name)
}

func mobileTargetDisplayFile(target mobileTarget) string {
	if target.shared != "" {
		return filepath.Join(target.shared, "display.json")
	}
	if target.dir == "" {
		return ""
	}
	return filepath.Join(target.dir, "display.json")
}

// mobileNotifySocket is the Host's socket of one state directory, built as
// mobileFindTarget builds it.
func mobileNotifySocket(home, state string) string {
	return filepath.Join(home, ".local", "state", mobileLedgerNamespace, state, "run", "host.sock")
}

func (n *mobileNotifier) targetSocket(_ context.Context, entry mobileSession) (string, bool) {
	return mobileNotifySocket(n.bridge.home, entry.state), true
}
