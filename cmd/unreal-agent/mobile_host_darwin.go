//go:build darwin

package main

import (
	"context"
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

// mobileTarget is one session the bridge may open, with the folder's paths
// (4.2, 4.3).
type mobileTarget struct {
	state         string // folder ID r-<16 hex>
	name          string // session name
	workspace     string // the folder the session was found in
	config        string // the folder's runtime.json
	dir           string // the folder's state directory
	shared        string // the default state directory the login is shared from
	defaultFolder bool   // the default folder, which starts as a plain start does
	socket        string // the Host's socket, from parseLaunchOptions
	displayFile   string // the display names file, from parseLaunchOptions
}

// mobileSessionNamePattern is the shape a session name may carry in an ID (4.1).
var mobileSessionNamePattern = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// mobileParseID splits an ID into the folder ID and the session name (4.1);
// the shape is checked, nothing else is read.
func mobileParseID(id string) (string, string, error) {
	dot := strings.LastIndex(id, ".")
	if dot < 0 {
		return "", "", mobileFail("invalid_id", fmt.Errorf("session ID %q has no folder ID", id))
	}
	state, name := id[:dot], id[dot+1:]
	if !mobileLedgerStatePattern.MatchString(state) {
		return "", "", mobileFail("invalid_id", fmt.Errorf("session ID %q names no folder", id))
	}
	if !mobileSessionNamePattern.MatchString(name) || strings.HasPrefix(name, folderChildPrefix) {
		return "", "", mobileFail("invalid_id", fmt.Errorf("session ID %q names no session", id))
	}
	return state, name, nil
}

// mobileFindTarget matches both names against the known folders (4.2) and
// computes the folder's paths (4.3).
func mobileFindTarget(ctx context.Context, getenv func(string) string, state, name string) (mobileTarget, error) {
	known := mobileFolders(getenv)
	// The default folder comes first, so it keeps a name its own overlay also
	// carries, as the listing does.
	for _, entry := range known {
		if folderID(entry.Folder) != state || !mobileFolderHasSession(ctx, entry, name) {
			continue
		}
		target := mobileTarget{
			state:         state,
			name:          name,
			workspace:     entry.Folder,
			config:        entry.Config,
			dir:           entry.State,
			shared:        known[0].State,
			defaultFolder: entry.Folder == known[0].Folder,
		}
		// The socket is the Host's own choice, so the bridge finds the Host the
		// TUI would have started in the same environment (5.2, 5.3).
		options, err := mobileLaunchOptions(target, getenv)
		if err != nil {
			return mobileTarget{}, err
		}
		target.socket = options.socket
		target.displayFile = options.displayFile
		return target, nil
	}
	return mobileTarget{}, mobileFail("session_not_found", fmt.Errorf("session %s is not in a known folder", mobileSessionID(state, name)))
}

// mobileLaunchOptions builds the Host's options from the target (5.2).
func mobileLaunchOptions(target mobileTarget, getenv func(string) string) (launchOptions, error) {
	o, err := parseLaunchOptions(mobileFolderArguments(target), io.Discard, getenv)
	if err != nil {
		return launchOptions{}, mobileFail("host_failed", err)
	}
	return o, nil
}

// mobileFolderArguments is the launcher argument list folders.go's openFolder
// passes for the folder (5.2): the default folder starts exactly as a plain
// unreal start does, and another folder names its own configuration and state
// and shares the default state for the login and the subagent-model defaults.
func mobileFolderArguments(target mobileTarget) []string {
	if target.defaultFolder {
		return []string{target.name}
	}
	return []string{"--config", target.config, "--state-directory", target.dir, "--shared-state-directory", target.shared, target.name}
}

// mobileHostCommand builds the Host's command without starting it (5.4).
func mobileHostCommand(binary string, prefix []string, o launchOptions, workspace string) *exec.Cmd {
	args := append(append([]string(nil), prefix...), backgroundArguments(o)...)
	cmd := exec.Command(binary, args...)
	// The same executable serves both names; a background invocation always
	// enters the low-level serve implementation, as in launcher_unix.go.
	cmd.Args[0] = "unreal-agent"
	cmd.Env = backgroundEnvironment()
	cmd.Dir = workspace
	return cmd
}

// mobileSpawnHost starts the Host in the background, the copy of
// spawnBackgroundHost of 5.4.
func mobileSpawnHost(binary string, prefix []string, o launchOptions, workspace string) (*backgroundHost, error) {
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
	cmd := mobileHostCommand(binary, prefix, o, workspace)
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
	o, err := mobileLaunchOptions(target, b.getenv)
	if err != nil {
		return nil, err
	}
	client := b.client(o.socket)
	start := func(options launchOptions) (*backgroundHost, error) {
		// The binary is resolved only when a Host is really started (5.3).
		binary, prefix, err := b.binary(b.home)
		if err != nil {
			return nil, err
		}
		return mobileSpawnHost(binary, prefix, options, target.workspace)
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

func mobileDefaultHostBinary(string) (string, []string, error) {
	exe, err := os.Executable()
	return exe, nil, err
}

func (b *mobileBridge) listSessions(ctx context.Context) ([]mobileSession, error) {
	return mobileListSessions(ctx, b.getenv)
}

func (b *mobileBridge) findTarget(ctx context.Context, state, name string) (mobileTarget, error) {
	return mobileFindTarget(ctx, b.getenv, state, name)
}

// mobileTargetDisplayFile is the display names file a view reads: the
// launch options' file when the target carries one, and the shared or folder
// state's file for a target that came without one.
func mobileTargetDisplayFile(target mobileTarget) string {
	switch {
	case target.displayFile != "":
		return target.displayFile
	case target.shared != "":
		return filepath.Join(target.shared, "display.json")
	case target.dir != "":
		return filepath.Join(target.dir, "display.json")
	}
	return ""
}

func (n *mobileNotifier) targetSocket(ctx context.Context, entry mobileSession) (string, bool) {
	target, err := mobileFindTarget(ctx, n.bridge.getenv, entry.state, entry.name)
	if err != nil {
		return "", false
	}
	return target.socket, true
}
