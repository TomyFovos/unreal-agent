//go:build darwin

package main

import (
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// mobileTestHome creates a temporary home with symlinks resolved. The XDG
// variables are unset, so the home alone decides where every folder lives.
func mobileTestHome(t *testing.T) string {
	t.Helper()
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(key, "")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return home
}

// mobileTestEnvironment is the environment a home is read in: HOME is the home
// itself and every XDG variable is unset, so no path leaves it (4.1).
func mobileTestEnvironment(home string) func(string) string {
	return func(key string) string {
		if key == "HOME" {
			return home
		}
		return ""
	}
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

// mobileTestDefaultConfig is the default runtime configuration of a home.
func mobileTestDefaultConfig(home string) string {
	return filepath.Join(home, ".config", "unreal-agent", "runtime.json")
}

// mobileTestDefaultState is the default state directory of a home.
func mobileTestDefaultState(home string) string {
	return filepath.Join(home, ".local", "state", "unreal-agent")
}

// mobileTestFolderConfig is the runtime configuration of a known folder
// (folders.go: <config root>/folders/<ID>/runtime.json).
func mobileTestFolderConfig(home, id string) string {
	return filepath.Join(home, ".config", "unreal-agent", "folders", id, "runtime.json")
}

// mobileTestFolderState is the state directory of a known folder
// (folders.go: <state root>/folders/<ID>).
func mobileTestFolderState(home, id string) string {
	return filepath.Join(home, ".local", "state", "unreal-agent", "folders", id)
}

// mobileTestWorkspaceConfig writes the runtime configuration that names a
// workspace, the one file folders.go reads to know a folder.
func mobileTestWorkspaceConfig(t *testing.T, path, workspace string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	mobileTestWriteJSON(t, path, map[string]any{"Runtime": map[string]any{"Version": 1, "Workspace": workspace}})
}

// mobileTestFolderHome creates the default folder of a home: the runtime
// configuration that names the workspace and the state directory it reads.
func mobileTestFolderHome(t *testing.T, home string) (workspace, state string) {
	t.Helper()
	workspace = mobileTestWorkspace(t, home, "project")
	mobileTestWorkspaceConfig(t, mobileTestDefaultConfig(home), workspace)
	return workspace, mobileTestDefaultState(home)
}

// mobileTestKnownFolder creates a folder that is not the default: its
// configuration, the folder.json folders.go reads and one session.
func mobileTestKnownFolder(t *testing.T, home, name, session string, when time.Time) folderEntry {
	t.Helper()
	workspace := mobileTestWorkspace(t, home, name)
	id := folderID(workspace)
	entry := folderEntry{
		Folder: workspace,
		Config: mobileTestFolderConfig(home, id),
		State:  mobileTestFolderState(home, id),
	}
	mobileTestWorkspaceConfig(t, entry.Config, workspace)
	if err := os.MkdirAll(entry.State, 0o700); err != nil {
		t.Fatal(err)
	}
	mobileTestWriteJSON(t, filepath.Join(entry.State, "folder.json"), map[string]any{"Version": 1, "Workspace": workspace})
	mobileTestSession(t, entry.State, session, when)
	return entry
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
			gotSession.defaultFolder != wantSession.defaultFolder {
			t.Errorf("session %d = %#v, want %#v", index, gotSession, wantSession)
		}
		if !gotSession.updatedAt.Equal(wantSession.updatedAt) {
			t.Errorf("session %d updatedAt = %v, want %v", index, gotSession.updatedAt, wantSession.updatedAt)
		}
	}
}

// L1: the default folder's sessions are listed newest first.
func TestMobileLedgerL1OrdersSessionsByUpdateTime(t *testing.T) {
	home := mobileTestHome(t)
	workspace, state := mobileTestFolderHome(t, home)
	key := folderID(workspace)
	old := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	middle := time.Date(2026, 11, 15, 4, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 11, 15, 5, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "old", old)
	mobileTestSession(t, state, "middle", middle)
	mobileTestSession(t, state, "recent", recent)

	got, err := mobileListSessions(t.Context(), mobileTestEnvironment(home))
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "recent", workspace: workspace, state: key, instance: "default", defaultFolder: true, updatedAt: recent},
		{name: "middle", workspace: workspace, state: key, instance: "default", defaultFolder: true, updatedAt: middle},
		{name: "old", workspace: workspace, state: key, instance: "default", defaultFolder: true, updatedAt: old},
	})
}

// L2: child- sessions stay hidden even when they are the newest.
func TestMobileLedgerL2HidesChildSessions(t *testing.T) {
	home := mobileTestHome(t)
	workspace, state := mobileTestFolderHome(t, home)
	key := folderID(workspace)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "parent", when)
	mobileTestSession(t, state, "child-fresh", when.Add(time.Hour))
	mobileTestSession(t, state, "child-", when.Add(2*time.Hour))

	got, err := mobileListSessions(t.Context(), mobileTestEnvironment(home))
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "parent", workspace: workspace, state: key, instance: "default", defaultFolder: true, updatedAt: when},
	})
}

// L3: names with characters other than letters, digits and dashes stay hidden.
func TestMobileLedgerL3HidesUnsafeSessionNames(t *testing.T) {
	home := mobileTestHome(t)
	workspace, state := mobileTestFolderHome(t, home)
	key := folderID(workspace)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "plain-123", when)
	mobileTestSession(t, state, "Mixed-123", when.Add(time.Hour))
	mobileTestSession(t, state, "with_underscore", when.Add(2*time.Hour))
	mobileTestSession(t, state, "with.dot", when.Add(3*time.Hour))

	got, err := mobileListSessions(t.Context(), mobileTestEnvironment(home))
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "Mixed-123", workspace: workspace, state: key, instance: "default", defaultFolder: true, updatedAt: when.Add(time.Hour)},
		{name: "plain-123", workspace: workspace, state: key, instance: "default", defaultFolder: true, updatedAt: when},
	})
}

// L4: redirected and non-regular session entries stay hidden.
func TestMobileLedgerL4HidesSymlinksAndDirectories(t *testing.T) {
	home := mobileTestHome(t)
	workspace, state := mobileTestFolderHome(t, home)
	key := folderID(workspace)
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

	got, err := mobileListSessions(t.Context(), mobileTestEnvironment(home))
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "real", workspace: workspace, state: key, instance: "default", defaultFolder: true, updatedAt: when},
	})
}

// L5: sessions are listed from their names and times, not their contents.
func TestMobileLedgerL5ListsUnreadableSessions(t *testing.T) {
	home := mobileTestHome(t)
	workspace, state := mobileTestFolderHome(t, home)
	key := folderID(workspace)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	mobileTestSession(t, state, "unreadable-one", when)
	mobileTestSession(t, state, "unreadable-two", when.Add(time.Hour))

	got, err := mobileListSessions(t.Context(), mobileTestEnvironment(home))
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "unreadable-two", workspace: workspace, state: key, instance: "default", defaultFolder: true, updatedAt: when.Add(time.Hour)},
		{name: "unreadable-one", workspace: workspace, state: key, instance: "default", defaultFolder: true, updatedAt: when},
	})
}

// TestMobileLedgerListsDefaultAndKnownFolders covers 1: the default folder and
// a folder that has a folder.json are both listed, and a child session or a
// folder without a readable folder.json is not (4.1).
func TestMobileLedgerListsDefaultAndKnownFolders(t *testing.T) {
	home := mobileTestHome(t)
	workspace, state := mobileTestFolderHome(t, home)
	later := time.Date(2026, 11, 15, 5, 0, 0, 0, time.UTC)
	earlier := later.Add(-time.Hour)
	known := mobileTestKnownFolder(t, home, "second", "work", later)
	mobileTestSession(t, state, "work", earlier)
	mobileTestSession(t, state, "child-agent", later.Add(time.Hour))
	// A directory in the folders root is not a folder until folder.json says
	// which workspace it belongs to.
	orphan := "r-0123456789abcdef"
	if err := os.MkdirAll(filepath.Dir(mobileTestFolderConfig(home, orphan)), 0o700); err != nil {
		t.Fatal(err)
	}
	mobileTestSession(t, mobileTestFolderState(home, orphan), "orphan", later.Add(2*time.Hour))

	got, err := mobileListSessions(t.Context(), mobileTestEnvironment(home))
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "work", workspace: known.Folder, state: folderID(known.Folder), instance: "default", defaultFolder: false, updatedAt: later},
		{name: "work", workspace: workspace, state: folderID(workspace), instance: "default", defaultFolder: true, updatedAt: earlier},
	})
}

// TestMobileLedgerKeepsDefaultFolderOfDuplicateID covers 2: a folder that names
// the path of the default folder publishes the same ID, and the default folder
// keeps it even when the copy is newer (4.1).
func TestMobileLedgerKeepsDefaultFolderOfDuplicateID(t *testing.T) {
	home := mobileTestHome(t)
	workspace, state := mobileTestFolderHome(t, home)
	id := folderID(workspace)
	if err := os.MkdirAll(filepath.Dir(mobileTestFolderConfig(home, id)), 0o700); err != nil {
		t.Fatal(err)
	}
	overlay := mobileTestFolderState(home, id)
	if err := os.MkdirAll(overlay, 0o700); err != nil {
		t.Fatal(err)
	}
	mobileTestWriteJSON(t, filepath.Join(overlay, "folder.json"), map[string]any{"Version": 1, "Workspace": workspace})
	earlier := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Hour)
	mobileTestSession(t, state, "work", earlier)
	mobileTestSession(t, overlay, "work", later)

	got, err := mobileListSessions(t.Context(), mobileTestEnvironment(home))
	if err != nil {
		t.Fatal(err)
	}
	mobileTestCheckSessions(t, got, []mobileSession{
		{name: "work", workspace: workspace, state: id, instance: "default", defaultFolder: true, updatedAt: earlier},
	})
	if gotID := mobileSessionID(got[0].state, got[0].name); gotID != id+".work" {
		t.Errorf("ID = %q, want %q", gotID, id+".work")
	}
}

// L15: listing a folder does not create its sessions directory.
func TestMobileLedgerL15DoesNotCreateSessionsDirectory(t *testing.T) {
	home := mobileTestHome(t)
	_, state := mobileTestFolderHome(t, home)

	got, err := mobileListSessions(t.Context(), mobileTestEnvironment(home))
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

// L16: a home without any configuration reads as an empty list, not an error.
func TestMobileLedgerL16ReturnsEmptyListWithoutKit(t *testing.T) {
	home := mobileTestHome(t)

	got, err := mobileListSessions(t.Context(), mobileTestEnvironment(home))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("sessions = %#v, want none", got)
	}
	if known := mobileFolders(mobileTestEnvironment(home)); len(known) != 0 {
		t.Errorf("folders = %#v, want none", known)
	}
}
