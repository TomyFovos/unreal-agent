package tui

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// This is a terminal-local page. It never changes the live subscription cursor,
// canonical state, or the Context Engine's provider-facing history selection.
type transcriptPage struct {
	Entries      []Entry
	First, Last  sessionstore.Sequence
	Older, Newer bool
}

func readHistory(ctx context.Context, r Reader, id session.ID, after, through sessionstore.Sequence, visit func(host.HistoryItem) bool) error {
	return readHistoryPages(ctx, r, id, after, through, visit, nil)
}

func readHistoryPages(ctx context.Context, r Reader, id session.ID, after, through sessionstore.Sequence, visit func(host.HistoryItem) bool, page func(host.View)) error {
	for after < through {
		if err := ctx.Err(); err != nil {
			return err
		}
		v, err := r.Inspect(ctx, id, after, 128)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("canonical history unavailable; reconnect and retry")
		}
		progress := false
		for _, item := range v.History.Items {
			if item.Sequence <= after {
				continue
			}
			if item.Sequence > through {
				if after < through {
					return errors.New("canonical history incomplete; reconnect and retry")
				}
				break
			}
			if item.Sequence != after+1 {
				return errors.New("canonical history incomplete; reconnect and retry")
			}
			after = item.Sequence
			progress = true
			if !visit(item) {
				return nil
			}
		}
		if page != nil && progress {
			page(v)
		}
		if after == through {
			return nil
		}
		if !progress || !v.History.More {
			return errors.New("canonical history incomplete; reconnect and retry")
		}
	}
	return nil
}

// Legacy readers retain a bounded transcript page through forward Inspect.
// Production terminals extend the live projection with LoadOlder instead.
func loadTranscriptPage(ctx context.Context, r Reader, id session.ID, boundary, through sessionstore.Sequence, older bool) (*transcriptPage, error) {
	p := &transcriptPage{}
	after, end := boundary, through
	if older {
		after, end = 0, boundary-1
	}
	var scopes llm.ToolScopes
	err := readHistory(ctx, r, id, after, end, func(item host.HistoryItem) bool {
		entries := projectEntries(item, &scopes)
		update := item.Data
		if status, ok := update.(sessionstore.ToolCallStatus); ok {
			updateReceipts(p.Entries, status, item.RecordedAt)
		}
		if len(entries) == 0 {
			p.Last = item.Sequence
			return true
		}
		if older {
			p.Last = item.Sequence
			p.Entries = appendEntries(p.Entries, entries...)
			p.Entries, _ = boundEntries(p.Entries, 256)
			return true
		}
		candidate := appendEntries(append([]Entry(nil), p.Entries...), entries...)
		bounded, dropped := boundEntries(candidate, 256)
		if dropped && len(p.Entries) > 0 {
			return false
		}
		p.Entries = bounded
		p.Last = item.Sequence
		return len(p.Entries) < 256
	})
	if err != nil {
		return nil, err
	}
	if len(p.Entries) == 0 {
		if !older {
			p.Last = through
			return p, nil
		}
		return nil, errors.New("no earlier/later transcript messages")
	}
	p.First = p.Entries[0].Sequence
	p.Older, p.Newer = p.First > 1, p.Last < through
	return p, nil
}

// 128 canonical items typically include several events per exchange: a few
// screenfuls of messages, while keeping large-session attach work independent
// of the total history. The same window is fetched for each upward request.
const historyPageItems = 128

type BackwardReader interface {
	InspectBefore(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error)
}

func (m *Model) seedTail(v host.View) error {
	m.mu.Lock()
	if m.state.Generation != "" {
		m.mu.Unlock()
		return nil
	}
	s := &m.state
	s.LazyHistory = true
	s.TailBackground = v.History.Background
	if len(v.History.Items) > 0 {
		s.HistoryFirst = v.History.Items[0].Sequence
		s.After = s.HistoryFirst - 1
	}
	m.historyPages = append(m.historyPages, pageStart(v.History, s.HistoryFirst))
	s.OlderDropped = v.History.Older
	s.HistoryWorkPrefix = v.History.WorkPrefix
	m.analysisFull = !v.History.Older
	m.mu.Unlock()
	if err := m.apply(v); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if h := v.HistoryState; h != nil {
		s.Selection, s.PendingSelection = h.Selection, h.PendingSelection
		s.Workspace = fileWorkspace(h.Configuration)
		s.TurnID, s.LatestKind, s.LatestAt = h.TurnID, h.LatestKind, h.LatestAt
		s.LastUserAt = h.LastUserAt
		s.Attention = append([]string(nil), h.Attention...)
		s.WaitingForModel, s.MainInterrupted, s.TailBackground = h.WaitingForModel, h.MainInterrupted, h.Background
		s.SubscriptionUsage.Merge(h.SubscriptionUsage)
		s.CacheLatest, s.CacheTotal = viewer.Usage{}, viewer.Usage{}
		if h.UsageResponses > 0 {
			viewer.AddUsage(&s.CacheLatest, h.CacheLatest)
			viewer.AddUsage(&s.CacheTotal, h.CacheTotal)
			s.CacheTotal.Responses = h.UsageResponses
			s.CacheTotal.Partial = h.UsagePartial
		}
		s.Replies, s.LastGeneration = h.Replies, nil
		m.speedNext, m.speedCount = 0, 0
		for _, stats := range h.Generations {
			m.recordGeneration(stats)
			copy := stats
			s.LastGeneration = &copy
		}
	}
	return nil
}

// historyPageStart keeps the metadata needed to restore a page boundary,
// without keeping another copy of the page or its projected entries.
type historyPageStart struct {
	first  sessionstore.Sequence
	prefix *host.HistoryWork
	older  bool
}

func pageStart(page host.HistoryPage, first sessionstore.Sequence) historyPageStart {
	return historyPageStart{first: first, prefix: page.WorkPrefix, older: page.Older}
}

func (m *Model) HistoryEpoch() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.historyEpoch
}

// ReturnToLatest drops predecessors of the attach tail except for pages that
// still contribute to the latest viewport. It neither reads from the Host nor
// changes the live history cursor. Zero means that only the tail is needed.
func (m *Model) ReturnToLatest(visibleFrom sessionstore.Sequence) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.historyEpoch++ // Also invalidate in-flight legacy (non-lazy) history reads.
	pages := m.historyPages
	if len(pages) < 2 {
		return
	}
	keep := 0
	if visibleFrom != 0 {
		for keep+1 < len(pages) && pages[keep].first > visibleFrom {
			keep++
		}
	}
	if keep == len(pages)-1 {
		return
	}
	s, page := &m.state, pages[keep]
	from := sort.Search(len(s.Entries), func(i int) bool { return s.Entries[i].Sequence >= page.first })
	// A subslice would keep the discarded entries and their receipt backing.
	s.Entries = slices.Clone(s.Entries[from:])
	m.historySpace = nil
	m.historyPages = slices.Clone(pages[:keep+1])
	s.HistoryFirst, s.OlderDropped = page.first, page.older
	s.HistoryWorkPrefix = page.prefix
	m.releaseHistoryOperations()
	s.Version++
	m.measureRoot()
}

// Retain operation checkpoints for remaining receipts and unfinished work.
// Backward reads restore the latest checkpoint and historical receipt when
// the corresponding older page is requested again.
func (m *Model) releaseHistoryOperations() {
	s := &m.state
	if len(s.Operations) == 0 {
		return
	}
	retained := make(map[operation.ID]struct{}, len(m.unfinishedOperations))
	for _, e := range s.Entries {
		for _, call := range e.Calls {
			for _, id := range call.Operations {
				retained[id] = struct{}{}
			}
		}
	}
	var ops []operation.Operation
	positions := make(map[operation.ID]operationPosition, len(retained))
	reasons := make(map[operation.ID]string)
	for _, op := range s.Operations {
		pos := m.operationPositions[op.ID]
		if _, referenced := retained[op.ID]; !referenced && terminalStatus(op.Status) && pos.historyReference < s.HistoryFirst {
			continue
		}
		pos.index = len(ops)
		positions[op.ID] = pos
		if reason, ok := s.operationReasons[op.ID]; ok {
			reasons[op.ID] = reason
		}
		ops = append(ops, op)
	}
	s.Operations, m.operationPositions, s.operationReasons = ops, positions, reasons
}

// Keep spare space before the live slice when paging backwards. Growing it
// geometrically lets Home publish each page immediately without copying the
// entire suffix on every request. Forward appends and End invalidate the
// spare slice if they move the backing array. Caller holds m.mu.
func (m *Model) prependHistory(entries []Entry, first sessionstore.Sequence) {
	if len(entries) == 0 {
		return
	}
	tail := m.state.Entries
	if len(m.historySpace) < len(entries) {
		n := len(entries) + len(tail)
		spare := int(min(sessionstore.Sequence(n), first-1))
		// Leave space for incoming messages while looking at older history.
		buf := make([]Entry, spare+n, spare+n+historyPageItems)
		copy(buf[spare+len(entries):], tail)
		m.historySpace = buf[:spare+len(entries)]
	}
	offset := len(m.historySpace) - len(entries)
	m.state.Entries = m.historySpace[offset : len(m.historySpace)+len(tail)]
	copy(m.state.Entries, entries)
	m.historySpace = m.historySpace[:offset]
}

// LoadOlder only extends the terminal projection; the live After/Revision and
// analysis accumulator remain owned by the forward synchronization path.
func (m *Model) LoadOlder(ctx context.Context, r BackwardReader) error {
	return m.loadOlder(ctx, r, m.HistoryEpoch())
}

// An epoch belongs to the whole Home/PgUp action, not to one request. End can
// invalidate it while a backward read is in flight, without waiting for I/O.
func (m *Model) loadOlder(ctx context.Context, r BackwardReader, epoch uint64) error {
	m.olderMu.Lock()
	defer m.olderMu.Unlock()
	m.mu.Lock()
	if epoch != m.historyEpoch {
		m.mu.Unlock()
		return context.Canceled
	}
	first, id, generation := m.state.HistoryFirst, m.state.ID, m.state.Generation
	older := m.state.OlderDropped
	m.mu.Unlock()
	if !older {
		return nil
	}
	const unavailable = "古い履歴を取得できませんでした。再接続してください"
	if first <= 1 {
		return errors.New(unavailable)
	}
	v, err := r.InspectBefore(ctx, id, first, historyPageItems)
	m.mu.Lock()
	defer m.mu.Unlock()
	if epoch != m.historyEpoch {
		return context.Canceled
	}
	if err != nil {
		return err
	}
	if m.state.Generation != generation || m.state.HistoryFirst != first {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Home repeats while Older is set. A stalled reader must not cause an
	// unbounded loop or replace the current boundary with an incomplete page.
	if len(v.History.Items) == 0 || v.History.Items[0].Sequence == 0 || v.History.Items[0].Sequence >= first ||
		v.Session.Session.ID != "" && v.Session.Session.ID != id || v.Generation != "" && v.Generation != generation {
		return errors.New(unavailable)
	}
	earliest := v.History.Items[0].Sequence
	entries := make([]Entry, 0, len(v.History.Items))
	for _, item := range v.History.Items {
		if item.Sequence >= first {
			continue
		}
		if status, ok := item.Data.(sessionstore.ToolCallStatus); ok {
			updateReceipts(entries, status, item.RecordedAt)
		}
		entries = appendEntries(entries, projectEntries(item, &m.toolScopes)...)
	}
	applyHistoryReceipts(entries, v.HistoryReceipts)
	if v.Generation == generation {
		m.mergeOperations(v.Revision, v.Operations, nil)
		m.markHistoryOperations(v.History.Items, 0, first)
	}
	m.prependHistory(entries, earliest)
	// Projection already used all known scopes. Only newly discovered links
	// (including live appends) can change receipts on previously read pages.
	if rev := m.toolScopes.Revision(); rev != m.historyScopeRevision {
		m.state.Entries = updateToolScopes(m.state.Entries, &m.toolScopes)
		m.historyScopeRevision = rev
	}
	m.state.HistoryFirst = earliest
	m.historyPages = append(m.historyPages, pageStart(v.History, earliest))
	m.state.HistoryWorkPrefix = v.History.WorkPrefix
	m.state.OlderDropped = v.History.Older
	m.state.Version++
	m.measureRoot()
	return nil
}

// EnsureAnalysis reconstructs full statistics on demand, then catches up any
// concurrent appends before installing the accumulator under the model lock.
func (m *Model) EnsureAnalysis(ctx context.Context, r Reader) error {
	m.mu.Lock()
	full, id := m.analysisFull, m.state.ID
	m.mu.Unlock()
	if full {
		return nil
	}
	accumulator := analysis.New(id)
	checkpoints := analysis.New(id)
	type observedOperation struct {
		generation string
		revision   uint64
		terminal   bool
	}
	observed := make(map[operation.ID]observedOperation)
	var after sessionstore.Sequence
	for {
		m.mu.Lock()
		through := m.state.After
		m.mu.Unlock()
		if err := readHistoryPages(ctx, r, id, after, through, func(item host.HistoryItem) bool {
			accumulator.Apply(item)
			after = item.Sequence
			if item.Kind == sessionstore.ItemFork {
				checkpoints = analysis.New(id)
				clear(observed)
			}
			return true
		}, func(v host.View) {
			for _, op := range v.Operations {
				terminal := terminalStatus(op.Status)
				if old, ok := observed[op.ID]; ok && old.generation == v.Generation && (v.Revision < old.revision || old.terminal && !terminal) {
					continue
				}
				checkpoints.ObserveOperation(op)
				observed[op.ID] = observedOperation{v.Generation, v.Revision, terminal}
			}
		}); err != nil {
			return err
		}
		m.mu.Lock()
		if m.analysisFull {
			m.mu.Unlock()
			return nil
		}
		if m.state.After == after {
			accumulator.Created(m.createdAt)
			accumulator.ObserveOperationsFrom(checkpoints, nil)
			if m.operationAnalysis != nil {
				accumulator.ObserveOperationsFrom(m.operationAnalysis, func(id operation.ID) bool {
					pos, present := m.operationPositions[id]
					if !present {
						return false
					}
					page, known := observed[id]
					if !known {
						return true
					}
					if pos.priorGeneration || page.generation != m.state.Generation {
						return !pos.priorGeneration
					}
					liveTerminal := terminalStatus(m.state.Operations[pos.index].Status)
					if liveTerminal != page.terminal {
						return liveTerminal
					}
					return pos.revision >= page.revision
				})
				m.operationAnalysis = nil
			}
			m.analysis, m.analysisFull = accumulator, true
			m.state.Version++
			m.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
	}
}

func (live analysisLive) readExport(ctx context.Context, read func(context.Context, time.Time, []viewer.Row) (analysis.TreeData, error), now time.Time, rows []viewer.Row, observations llm.SubscriptionObservations) (analysis.Report, error) {
	data, err := read(ctx, now, rows)
	if err != nil {
		return analysis.Report{}, err
	}
	// Keep the same observation precedence as the screen without mutating the
	// live footer from an export job.
	live.subscription.Merge(data.Subscription)
	r := data.Report
	live.apply(&r, observations)
	return r, nil
}

func applyHistoryReceipts(entries []Entry, receipts []host.HistoryReceipt) {
	for _, receipt := range receipts {
		updateReceipts(entries, receipt.Status, receipt.At)
		for i := range entries {
			for j := range entries[i].Calls {
				call := &entries[i].Calls[j]
				if call.CallID == receipt.Status.CallID && !receipt.StartedAt.IsZero() && (call.StartedAt.IsZero() || receipt.StartedAt.Before(call.StartedAt)) {
					call.StartedAt = receipt.StartedAt
				}
			}
		}
	}
}
