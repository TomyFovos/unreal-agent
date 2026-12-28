package host

import (
	"context"
	"fmt"

	"github.com/unreallabsai/unreal-agent/harness/operation"
)

// Keep only recent IDs, never Operation payloads. Readers have independent
// cursors. Missing any part of the journal just costs a fresh snapshot.
const remoteWindow = 128

type remoteOperationLog struct {
	revision uint64
	recent   *[remoteWindow]operation.ID
	base     uint64 // last revision before the retained IDs
}

func (l *remoteOperationLog) reset() {
	l.revision++
	l.recent = nil
}

func (l *remoteOperationLog) mark(id operation.ID) {
	if l.recent != nil {
		l.recent[l.revision%remoteWindow] = id
		if l.revision-l.base == remoteWindow {
			l.base++
		}
	}
	l.revision++
}

// SyncRemoteOperations visits the latest state of each changed RemoteJob.
// Pass zero initially and on generation change. reset precedes a full scan.
// Both callbacks run under Session.mu and must not call back into the Session
// or retain Operation data. Discard partial results on error.
func (s *Session) SyncRemoteOperations(after uint64, reset func(), visit func(operation.Operation)) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Zero is reserved for readers without an index, including when the
	// first observation precedes any remote work.
	if s.remoteLog.revision == 0 {
		s.remoteLog.revision = 1
	}
	revision := s.remoteLog.revision
	if after == revision {
		return revision, nil
	}
	unload, err := s.loadStopped(context.Background())
	if err != nil {
		return 0, err
	}
	defer unload()
	history := sessionHistory{Session: s}
	defer history.close()
	read := func(id operation.ID) error {
		op, ok, err := history.operationAt(context.Background(), id)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("missing remote operation %q", id)
		}
		visit(op)
		return nil
	}
	ids := s.remoteLog.recent
	if ids == nil || after < s.remoteLog.base || after > revision {
		reset()
		for id := range s.remoteOperations {
			if err := read(id); err != nil {
				return 0, err
			}
		}
		if ids == nil && !s.evicted {
			s.remoteLog.recent = new([remoteWindow]operation.ID)
			s.remoteLog.base = revision
		}
	} else {
		seen := make(map[operation.ID]bool)
		for i := revision; i > after; i-- {
			id := ids[(i-1)%remoteWindow]
			if !seen[id] {
				if err := read(id); err != nil {
					return 0, err
				}
				seen[id] = true
			}
		}
	}
	return revision, nil
}
