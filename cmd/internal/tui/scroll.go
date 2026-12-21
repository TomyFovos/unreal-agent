package tui

import (
	"sort"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// Canonical entries are identified by history sequence and their position
// within that record. Ordinal -1 identifies the in-flight draft and 0
// anchors a folded background row to its first sequence.
type scrollEntryID struct {
	sequence sessionstore.Sequence
	ordinal  int
}

// Only the draft identity is needed from the previous frame, not its text.
type draftScrollID struct {
	generation     string
	turn           session.TurnID
	epoch, attempt uint64
}

func scrollDraft(s Snapshot) draftScrollID {
	if p := s.Progress; draftPhase(p) {
		return draftScrollID{s.Generation, p.TurnID, p.Epoch, p.Attempt}
	}
	return draftScrollID{}
}

type scrollEntryRange struct {
	id         scrollEntryID
	start, end int // half-open range of visual rows
}

type scrollAnchor struct {
	id           scrollEntryID
	line, height int
}

func topScrollAnchor(c *conversationCache, scroll, room int, toggle bool) scrollAnchor {
	end := len(c.rows) - min(scroll, max(0, len(c.rows)-room))
	start := max(0, end-room)
	// A folded tool row has no entry range. Use its history boundary
	// to find the first expanded call when switching to details.
	if toggle && start < end && !c.details && c.rows[start].historyBoundary != 0 {
		return scrollAnchor{scrollEntryID{sequence: c.rows[start].historyBoundary}, 0, 1}
	}
	// A viewport can start in a gap or a non-entry row. In that case take
	// the first visible entry, not a row outside the viewport.
	i := sort.Search(len(c.entryRanges), func(i int) bool { return c.entryRanges[i].end > start })
	if i < len(c.entryRanges) && start < end && c.entryRanges[i].start < end {
		r := c.entryRanges[i]
		line := start - r.start
		if !toggle {
			line = max(0, line)
		}
		return scrollAnchor{r.id, line, r.end - r.start}
	}
	return scrollAnchor{}
}

func (a scrollAnchor) position(c *conversationCache, f Frame, rewrap bool) (int, bool) {
	if a.height == 0 {
		return 0, false
	}
	for _, r := range c.entryRanges {
		if r.id == a.id || a.id.ordinal == 0 && r.id.sequence == a.id.sequence {
			// With unchanged wrapping, adding tools to a multiline answer
			// must not shift the line of text the user was reading.
			line := min(a.line, r.end-r.start-1)
			if rewrap && a.line > 0 {
				line = int(int64(a.line) * int64(r.end-r.start) / int64(a.height))
			}
			return min(f.ScrollMax, max(0, f.ScrollMax-r.start-line)), true
		}
	}
	// Collapsing a tool-only entry replaces it with its background row.
	if !rewrap && !c.details && a.id.sequence != 0 {
		for i := len(c.rows) - 1; i >= 0; i-- {
			if seq := c.rows[i].historyBoundary; seq != 0 && seq <= a.id.sequence {
				return max(0, f.ScrollMax-i), true
			}
		}
	}
	return 0, false
}
