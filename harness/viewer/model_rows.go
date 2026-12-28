package viewer

import (
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// rowIndex is owned by Model.mu. It contains a parent-first, clock-independent
// summary only. The full Operation lists, running clocks and activity windows
// are materialized for display, never to choose children to poll.
type rowIndex struct {
	rows     []Row
	position map[session.ID]int
	eligible []int
	changed  []int
	queued   []bool
	invalid  bool // re-evaluate conflicting edges and cycles after a mutation
}

// Update the affected branch in place. A new identity or ambiguous lineage
// requires the deterministic full traversal. Changes to the selection or clock
// don't affect this index.
func (m *Model) rowChanged(id session.ID) {
	m.version++
	idx := m.index
	if idx == nil {
		return
	}
	pos, ok := idx.position[id]
	if !ok || idx.invalid {
		m.index = nil
		return
	}
	if !idx.queued[pos] {
		idx.queued[pos] = true
		idx.changed = append(idx.changed, pos)
	}
}

func (m *Model) rowIndex() *rowIndex {
	idx := m.index
	if idx == nil {
		idx = m.buildRowIndex()
		m.index = idx
	} else if len(idx.changed) == 0 {
		return idx
	} else {
		slices.Sort(idx.changed)
		end := 0
		for _, pos := range idx.changed {
			idx.queued[pos] = false
			if pos < end {
				continue
			}
			depth := idx.rows[pos].Depth
			for end = pos; end < len(idx.rows) && (end == pos || idx.rows[end].Depth > depth); end++ {
				prev := &idx.rows[end]
				next := rowSummary(prev.ID, m.sessions[prev.ID])
				next.Depth = prev.Depth
				if prev.ParentID != "" {
					bindChild(&next, prev.ParentID, m.sessions[prev.ParentID], prev.ParentOperationID)
					if blocksDescendants(idx.rows[idx.position[prev.ParentID]]) {
						next.ParentRuntime = RuntimeStopped
					}
				}
				idx.rows[end] = next
			}
		}
		idx.changed = idx.changed[:0]
	}
	idx.eligible = idx.eligible[:0]
	for i := range idx.rows {
		r := &idx.rows[i]
		if r.ParentRuntime != RuntimeStopped && r.Finish == nil && !terminal(r.ParentOperationStatus) {
			idx.eligible = append(idx.eligible, i)
		}
	}
	return idx
}

func (m *Model) buildRowIndex() *rowIndex {
	idx := &rowIndex{}
	byID := make(map[session.ID]Row, len(m.sessions))
	for id, p := range m.sessions {
		byID[id] = rowSummary(id, p)
	}
	ids := make([]session.ID, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if m.options.DecodeChild != nil {
		for _, parent := range ids {
			p := m.sessions[parent]
			handles := make([]operation.ID, 0, len(p.children))
			for handle := range p.children {
				handles = append(handles, handle)
			}
			slices.Sort(handles)
			for _, handle := range handles {
				decoded := p.children[handle]
				child, ok, err := decoded.child, decoded.ok, decoded.err
				if err != nil {
					r := byID[parent]
					idx.invalid = true
					r.Problem = "invalid child plan: " + err.Error()
					byID[parent] = r
					continue
				}
				if !ok {
					continue
				}
				if child.ID == "" || child.ID == parent {
					r := byID[parent]
					idx.invalid = true
					r.Problem = "invalid child identity"
					byID[parent] = r
					continue
				}
				r, exists := byID[child.ID]
				if !exists {
					r = rowSummary(child.ID, nil)
				}
				if r.ParentID != "" && (r.ParentID != parent || r.ParentOperationID != handle) {
					idx.invalid = true
					r.Problem = "child has conflicting parent operations"
					byID[child.ID] = r
					continue
				}
				bindChild(&r, parent, p, handle)
				byID[child.ID] = r
			}
		}
	}
	children := map[session.ID][]session.ID{}
	for id, r := range byID {
		children[r.ParentID] = append(children[r.ParentID], id)
	}
	for p := range children {
		slices.Sort(children[p])
	}
	idx.rows = make([]Row, 0, len(byID))
	idx.position = make(map[session.ID]int, len(byID))
	idx.queued = make([]bool, len(byID))
	var walk func(session.ID, int)
	walk = func(id session.ID, depth int) {
		if _, seen := idx.position[id]; seen {
			return
		}
		idx.position[id] = len(idx.rows)
		r := byID[id]
		r.Depth = depth
		// The parent may settle before its next child snapshot is fetched.
		// A retained descendant from the stopped attempt is no longer live.
		if parent, ok := byID[r.ParentID]; ok && blocksDescendants(parent) {
			r.ParentRuntime = RuntimeStopped
			byID[id] = r
		}
		idx.rows = append(idx.rows, r)
		for _, child := range children[id] {
			walk(child, depth+1)
		}
	}
	for _, id := range children[""] {
		walk(id, 0)
	}
	if len(idx.rows) < len(byID) {
		idx.invalid = true
		var remaining []session.ID
		for id, r := range byID {
			if _, seen := idx.position[id]; !seen {
				r.Problem = "cyclic parent lineage"
				byID[id] = r
				remaining = append(remaining, id)
			}
		}
		slices.Sort(remaining)
		for _, id := range remaining {
			walk(id, 0)
		}
	}
	return idx
}

// Changes to status, continuation and label do not reorder the tree.
func sameRowLink(a, b decodedChild) bool {
	return a.err == nil && b.err == nil && a.ok == b.ok && (!a.ok || a.child.ID == b.child.ID)
}

func blocksDescendants(parent Row) bool {
	return !parent.NeedsResync && (terminal(parent.ParentOperationStatus) || parent.ParentRuntime == RuntimeStopped || parent.End != nil || parent.Launch != "")
}

func bindChild(r *Row, parent session.ID, p *projection, handle operation.ID) {
	child := p.children[handle].child
	r.ParentID = parent
	r.ParentRuntime = p.runtime
	r.ParentOperationID = handle
	r.ParentOperationStatus = p.childStatus(handle, p.operations[handle].Status)
	r.Label = child.Label
	r.PurposeID, r.Layer = child.PurposeID, child.Layer
	r.PurposeMaxActive, r.PurposeMaxPerParent = child.PurposeMaxActive, child.PurposeMaxPerParent
	r.ParentApprovalPending = child.ParentApprovalPending
	r.Launch = child.Launch
	// The parent's attempt can advance while the child still has its
	// previous Finish in the display cache (including a retired display).
	// Expose a fresh launch using only parent evidence until the matching
	// peer input is committed. Do not mutate the saved child projection.
	if attempt, ok := p.attempts[handle]; ok {
		r.ParentAttemptID, r.Launch = attempt.id, attempt.launch
		r.ParentApprovalPending = attempt.approval
		if r.ObservedRework < attempt.rework {
			if !terminal(r.ParentOperationStatus) && r.Launch == "" {
				r.Launch = Launching
			}
			r.Finish, r.End, r.Runtime = nil, nil, RuntimeUnknown
			r.Activity, r.ActivityIsModel, r.ModelPhase = "", false, ""
			r.Elapsed, r.Operations, r.RecentActivity = Duration{}, nil, nil
			r.UsageWaitUntil, r.LastActivityAt = time.Time{}, time.Time{}
			r.OutputTPSKnown, r.OutputTPS, r.LastUsage, r.LastContext = false, 0, Usage{}, CallContext{}
		}
	}
	if terminal(r.ParentOperationStatus) || r.ParentOperationStatus == operation.StatusCanceling || r.Finish != nil || r.End != nil || r.Launch == Launching && (!r.LastActivityAt.IsZero() || r.ModelPhase != "" || !r.UsageWaitUntil.IsZero()) {
		r.Launch = ""
	}
	if terminal(r.ParentOperationStatus) || p.runtime == RuntimeStopped || r.Finish != nil || r.End != nil {
		r.ParentApprovalPending = false
	}
	if terminal(r.ParentOperationStatus) || p.runtime == RuntimeStopped {
		r.ModelPhase = ""
	}
	if r.Selection == nil && child.Selection != nil {
		copy := *child.Selection
		copy.Binding = ""
		r.Selection = &copy
	}
	// Job 4, section 5: the parent Session's own canonical
	// history recorded this start handle as a kept old version.
	if p.oldModelHandles[handle] {
		r.OldModel = true
	}
}

// Operations in the projection are keyed by ID. Reuse their sorted display
// data across snapshots and patch individual status/target/timing updates.
// Insert a single new key in order. Bulk pages are sorted once on demand.
func compareDisplayOp(r OperationRow, id operation.ID) int {
	return strings.Compare(string(r.ID), string(id))
}

func (p *projection) refreshDisplayOp(id operation.ID) {
	if p.displayOps == nil {
		return
	}
	op, ok := p.operations[id]
	if !ok {
		return
	}
	if i, found := slices.BinarySearchFunc(p.displayOps, id, compareDisplayOp); found {
		p.displayOps[i] = p.operationRow(op, time.Time{})
	} else {
		p.displayOps = slices.Insert(p.displayOps, i, p.operationRow(op, time.Time{}))
	}
}

func (m *Model) displayRow(r Row, now time.Time) Row {
	p := m.sessions[r.ID]
	if p == nil {
		return cloneRow(r)
	}
	if parent := m.sessions[r.ParentID]; parent != nil && r.ObservedRework < parent.attempts[r.ParentOperationID].rework {
		return cloneRow(r) // the previous attempt's activity must stay hidden
	}
	if d := p.compact; d != nil {
		r.Operations = d.Row.Operations
		r.RecentActivity = d.Row.RecentActivity
		return cloneRow(childDisplayAt(r, now))
	}
	p.clock(&r, now)
	if p.displayOps == nil && len(p.operations) > 0 {
		before := measureProjection(p)
		p.displayOps = p.sortedOperations(time.Time{})
		m.memory.replace(before, measureProjection(p))
	}
	r.Operations = p.displayOps
	r = cloneRow(r)
	if p.runtime == RuntimeRunning {
		for id := range p.unfinished {
			if t := p.times[id]; !t.start.IsZero() && t.end.IsZero() {
				if i, ok := slices.BinarySearchFunc(r.Operations, id, compareDisplayOp); ok {
					r.Operations[i].Elapsed = elapsed(t.start, t.end, now, p.runtime)
				}
			}
		}
	}
	return r
}
