package viewer

import (
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// Progress on the existing parent transport is a hint, never evidence that
// a child started or finished. Only name IDs already in the viewer's scope.
// When a new descendant appears, wake its nearest visible ancestor so a
// verified read can discover the new edge before reading the descendant.
func changedChildren(before, after host.ModelProgress, wanted map[session.ID]bool) []session.ID {
	if len(wanted) == 0 {
		return nil
	}
	seen := make(map[session.ID]bool)
	var ids []session.ID
	add := func(id session.ID) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	var visit func(session.ID, session.ID, host.ModelProgress, host.ModelProgress, bool)
	visit = func(parent, id session.ID, prev, next host.ModelProgress, edge bool) {
		visible := parent
		if wanted[id] {
			visible = id
		}
		if edge || prev.Phase != next.Phase || !prev.UsageRetryAt.Equal(next.UsageRetryAt) {
			add(visible)
		}
		if edge {
			add(parent)
		}
		for child, p := range next.Children {
			old, ok := prev.Children[child]
			visit(visible, child, old, p, !ok)
		}
		for child, p := range prev.Children {
			if _, ok := next.Children[child]; !ok {
				visit(visible, child, p, host.ModelProgress{}, true)
			}
		}
	}
	visit("", "", before, after, false)
	return ids
}

func (p *Panel) parentGeneration() string {
	m := p.client.Model
	m.mu.Lock()
	defer m.mu.Unlock()
	if row := m.sessions[p.parent]; row != nil {
		return row.view.Generation
	}
	return ""
}

// The stream reader must never wait for childMu: closing the scope joins
// the reader while holding that lock. Collapse repeated transitions by ID.
func (p *Panel) hintChildren(ids []session.ID) {
	if len(ids) == 0 {
		return
	}
	selected := p.client.Model.Selected()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range ids {
		if id == "" || id == p.parent || !p.topologyVisible && id != selected {
			continue
		}
		if p.childHints == nil {
			p.childHints = make(map[session.ID]bool)
		}
		p.childHints[id] = true
	}
	if len(p.childHints) > 0 {
		select {
		case p.hintWake <- struct{}{}:
		default:
		}
	}
}

func (p *Panel) clearChildHints() {
	p.mu.Lock()
	p.childHints = nil
	p.mu.Unlock()
}

const (
	childBatch = 8
	// Even sustained activity may neither consume the whole periodic batch
	// nor schedule unlimited reads between two sweeps.
	childPriority = childBatch / 2
	childDebounce = 60 * time.Millisecond
)

// A zero limit is a regular sweep. Between sweeps only notified IDs are
// eligible. Always rebuild eligibility from current parent/attempt records.
func (p *Panel) planChildren(_ time.Time, limit int) (targets, wanted []session.ID) {
	selected := p.client.Model.Selected()
	p.mu.Lock()
	visible := p.topologyVisible
	p.mu.Unlock()
	var candidates []session.ID
	if visible {
		_, supportsTree := p.client.Reader.(topologyInspector)
		m := p.client.Model
		m.mu.Lock()
		idx := m.rowIndex()
		for _, i := range idx.eligible {
			r := &idx.rows[i]
			if (r.ParentID == p.parent || supportsTree && r.Depth > 1) && r.ID != selected {
				candidates = append(candidates, r.ID)
			}
		}
		m.mu.Unlock()
	}
	return p.scheduleChildren(selected, candidates, limit)
}

func (p *Panel) scheduleChildren(selected session.ID, candidates []session.ID, limit int) (targets, wanted []session.ID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	hints := p.childHints
	if selected != "" && selected != p.parent {
		wanted = append(wanted, selected)
		if limit == 0 || hints[selected] {
			targets = append(targets, selected)
			delete(hints, selected)
		}
	}
	wanted = append(wanted, candidates...)
	if limit > 0 {
		for _, id := range candidates {
			if len(targets) >= limit {
				break
			}
			if hints[id] && !slices.Contains(targets, id) {
				targets = append(targets, id)
				delete(hints, id)
			}
		}
		return targets, wanted
	}
	// A fixed part of each sweep remains round-robin even if every child
	// has a pending hint. Use all eight slots when there is no priority work.
	p.childHints = nil
	if len(candidates) == 0 {
		return targets, wanted
	}
	end := len(targets) + min(childBatch, len(candidates))
	priorityEnd := len(targets) + childPriority
	if len(hints) > 0 {
		for _, id := range candidates {
			if hints[id] && !slices.Contains(targets, id) {
				targets = append(targets, id)
			}
			if len(targets) == priorityEnd {
				break
			}
		}
	}
	cursor := p.topologyCursor % len(candidates)
	for remaining := len(candidates); remaining > 0 && len(targets) < end; remaining-- {
		id := candidates[cursor]
		cursor = (cursor + 1) % len(candidates)
		if !slices.Contains(targets, id) {
			targets = append(targets, id)
		}
	}
	p.topologyCursor = cursor
	return targets, wanted
}
