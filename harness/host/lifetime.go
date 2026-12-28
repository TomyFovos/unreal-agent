package host

import (
	"context"
	"io/fs"
	"log/slog"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent/reporting"
)

// ObserveSession retains the Session projection for one attachment. Unlike
// the generation's event stream, this read-only lease survives stop and resume
// until the viewer detaches. It never opens an executor or acquires its writer.
func (h *Host) ObserveSession(ctx context.Context, id session.ID) (func(), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	s := h.attached(id)
	if s == nil {
		return nil, fs.ErrNotExist
	}
	if h.closed {
		return nil, ErrStopped
	}
	if h.stopped[id] == s {
		s.mu.Lock()
		_, err := s.loadStopped(ctx)
		if err == nil {
			s.evicted, s.descendantEnded = false, false
		}
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		delete(h.stopped, id)
		h.sessions[id] = s
		h.trackSessionMemory(s, true)
	}
	h.observers[id]++
	release := sync.OnceFunc(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.observers[id]--; h.observers[id] == 0 {
			delete(h.observers, id)
			if current := h.sessions[id]; current != nil {
				h.releaseLocked(current)
			}
		}
	})
	stop := context.AfterFunc(ctx, release)
	return func() { stop(); release() }, nil
}

func (h *Host) release(s *Session) {
	select {
	case <-s.done:
	default:
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releaseLocked(s)
}

// Caller holds h.mu. Stop and both kinds of observers use the same lock order,
// and a late detach can never evict a replacement generation.
func (h *Host) releaseLocked(s *Session) {
	select {
	case <-s.done:
	default:
		return
	}
	if h.sessions[s.ID] != s {
		s.mu.Lock()
		if s.eventObservers == 0 && s.stoppedSize != 0 && !s.evicted {
			s.evictStopped()
		}
		s.mu.Unlock()
		return
	}
	switch s.lifecycle {
	case "child": // Preserve the existing child stdio lifecycle.
		s.mu.Lock()
		s.endDescendantUsage()
		s.mu.Unlock()
	case "interactive":
		if h.observers[s.ID] != 0 {
			return
		}
		s.mu.Lock()
		if s.eventObservers != 0 || s.stoppedSize == 0 {
			s.mu.Unlock()
			return
		}
		s.evictStopped()
		s.mu.Unlock()
		h.stopped[s.ID] = s
	default:
		return
	}
	delete(h.sessions, s.ID)
	h.trackSessionMemory(s, false)
}

// Caller holds s.mu. Keep run identity and small display/control metadata, not
// any canonical bodies, operation payloads, or write/coordinator indexes.
func (s *Session) evictStopped() {
	s.endDescendantUsage()
	s.runtime = Runtime{}
	s.stoppedWork = s.operationWork()
	s.evicted = true
	s.clearStoppedHistory()
	s.store.ReleaseWriteHead(s.ID)
}

func (s *Session) clearStoppedHistory() {
	s.setStoppedHistory(nil)
	s.items = nil
	s.lastItem = 0
	s.historyLoaded = false
	s.turnContinuation = ""
	s.firstConfiguration = 0
	s.selectionRequests = nil
	s.responsePositions = nil
	s.latestOwnedResponse = ""
	s.conversation = conversationProjection{}
	s.previousRecordTail = previousTail{}
	s.stopInputs = nil
	s.childReviews = nil
	s.operations = nil
	s.terminalOperations = nil
	s.remoteOperations = nil
	s.remoteLog.recent = nil
	s.submissions = nil
	s.historyState = HistoryState{}
	s.questions = nil
	s.historyBackground = nil
	s.historyCopy = historyCopyIndex{}
	s.historyReceipts = nil
	s.historyWorkBefore = nil
	s.historyWorkCurrent = nil
	s.historyWorkTurns = nil
	s.historyWorkReports = nil
	s.historyToolScopes = llm.ToolScopes{}
	s.childReports = reporting.AnalysisIndex{}
	s.childArchive = childArchiveProjection{}
	s.parentReply = parentReplyProjection{}
	s.archivedChildren = nil
	s.instructions, s.boundInstructions = nil, nil
	s.finish, s.rework = nil, 0
	s.descendantChanges.reset()
	s.memoryStates, s.memoryStateBytes = 0, 0
}

func (s *Session) operationWork() (work Workload) {
	for _, op := range s.operations {
		if !terminal(op.Status) {
			if unfinishedChild(op) {
				work.Children++
			} else {
				work.Operations++
			}
		}
	}
	return work
}

func nothingToUnload() {}

// Caller holds s.mu until unload; a one-off read does not make the projection
// resident. The committed byte offset also fences independent Operation
// checkpoints, which have no history item sequence on their own.
func (s *Session) loadStopped(ctx context.Context) (unload func(), err error) {
	if !s.evicted || s.historyLoaded {
		return nothingToUnload, nil
	}
	items, operations, prefix, err := s.store.ReadStoppedHistory(ctx, s.snapshot, s.stoppedSize)
	if err != nil {
		return nil, err
	}
	opRevision, epoch, active, pending := s.operationRevision, s.progressEpoch, s.selection, s.pendingSelection
	remoteRevision := s.remoteLog.revision
	s.setStoppedHistory(prefix)
	s.restoreItems(items)
	for _, op := range operations {
		s.setOperation(op)
	}
	s.remoteLog.revision = remoteRevision
	s.operationRevision, s.progressEpoch, s.selection, s.pendingSelection = opRevision, epoch, active, pending
	s.usageWait = nil
	return s.clearStoppedHistory, nil
}

// Stopped Session commands may append explicitly, but only while the prior
// generation's committed boundary still matches and the writer lease is held.
func (s *Session) verifyStoppedWrite(ctx context.Context) error {
	unchanged, err := s.store.SameCommittedRecord(ctx, s.snapshot, s.stoppedSize)
	if err != nil {
		return err
	}
	if !unchanged {
		return ErrConflict
	}
	return nil
}

func (s *Session) finishStoppedWrite(ctx context.Context) {
	if size, err := s.store.CommittedRecordSize(ctx, s.ID); err == nil {
		s.stoppedSize = size
		if !s.evicted {
			s.captureStoppedHistory(context.WithoutCancel(ctx))
		}
	}
	if s.evicted {
		s.store.ReleaseWriteHead(s.ID)
	}
}

// Capture before releasing the writer lease. This prefix is only retained
// while the stopped generation's read projection is still attached.
func (s *Session) captureStoppedHistory(ctx context.Context) {
	prefix, err := s.store.OpenHistoryPrefix(ctx, s.ID)
	if err != nil {
		slog.DebugContext(ctx, "open stopped history prefix", "session", s.ID, "error", err)
	}
	s.setStoppedHistory(prefix)
}
