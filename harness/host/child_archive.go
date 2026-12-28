package host

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/subagent/reporting"
)

type archivePlan = identity.Plan

func childArchivePlan(op operation.Operation) (archivePlan, bool) {
	return identity.OperationPlan(op)
}

// Parent messages carry a canonical kind, never a prose heuristic. A decision
// message remains unanswered until a reply is committed in that child. Approval
// requests are tracked by the start handle's canonical Approvals instead.
// Replay uses the first durable answer intent and the child's receipt, so an old
// receipt cannot answer a later question merely by appearing later on disk.
type childArchiveProjection struct {
	attempts  map[operation.ID]childAttempt
	seen      map[operation.ID]bool
	pending   map[operation.ID][]operation.ID
	starts    map[operation.ID]archiveStart
	approvals map[operation.ID]archivePlan
	receipts  map[operation.ID]*answerReceipts // only while waiting on a child log
}

type childAttempt struct {
	id     operation.ID
	rework uint64
}

// ChildAttempt maps the stable handle to its latest command, never mutating
// the original start or an earlier receipt. Restore can replay out of order.
func (s *Session) ChildAttempt(handle operation.ID) (operation.ID, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unload, err := s.loadStopped(context.Background())
	if err != nil {
		return handle, 0
	}
	defer unload()
	if a, ok := s.childArchive.attempts[handle]; ok {
		return a.id, a.rework
	}
	return handle, 0
}

type archiveStart struct {
	plan      archivePlan
	status    operation.Status
	approvals []string
}

func (a *childArchiveProjection) observeItem(item sessionstore.Item) {
	answer := func(op operation.Operation) {
		if op.Type != operation.TypeRemoteJob || a.seen[op.ID] {
			return
		}
		if a.seen == nil {
			a.seen = make(map[operation.ID]bool)
		}
		a.seen[op.ID] = true
		p, ok := childArchivePlan(op)
		if ok && p.Action == "send" {
			if _, waiting := a.pending[p.Handle]; waiting {
				a.pending[p.Handle] = append(a.pending[p.Handle], op.ID)
			}
		}
	}
	switch value := item.Data.(type) {
	case inbox.Input:
		if peer, err := value.DecodePeerMessage(); err == nil && peer.Kind == "message" && !strings.HasPrefix(string(value.ID), "approval:") && peer.Sender == string(identity.ChildID(session.ID(peer.Target), operation.ID(peer.Handle))) {
			if a.pending == nil {
				a.pending = make(map[operation.ID][]operation.ID)
			}
			a.pending[operation.ID(peer.Handle)] = nil
			delete(a.receipts, operation.ID(peer.Handle))
		}
		if op, err := sessionstore.DecodeOperationIntent(value); err == nil {
			answer(op)
		}
	case sessionstore.ToolCallStatus:
		for _, op := range value.Operations {
			answer(op)
		}
	case sessionstore.Fork:
		*a = childArchiveProjection{}
	}
}

func (a *childArchiveProjection) observeOperation(op operation.Operation) {
	delete(a.approvals, op.ID)
	if op.Type != operation.TypeRemoteJob {
		return
	}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return
	}
	p, ok := identity.DecodePlan(state.Plan)
	if !ok {
		return
	}
	switch p.Action {
	case "start", "continue":
		id := op.ID
		if p.Action == "continue" {
			id = p.Handle
		}
		if prior := a.attempts[id]; prior.rework > p.Rework {
			return
		}
		if p.Action == "continue" {
			if a.attempts == nil {
				a.attempts = make(map[operation.ID]childAttempt)
			}
			a.attempts[id] = childAttempt{op.ID, p.Rework}
		}
		delete(a.starts, id)
		if !terminal(op.Status) {
			delete(a.receipts, id)
			return
		}
		var handle struct{ Approvals []struct{ ID string } }
		if len(state.Handle) > 0 && json.Unmarshal(state.Handle, &handle) != nil {
			return
		}
		start := archiveStart{plan: p, status: op.Status}
		for _, approval := range handle.Approvals {
			start.approvals = append(start.approvals, approval.ID)
		}
		if a.starts == nil {
			a.starts = make(map[operation.ID]archiveStart)
		}
		a.starts[id] = start
	case "approve":
		if op.Status == operation.StatusCompleted {
			if a.approvals == nil {
				a.approvals = make(map[operation.ID]archivePlan)
			}
			a.approvals[op.ID] = p
		}
	}
}

// Only the archive worker advances a cursor. Its final pass runs after the
// worker has drained. File replacement resets the cursor and receipt set.
type answerReceipts struct {
	cursor localfile.ChildViewCursor
	ids    map[inbox.ID]bool
}

func (r *answerReceipts) refresh(ctx context.Context, store *localfile.Store, child, parent session.ID, id operation.ID) error {
	return store.ReadChildView(ctx, child, &r.cursor, func(session.Session) {
		r.ids = nil
	}, func(item sessionstore.Item) {
		in, ok := item.Data.(inbox.Input)
		if !ok || in.Kind != inbox.InputPeer || !strings.HasPrefix(string(in.ID), "send:") {
			return
		}
		peer, err := in.DecodePeerMessage()
		if err != nil || peer.Kind != "message" || peer.Sender != string(parent) || peer.Target != string(child) || peer.Handle != string(id) {
			return
		}
		if r.ids == nil {
			r.ids = make(map[inbox.ID]bool)
		}
		r.ids[in.ID] = true
	}, func(operation.Operation) {})
}

// While reading a child's log, let the coordinator advance. Neither a new
// question nor a new attempt can be settled using a stale parent projection.
// Revisit the entire plan on change, even if a map was replaced during replay.
func (s *Session) checkArchiveReceipt(read func() error) (stale bool, err error) {
	seq, revision := s.lastItem, s.operationRevision
	s.mu.Unlock()
	err = read()
	s.mu.Lock()
	return seq != s.lastItem || revision != s.operationRevision, err
}

// A live parent releases its mutex for the receipt read, then checks whether
// the settlement plan went stale. A stopped parent holds sole writer ownership.
type archiveReceiptCheck func(read func() error) (stale bool, err error)

// Caller holds the parent's writer ownership. Retry on a stale decision or
// when an eligible child's executor has not drained yet.
func (a *childArchiveProjection) archiveSettledChildren(
	ctx context.Context, store *localfile.Store, parent session.ID, reports *reporting.AnalysisIndex,
	archived map[operation.ID]bool, check archiveReceiptCheck,
) (retry bool, settled []session.ID, result error) {
	for id, start := range a.starts {
		p := start.plan
		receipt := id
		if latest, ok := a.attempts[id]; ok {
			receipt = latest.id
		}
		if archived[id] || !reports.Has(receipt) || p.ParentID != parent {
			continue
		}
		child := identity.ChildID(parent, id)
		if p.ChildID != "" && p.ChildID != child {
			continue
		}
		if entry, err := store.ArchiveIndex(child); err == nil && !entry.Pending {
			if p.Action == "continue" && entry.Rework < p.Rework {
				if err := store.UpdateArchivedChild(ctx, entry, start.status, p.Rework); errors.Is(err, localfile.ErrWriterOwned) {
					retry = true
					continue
				} else if err != nil {
					result = errors.Join(result, err)
					continue
				}
				settled = append(settled, child)
			}
			archived[id] = true
			delete(a.receipts, id)
			continue
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			result = errors.Join(result, err)
			continue
		}
		if len(start.approvals) > 0 {
			unanswered := make(map[string]bool, len(start.approvals))
			for _, approval := range start.approvals {
				unanswered[approval] = true
			}
			for _, p := range a.approvals {
				if p.ParentID == parent && p.Handle == id {
					delete(unanswered, p.Request)
				}
			}
			if len(unanswered) > 0 {
				continue
			}
		}
		if answers, waiting := a.pending[id]; waiting {
			if len(answers) == 0 {
				continue
			}
			if a.receipts == nil {
				a.receipts = make(map[operation.ID]*answerReceipts)
			}
			r := a.receipts[id]
			if r == nil {
				r = &answerReceipts{}
				a.receipts[id] = r
			}
			read := func() error { return r.refresh(ctx, store, child, parent, id) }
			var err error
			if check == nil {
				err = read() // stopped parent, exclusively owned by maintenance
			} else {
				var stale bool
				if stale, err = check(read); stale {
					return true, settled, result
				}
			}
			if err != nil {
				result = errors.Join(result, err)
				continue
			}
			delivered := false
			for _, answer := range answers {
				if r.ids[inbox.ID("send:"+string(answer))] {
					delivered = true
					break
				}
			}
			if !delivered {
				continue
			}
		}
		moved, err := store.ArchiveChild(ctx, localfile.ArchiveEntry{ChildID: child, ParentID: parent, OperationID: id, Status: start.status, Rework: p.Rework})
		if errors.Is(err, fs.ErrNotExist) {
			continue // A rejected/failed start can have no child record.
		}
		result = errors.Join(result, err)
		if moved {
			settled = append(settled, child)
			archived[id] = true
			delete(a.receipts, id)
		} else if err == nil {
			retry = true
		}
	}
	return retry, settled, result
}

func (s *Session) wakeChildArchive() {
	select {
	case s.archiveWake <- struct{}{}:
	default:
	}
}

func (s *Session) archiveChildren(ctx context.Context) bool {
	s.mu.Lock()
	if s.archivedChildren == nil {
		s.archivedChildren = make(map[operation.ID]bool)
	}
	retry, settled, err := s.childArchive.archiveSettledChildren(ctx, s.store, s.ID, &s.childReports, s.archivedChildren, s.checkArchiveReceipt)
	s.mu.Unlock()
	// Compression must not hold the parent Session mutex. Finish a committed
	// move even if shutdown cancels the archive loop just after settlement.
	err = errors.Join(err, compressSettled(context.WithoutCancel(ctx), s.store, settled))
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "archive settled children", "session", s.ID, "error", err)
	}
	return retry
}

// Coalesce canonical changes. Retry lease release and stale receipt checks
// without waiting for another change or restart.
func (s *Session) archiveLoop(ctx context.Context) {
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.archiveWake:
		case <-retry:
		}
		retry = nil
		if s.archiveChildren(ctx) {
			retry = time.After(time.Second)
		}
	}
}

func archiveStoppedChildren(ctx context.Context, store *localfile.Store, parent session.ID) error {
	_, err := archiveStoppedParent(ctx, store, parent)
	return err
}

func archiveStoppedParent(ctx context.Context, store *localfile.Store, parent session.ID) (bool, error) {
	_, items, operations, err := store.ReadSnapshot(ctx, parent)
	if err != nil {
		return false, err
	}
	var reports reporting.AnalysisIndex
	var archive childArchiveProjection
	for _, item := range items {
		reports.ObserveItem(item)
		archive.observeItem(item)
	}
	for _, op := range operations {
		reports.ObserveOperation(op)
		archive.observeOperation(op)
	}
	retry, settled, err := archive.archiveSettledChildren(ctx, store, parent, &reports, make(map[operation.ID]bool), nil)
	return retry, errors.Join(err, compressSettled(ctx, store, settled))
}

func compressSettled(ctx context.Context, store *localfile.Store, ids []session.ID) error {
	var result error
	for _, id := range ids {
		if err := store.CompressArchive(ctx, id); err != nil && !errors.Is(err, localfile.ErrWriterOwned) {
			result = errors.Join(result, err)
		}
	}
	return result
}

// A stopped parent has no Session loop to observe its child's lease release.
// Retry only parents with otherwise eligible children; do not scan the archive
// or resume a stopped runtime. Reacquire ownership before each canonical read.
func (h *Host) retryStoppedArchive(parent session.ID) {
	h.maintenance.start(func(ctx context.Context) {
		store, err := localfile.New(h.config.Directory)
		if err != nil {
			slog.WarnContext(ctx, "open stopped child archive", "session", parent, "error", err)
			return
		}
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			lease, err := store.AcquireWriter(parent)
			if errors.Is(err, localfile.ErrWriterOwned) {
				continue
			}
			if err != nil {
				slog.WarnContext(ctx, "own stopped child archive", "session", parent, "error", err)
				return
			}
			retry, err := archiveStoppedParent(ctx, store, parent)
			err = errors.Join(err, lease.Close())
			if err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "archive stopped children", "session", parent, "error", err)
			}
			if !retry || err != nil {
				return
			}
		}
	})
}
