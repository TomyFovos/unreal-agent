//go:build linux

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mobileTestHome creates a temporary home with symlinks resolved.
func mobileTestHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return home
}

// mobileTestWorkspace creates a workspace under home and returns its resolved path.
func mobileTestWorkspace(t *testing.T, home, name string) string {
	t.Helper()
	workspace := filepath.Join(home, "workspaces", name)
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// mobileTestKey is the kit's root name for a workspace and instance.
func mobileTestKey(workspace, instance string) string {
	identity := mobileTestIdentity(workspace)
	key := "r-" + identity[:16]
	if instance != "default" {
		key += "-" + instance
	}
	return key
}

func mobileTestIdentity(workspace string) string {
	sum := sha256.Sum256([]byte(workspace))
	return hex.EncodeToString(sum[:])
}

// mobileTestConfigRoot creates a configured root under home.
func mobileTestConfigRoot(t *testing.T, home, key string) string {
	t.Helper()
	root := filepath.Join(home, ".config", "unreal-agent-common", "repos", key)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// mobileTestConfigFile is the path of a file in a configured root.
func mobileTestConfigFile(t *testing.T, home, key, name string) string {
	t.Helper()
	return filepath.Join(mobileTestConfigRoot(t, home, key), name)
}

// mobileTestStateDirectory creates a state directory under home.
func mobileTestStateDirectory(t *testing.T, home, key string) string {
	t.Helper()
	state := filepath.Join(home, ".local", "state", "unreal-agent-common", key)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	return state
}

// mobileTestWrite writes a kit file with the given mode.
func mobileTestWrite(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// mobileTestWriteJSON writes a kit JSON file with the launcher's private mode.
func mobileTestWriteJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestWrite(t, path, append(data, '\n'), 0o600)
}

// mobileTestRepo writes repo.json and returns the root name.
func mobileTestRepo(t *testing.T, home, workspace, instance string) string {
	t.Helper()
	key := mobileTestKey(workspace, instance)
	value := map[string]any{
		"Version":   1,
		"Workspace": workspace,
		"Identity":  mobileTestIdentity(workspace),
	}
	mobileTestWriteJSON(t, mobileTestConfigFile(t, home, key, "repo.json"), value)
	return key
}

// mobileTestSession writes an unreadable session file and sets its update time.
func mobileTestSession(t *testing.T, state, name string, when time.Time) string {
	t.Helper()
	sessions := filepath.Join(state, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessions, name+".session.jsonl")
	mobileTestWrite(t, path, []byte("SESSION_CONTENT_MUST_NOT_BE_READ"), 0)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

// mobileTestCurrentValue is the current.json body the launcher writes.
func mobileTestCurrentValue(home, workspace, instance string) map[string]any {
	return map[string]any{
		"Version":         1,
		"Workspace":       workspace,
		"Instance":        instance,
		"Profile":         "default",
		"Revision":        strings.Repeat("a", 40),
		"BinaryDirectory": filepath.Join(home, "bin"),
	}
}

// mobileTestWriteKeyJSON writes a kit JSON file under any configured root name.
func mobileTestWriteKeyJSON(t *testing.T, home, key, name string, value any) {
	t.Helper()
	mobileTestWriteJSON(t, mobileTestConfigFile(t, home, key, name), value)
}

// mobileTestBindingHome creates a home with one workspace bound by repo.json.
func mobileTestBindingHome(t *testing.T) (home, workspace, key string) {
	t.Helper()
	home = mobileTestHome(t)
	workspace = mobileTestWorkspace(t, home, "project")
	key = mobileTestRepo(t, home, workspace, "default")
	return home, workspace, key
}

// mobileTestCheckSessions fails unless got matches want in order and content.
func mobileTestCheckSessions(t *testing.T, got, want []mobileSession) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("sessions = %#v, want %#v", got, want)
	}
	for index := range want {
		gotSession, wantSession := got[index], want[index]
		if gotSession.name != wantSession.name || gotSession.workspace != wantSession.workspace ||
			gotSession.state != wantSession.state || gotSession.instance != wantSession.instance ||
			gotSession.current != wantSession.current {
			t.Errorf("session %d = %#v, want %#v", index, gotSession, wantSession)
		}
		if !gotSession.updatedAt.Equal(wantSession.updatedAt) {
			t.Errorf("session %d updatedAt = %v, want %v", index, gotSession.updatedAt, wantSession.updatedAt)
		}
	}
}

// L1: one workspace with several sessions is listed newest first.
func TestMobileLedgerL1OrdersSessionsByUpdateTime(t *testing.T) {
	home, workspace, key := mobileTestBindingHome(t)
	state := mobileTestStateDirectory(t, home, key)
	old := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	middle := time.Date(2026, 11, 15, 4, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 11, 15, 5, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "old", old)
	mobileTestSession(t, state, "middle", middle)
	mobileTestSession(t, state, "recent", recent)

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "recent", workspace: workspace, state: key, instance: "default", current: true, updatedAt: recent},
		{name: "middle", workspace: workspace, state: key, instance: "default", current: true, updatedAt: middle},
		{name: "old", workspace: workspace, state: key, instance: "default", current: true, updatedAt: old},
	})
}

// L2: child- sessions stay hidden even when they are the newest.
func TestMobileLedgerL2HidesChildSessions(t *testing.T) {
	home, workspace, key := mobileTestBindingHome(t)
	state := mobileTestStateDirectory(t, home, key)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "parent", when)
	mobileTestSession(t, state, "child-fresh", when.Add(time.Hour))
	mobileTestSession(t, state, "child-", when.Add(2*time.Hour))

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "parent", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
	})
}

// L3: names with characters other than letters, digits and dashes stay hidden.
func TestMobileLedgerL3HidesUnsafeSessionNames(t *testing.T) {
	home, workspace, key := mobileTestBindingHome(t)
	state := mobileTestStateDirectory(t, home, key)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "plain-123", when)
	mobileTestSession(t, state, "Mixed-123", when.Add(time.Hour))
	mobileTestSession(t, state, "with_underscore", when.Add(2*time.Hour))
	mobileTestSession(t, state, "with.dot", when.Add(3*time.Hour))

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "Mixed-123", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when.Add(time.Hour)},
		{name: "plain-123", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
	})
}

// L4: redirected and non-regular session entries stay hidden.
func TestMobileLedgerL4HidesSymlinksAndDirectories(t *testing.T) {
	home, workspace, key := mobileTestBindingHome(t)
	state := mobileTestStateDirectory(t, home, key)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "real", when)
	sessions := filepath.Join(state, "sessions")
	target := filepath.Join(home, "outside.jsonl")
	mobileTestWrite(t, target, []byte("OUTSIDE"), 0o600)
	if err := os.Symlink(target, filepath.Join(sessions, "linked.session.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(sessions, "folder.session.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "real", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
	})
}

// L5: sessions are listed from their names and times, not their contents.
func TestMobileLedgerL5ListsUnreadableSessions(t *testing.T) {
	home, workspace, key := mobileTestBindingHome(t)
	state := mobileTestStateDirectory(t, home, key)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "unreadable-one", when)
	mobileTestSession(t, state, "unreadable-two", when.Add(time.Hour))

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "unreadable-two", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when.Add(time.Hour)},
		{name: "unreadable-one", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
	})
}

// L6: the current instance outranks a newer copy in the default root.
func TestMobileLedgerL6KeepsCurrentInstance(t *testing.T) {
	home, workspace, key := mobileTestBindingHome(t)
	mobileTestWriteKeyJSON(t, home, key, "current.json", mobileTestCurrentValue(home, workspace, "work"))
	base := mobileTestStateDirectory(t, home, key)
	instanceKey := mobileTestKey(workspace, "work")
	instance := mobileTestStateDirectory(t, home, instanceKey)
	newer := time.Date(2026, 11, 15, 4, 0, 0, 0, time.UTC)
	older := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, base, "shared", newer)
	mobileTestSession(t, instance, "shared", older)

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "shared", workspace: workspace, state: instanceKey, instance: "work", current: true, updatedAt: older},
	})
}

// L7: between two non-current instances, the newest copy stays.
func TestMobileLedgerL7KeepsNewestInstance(t *testing.T) {
	home, workspace, _ := mobileTestBindingHome(t)
	older := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 11, 15, 4, 0, 0, 0, time.UTC)
	firstKey := mobileTestKey(workspace, "one")
	secondKey := mobileTestKey(workspace, "two")
	first := mobileTestStateDirectory(t, home, firstKey)
	second := mobileTestStateDirectory(t, home, secondKey)
	mobileTestSession(t, first, "shared", older)
	mobileTestSession(t, second, "shared", newer)

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "shared", workspace: workspace, state: secondKey, instance: "two", current: false, updatedAt: newer},
	})
}

// L8: a tie without a current instance keeps the smaller state directory name.
func TestMobileLedgerL8BreaksTiesByStateName(t *testing.T) {
	home, workspace, _ := mobileTestBindingHome(t)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	firstKey := mobileTestKey(workspace, "a")
	secondKey := mobileTestKey(workspace, "b")
	first := mobileTestStateDirectory(t, home, firstKey)
	second := mobileTestStateDirectory(t, home, secondKey)
	mobileTestSession(t, first, "shared", when)
	mobileTestSession(t, second, "shared", when)

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "shared", workspace: workspace, state: firstKey, instance: "a", current: false, updatedAt: when},
	})

	// os.ReadDir returns names in order, so only an input that breaks that
	// order checks the rule itself. The larger name comes first.
	tied := mobileUniqueSessions([]mobileSession{
		{name: "shared", workspace: workspace, state: secondKey, instance: "b", current: false, updatedAt: when},
		{name: "shared", workspace: workspace, state: firstKey, instance: "a", current: false, updatedAt: when},
	})
	mobileTestCheckSessions(t, tied, []mobileSession{
		{name: "shared", workspace: workspace, state: firstKey, instance: "a", current: false, updatedAt: when},
	})
}

// L9: an instance without its own configured root uses the base binding.
func TestMobileLedgerL9BindsUnconfiguredInstanceToBase(t *testing.T) {
	home, workspace, _ := mobileTestBindingHome(t)
	instanceKey := mobileTestKey(workspace, "solo")
	state := mobileTestStateDirectory(t, home, instanceKey)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "shared", when)

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "shared", workspace: workspace, state: instanceKey, instance: "solo", current: false, updatedAt: when},
	})
}

// L10: an instance with its own configured root uses that root, not the base.
func TestMobileLedgerL10PrefersInstanceConfigRoot(t *testing.T) {
	home, workspace, _ := mobileTestBindingHome(t)
	instanceWorkspace := mobileTestWorkspace(t, home, "second")
	instanceKey := mobileTestKey(workspace, "work")
	mobileTestWriteKeyJSON(t, home, instanceKey, "current.json", mobileTestCurrentValue(home, instanceWorkspace, "work"))
	state := mobileTestStateDirectory(t, home, instanceKey)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "shared", when)

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "shared", workspace: instanceWorkspace, state: instanceKey, instance: "work", current: false, updatedAt: when},
	})
}

// L11: a state directory without a matching configured root stays hidden.
func TestMobileLedgerL11DropsUnconfiguredStateDirectories(t *testing.T) {
	home, workspace, key := mobileTestBindingHome(t)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	state := mobileTestStateDirectory(t, home, key)
	mobileTestSession(t, state, "visible", when)
	orphanWorkspace := mobileTestWorkspace(t, home, "orphan")
	orphan := mobileTestStateDirectory(t, home, mobileTestKey(orphanWorkspace, "default"))
	mobileTestSession(t, orphan, "hidden", when.Add(time.Hour))

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "visible", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
	})
}

// L12: an unusable current.json falls back to repo.json.
func TestMobileLedgerL12FallsBackToRepoBinding(t *testing.T) {
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)

	t.Run("group readable", func(t *testing.T) {
		home, workspace, key := mobileTestBindingHome(t)
		state := mobileTestStateDirectory(t, home, key)
		mobileTestSession(t, state, "shared", when)
		decoy := mobileTestWorkspace(t, home, "decoy")
		current := mobileTestConfigFile(t, home, key, "current.json")
		mobileTestWriteJSON(t, current, mobileTestCurrentValue(home, decoy, "default"))
		if err := os.Chmod(current, 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := mobileListSessions(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		mobileTestCheckSessions(t, got, []mobileSession{
			{name: "shared", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
		})
	})

	t.Run("broken JSON", func(t *testing.T) {
		home, workspace, key := mobileTestBindingHome(t)
		state := mobileTestStateDirectory(t, home, key)
		mobileTestSession(t, state, "shared", when)
		mobileTestWrite(t, mobileTestConfigFile(t, home, key, "current.json"), []byte("{not json\n"), 0o600)
		got, err := mobileListSessions(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		mobileTestCheckSessions(t, got, []mobileSession{
			{name: "shared", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
		})
	})

	t.Run("duplicate key", func(t *testing.T) {
		home, workspace, key := mobileTestBindingHome(t)
		state := mobileTestStateDirectory(t, home, key)
		mobileTestSession(t, state, "shared", when)
		decoy := mobileTestWorkspace(t, home, "decoy")
		body := []byte(`{"Version":1,"Workspace":"` + workspace + `","Workspace":"` + decoy +
			`","Identity":"` + mobileTestIdentity(workspace) + `"}`)
		mobileTestWrite(t, mobileTestConfigFile(t, home, key, "current.json"), append(body, '\n'), 0o600)
		got, err := mobileListSessions(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		mobileTestCheckSessions(t, got, []mobileSession{
			{name: "shared", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
		})
	})
}

// L13: a relative Workspace is never used, and without an absolute one the
// workspace is not listed at all.
func TestMobileLedgerL13RejectsRelativeWorkspace(t *testing.T) {
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)

	t.Run("relative current", func(t *testing.T) {
		home, workspace, key := mobileTestBindingHome(t)
		state := mobileTestStateDirectory(t, home, key)
		mobileTestSession(t, state, "shared", when)
		mobileTestWriteKeyJSON(t, home, key, "current.json", mobileTestCurrentValue(home, "relative/decoy", "default"))
		got, err := mobileListSessions(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		mobileTestCheckSessions(t, got, []mobileSession{
			{name: "shared", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
		})
	})

	t.Run("relative current and repo", func(t *testing.T) {
		home := mobileTestHome(t)
		workspace := mobileTestWorkspace(t, home, "project")
		key := mobileTestKey(workspace, "default")
		state := mobileTestStateDirectory(t, home, key)
		mobileTestSession(t, state, "hidden", when)
		mobileTestWriteKeyJSON(t, home, key, "repo.json", map[string]any{
			"Version":   1,
			"Workspace": "relative/decoy",
			"Identity":  mobileTestIdentity(workspace),
		})
		mobileTestWriteKeyJSON(t, home, key, "current.json", mobileTestCurrentValue(home, "relative/decoy", "default"))
		got, err := mobileListSessions(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("sessions = %#v, want none", got)
		}
	})
}

// L14: files that break the ownership rules are not read, so repo.json is used.
func TestMobileLedgerL14RejectsUnsafeConfigFiles(t *testing.T) {
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)

	t.Run("symlink", func(t *testing.T) {
		home, workspace, key := mobileTestBindingHome(t)
		state := mobileTestStateDirectory(t, home, key)
		mobileTestSession(t, state, "shared", when)
		decoy := mobileTestWorkspace(t, home, "decoy")
		target := filepath.Join(home, "current-target.json")
		mobileTestWriteJSON(t, target, mobileTestCurrentValue(home, decoy, "default"))
		if err := os.Symlink(target, mobileTestConfigFile(t, home, key, "current.json")); err != nil {
			t.Fatal(err)
		}
		got, err := mobileListSessions(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		mobileTestCheckSessions(t, got, []mobileSession{
			{name: "shared", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
		})
	})

	t.Run("hard link", func(t *testing.T) {
		home, workspace, key := mobileTestBindingHome(t)
		state := mobileTestStateDirectory(t, home, key)
		mobileTestSession(t, state, "shared", when)
		decoy := mobileTestWorkspace(t, home, "decoy")
		target := filepath.Join(home, "current-target.json")
		mobileTestWriteJSON(t, target, mobileTestCurrentValue(home, decoy, "default"))
		if err := os.Link(target, mobileTestConfigFile(t, home, key, "current.json")); err != nil {
			t.Fatal(err)
		}
		got, err := mobileListSessions(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		mobileTestCheckSessions(t, got, []mobileSession{
			{name: "shared", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
		})
	})

	t.Run("over 1 MiB", func(t *testing.T) {
		home, workspace, key := mobileTestBindingHome(t)
		state := mobileTestStateDirectory(t, home, key)
		mobileTestSession(t, state, "shared", when)
		decoy := mobileTestWorkspace(t, home, "decoy")
		value := mobileTestCurrentValue(home, decoy, "default")
		value["Padding"] = strings.Repeat("a", 1<<20)
		mobileTestWriteJSON(t, mobileTestConfigFile(t, home, key, "current.json"), value)
		got, err := mobileListSessions(t.Context(), home)
		if err != nil {
			t.Fatal(err)
		}
		mobileTestCheckSessions(t, got, []mobileSession{
			{name: "shared", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
		})
	})
}

// L15: listing a state directory does not create its sessions directory.
func TestMobileLedgerL15DoesNotCreateSessionsDirectory(t *testing.T) {
	home, _, key := mobileTestBindingHome(t)
	state := mobileTestStateDirectory(t, home, key)

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("sessions = %#v, want none", got)
	}
	if _, err := os.Stat(filepath.Join(state, "sessions")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("sessions directory stat = %v, want %v", err, fs.ErrNotExist)
	}
}

// L16: a home without any kit reads as an empty list, not an error.
func TestMobileLedgerL16ReturnsEmptyListWithoutKit(t *testing.T) {
	home := mobileTestHome(t)

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("sessions = %#v, want none", got)
	}
	if bindings := mobileDiscoverWorkspaces(home); len(bindings) != 0 {
		t.Errorf("bindings = %#v, want none", bindings)
	}
}

// L17: state directories whose names are not the launcher's shape stay hidden.
func TestMobileLedgerL17DropsMalformedStateDirectories(t *testing.T) {
	home, workspace, key := mobileTestBindingHome(t)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	state := mobileTestStateDirectory(t, home, key)
	mobileTestSession(t, state, "visible", when)

	other := mobileTestWorkspace(t, home, "other")
	configured := func(root string) string {
		mobileTestWriteKeyJSON(t, home, root, "repo.json", map[string]any{
			"Version":   1,
			"Workspace": other,
			"Identity":  mobileTestIdentity(other),
		})
		return root
	}
	malformed := []string{
		configured("r-0123456789abcde"),
		key + "-",
		key + "-bad.name",
		key + "-" + strings.Repeat("x", 33),
		"x-not-a-root",
	}
	for _, name := range malformed {
		hidden := mobileTestStateDirectory(t, home, name)
		mobileTestSession(t, hidden, "hidden", when.Add(time.Hour))
	}

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "visible", workspace: workspace, state: key, instance: "default", current: true, updatedAt: when},
	})
}

// L18: an old-style instance name such as p-deadbeef is listed as an instance.
func TestMobileLedgerL18UsesLegacyInstanceName(t *testing.T) {
	home := mobileTestHome(t)
	workspace := mobileTestWorkspace(t, home, "legacy")
	key := mobileTestRepo(t, home, workspace, "p-deadbeef")
	state := mobileTestStateDirectory(t, home, key)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "history", when)

	got, err := mobileListSessions(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "history", workspace: workspace, state: key, instance: "p-deadbeef", current: false, updatedAt: when},
	})
}
