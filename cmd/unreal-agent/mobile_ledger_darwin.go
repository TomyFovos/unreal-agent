//go:build darwin

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

// State directories carry the folder ID of folders.go; a folder has no
// instance in its name (4.1).
var mobileLedgerStatePattern = regexp.MustCompile(`^r-[0-9a-f]{16}$`)

// mobileSession is one session found in one known folder.
type mobileSession struct {
	name          string
	workspace     string
	state         string // the folder ID of folders.go
	instance      string
	defaultFolder bool // the default folder's copy of the name
	updatedAt     time.Time
}

// mobileSessionView is one session in the GET /sessions response.
type mobileSessionView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Workspace string `json:"workspace"`
	Instance  string `json:"instance"`
	UpdatedAt string `json:"updatedAt"`
}

// mobileLedgerGroup collapses the copies of one session kept by two folders.
type mobileLedgerGroup struct {
	workspace string
	name      string
}

// mobileFolders is the default folder and every known folder, or none when the
// default configuration cannot be read (4.1).
func mobileFolders(getenv func(string) string) []folderEntry {
	options, err := parseLaunchOptions(nil, io.Discard, getenv)
	if err != nil {
		return nil
	}
	config, err := readServeConfiguration(options.config)
	if err != nil || config.Runtime.Workspace == "" {
		return nil
	}
	folder, err := folderFor(config.Runtime.Workspace)
	if err != nil {
		return nil
	}
	known, err := knownFolders(options, folder)
	if err != nil {
		return nil
	}
	return known
}

// mobileFolderSessions reads STATE/sessions metadata. A missing directory means
// no sessions; the bridge never creates it.
func mobileFolderSessions(ctx context.Context, entry folderEntry) []sessionstore.SessionInfo {
	directory := filepath.Join(entry.State, "sessions")
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		return nil
	}
	store, err := localfile.New(directory)
	if err != nil {
		return nil
	}
	infos, err := store.ListSessions(ctx)
	if err != nil {
		return nil
	}
	return infos
}

// mobileFolderHasSession reports whether the folder keeps NAME. A folder that
// cannot be read has none, as in the listing.
func mobileFolderHasSession(ctx context.Context, entry folderEntry, name string) bool {
	for _, info := range mobileFolderSessions(ctx, entry) {
		if string(info.ID) == name {
			return true
		}
	}
	return false
}

// mobileDiscoverSessions lists the sessions of every known folder.
func mobileDiscoverSessions(ctx context.Context, known []folderEntry) []mobileSession {
	sessions := make([]mobileSession, 0)
	for index, entry := range known {
		for _, info := range mobileFolderSessions(ctx, entry) {
			name := string(info.ID)
			if strings.HasPrefix(name, folderChildPrefix) {
				continue // a child agent is not a conversation to open
			}
			sessions = append(sessions, mobileSession{
				name:          name,
				workspace:     entry.Folder,
				state:         folderID(entry.Folder),
				instance:      "default",
				defaultFolder: index == 0,
				updatedAt:     info.LastUpdatedAt,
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
	// A folder can name the path of the default folder. Then one ID comes from
	// both and the default folder keeps it; otherwise the most recently
	// updated copy does.
	unique := make(map[mobileLedgerGroup]mobileSession, len(ordered))
	for _, item := range ordered {
		group := mobileLedgerGroup{workspace: item.workspace, name: item.name}
		previous, seen := unique[group]
		if !seen || item.defaultFolder && !previous.defaultFolder {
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

// mobileListSessions builds the session list for one request. A configuration
// or a folder that cannot be read reads as an empty list, as before (4.1, 6.1).
func mobileListSessions(ctx context.Context, getenv func(string) string) ([]mobileSession, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	sessions := mobileUniqueSessions(mobileDiscoverSessions(ctx, mobileFolders(getenv)))
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return sessions, nil
}

// mobileSessionID joins a folder ID and a session name.
func mobileSessionID(state, name string) string {
	return state + "." + name
}
