//go:build linux

package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"golang.org/x/sys/unix"
)

// The kit's locations are fixed; the wrapper ignores XDG variables as well.
const (
	mobileLedgerNamespace = "unreal-agent-common"
	mobileLedgerFileLimit = 1 << 20
)

// State directories carry the launcher's r-<16 hex>[-<instance>] names.
var mobileLedgerStatePattern = regexp.MustCompile(`^r-[0-9a-f]{16}(-[A-Za-z0-9][A-Za-z0-9_-]{0,31})?$`)

// mobileLedgerBasePattern is the configured root name of a default instance.
var mobileLedgerBasePattern = regexp.MustCompile(`^r-[0-9a-f]{16}$`)

// mobileBinding is one configured workspace root.
type mobileBinding struct {
	workspace string
	instance  string
}

// mobileSession is one session found in a state directory.
type mobileSession struct {
	name      string
	workspace string
	state     string
	instance  string
	current   bool
	updatedAt time.Time
}

// mobileSessionView is one session in the GET /sessions response.
type mobileSessionView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Workspace string `json:"workspace"`
	Instance  string `json:"instance"`
	UpdatedAt string `json:"updatedAt"`
}

// mobileLedgerGroup collapses the copies of one session kept by several instances.
type mobileLedgerGroup struct {
	workspace string
	name      string
}

// mobileReadOwned reads a kit file only when it satisfies the ownership rules.
func mobileReadOwned(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	var info unix.Stat_t
	if err = unix.Fstat(fd, &info); err != nil {
		unix.Close(fd)
		return nil, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG || info.Uid != uint32(os.Geteuid()) || info.Nlink != 1 ||
		info.Mode&0o077 != 0 || info.Size > mobileLedgerFileLimit {
		unix.Close(fd)
		return nil, fmt.Errorf("unsafe kit file %s; a current-user regular file without group or other permissions is required", path)
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, mobileLedgerFileLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > mobileLedgerFileLimit {
		return nil, fmt.Errorf("kit file %s exceeded its size bound", path)
	}
	return data, nil
}

// mobileBindingAt reads the first readable binding file of one configured root.
func mobileBindingAt(root string) (mobileBinding, bool) {
	for _, name := range []string{"current.json", "repo.json"} {
		data, err := mobileReadOwned(filepath.Join(root, name))
		if err != nil {
			continue
		}
		var value map[string]any
		if err = json.Unmarshal(data, &value); err != nil {
			continue
		}
		workspace, ok := value["Workspace"].(string)
		if !ok || !filepath.IsAbs(workspace) {
			continue
		}
		binding := mobileBinding{workspace: mobileResolvedPath(workspace), instance: "default"}
		if raw, present := value["Instance"]; present {
			instance, ok := raw.(string)
			if !ok {
				continue
			}
			binding.instance = instance
		}
		return binding, true
	}
	return mobileBinding{}, false
}

// mobileResolvedPath follows symlinks, keeping a cleaned path when the target is gone.
func mobileResolvedPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// mobileDiscoverWorkspaces maps configured root names to workspace bindings.
func mobileDiscoverWorkspaces(home string) map[string]mobileBinding {
	bindings := make(map[string]mobileBinding)
	repos := filepath.Join(home, ".config", mobileLedgerNamespace, "repos")
	entries, err := os.ReadDir(repos)
	if err != nil {
		return bindings
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "r-") {
			continue
		}
		if binding, ok := mobileBindingAt(filepath.Join(repos, entry.Name())); ok {
			bindings[entry.Name()] = binding
		}
	}
	return bindings
}

// mobileMatchingKey picks the longest configured root naming this state directory.
func mobileMatchingKey(name string, keys []string) (string, bool) {
	for _, key := range keys {
		if name == key || strings.HasPrefix(name, key+"-") {
			return key, true
		}
	}
	return "", false
}

// mobileBaseKey is the r-<16 hex> part of a configured root, or the whole name.
func mobileBaseKey(key string) string {
	const baseLength = 2 + 16
	if len(key) < baseLength {
		return key
	}
	base := key[:baseLength]
	if len(key) > baseLength && key[baseLength] != '-' {
		return key
	}
	if !mobileLedgerBasePattern.MatchString(base) {
		return key
	}
	return base
}

// mobileDiscoverSessions lists the sessions of every matching state directory.
func mobileDiscoverSessions(ctx context.Context, home string, bindings map[string]mobileBinding) []mobileSession {
	sessions := make([]mobileSession, 0)
	root := filepath.Join(home, ".local", "state", mobileLedgerNamespace)
	entries, err := os.ReadDir(root)
	if err != nil {
		return sessions
	}
	// Longer prefixes distinguish explicit instances from their default binding.
	keys := make([]string, 0, len(bindings))
	for key := range bindings {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(left, right string) int {
		if len(left) != len(right) {
			return len(right) - len(left)
		}
		return strings.Compare(left, right)
	})
	for _, entry := range entries {
		state := entry.Name()
		if !strings.HasPrefix(state, "r-") || !mobileLedgerStatePattern.MatchString(state) {
			continue
		}
		key, ok := mobileMatchingKey(state, keys)
		if !ok {
			continue
		}
		binding := bindings[key]
		base := mobileBaseKey(key)
		current := binding.instance
		if value, present := bindings[base]; present {
			current = value.instance
		}
		instance := "default"
		if state != base {
			instance = state[len(base)+1:]
		}
		directory := filepath.Join(root, state, "sessions")
		// The store creates its directory, so an existing one is required first.
		if info, statErr := os.Stat(directory); statErr != nil || !info.IsDir() {
			continue
		}
		store, err := localfile.New(directory)
		if err != nil {
			continue
		}
		infos, err := store.ListSessions(ctx)
		if err != nil {
			continue
		}
		for _, info := range infos {
			name := string(info.ID)
			if strings.HasPrefix(name, "child-") {
				continue
			}
			// Respect the common Kit archive marker for both listing and opening by ID.
			marker := filepath.Join(root, state, name+".session-archived")
			if archived, err := os.Stat(marker); err == nil && archived.Mode().IsRegular() {
				continue
			}
			sessions = append(sessions, mobileSession{
				name: name, workspace: binding.workspace, state: state,
				instance: instance, current: instance == current,
				updatedAt: info.LastUpdatedAt,
			})
		}
	}
	return sessions
}

// mobileUniqueSessions removes duplicate names and orders the result.
func mobileUniqueSessions(sessions []mobileSession) []mobileSession {
	ordered := slices.Clone(sessions)
	slices.SortFunc(ordered, func(left, right mobileSession) int {
		if order := right.updatedAt.Compare(left.updatedAt); order != 0 {
			return order
		}
		return strings.Compare(left.state, right.state)
	})
	// A workspace can retain the same name in an older instance. Its current
	// instance wins; otherwise the most recently updated copy does.
	unique := make(map[mobileLedgerGroup]mobileSession, len(ordered))
	for _, item := range ordered {
		group := mobileLedgerGroup{workspace: item.workspace, name: item.name}
		previous, seen := unique[group]
		if !seen || item.current && !previous.current {
			unique[group] = item
		}
	}
	result := make([]mobileSession, 0, len(unique))
	for _, item := range unique {
		result = append(result, item)
	}
	slices.SortFunc(result, func(left, right mobileSession) int {
		if order := right.updatedAt.Compare(left.updatedAt); order != 0 {
			return order
		}
		if order := strings.Compare(left.workspace, right.workspace); order != 0 {
			return order
		}
		return strings.Compare(left.name, right.name)
	})
	return result
}

// mobileListSessions builds the session list for one request.
func mobileListSessions(ctx context.Context, home string) ([]mobileSession, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	sessions := mobileUniqueSessions(mobileDiscoverSessions(ctx, home, mobileDiscoverWorkspaces(home)))
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return sessions, nil
}

// mobileSessionID joins a state directory name and a session name.
func mobileSessionID(state, name string) string {
	return state + "." + name
}
