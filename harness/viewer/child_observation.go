package viewer

import (
	"context"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

// indexedChild is a file index and a display projection, not a copy of
// the child Session. Operation State and old HistoryItem bodies never survive
// the callbacks that derive the display fields.
type indexedChild struct {
	cursor  localfile.ChildViewCursor
	p       projection
	parent  session.ID
	handle  operation.ID
	legacy  host.View
	display error
	bytes   int64
	refs    int
	proofs  map[session.ID]*childLineageProof
}

// A compact child reply carries the existing Row projection and the start
// edges needed by Model.rows to order and show its descendants. Activity
// timestamps are filtered when the frontend renders, at its own clock.
type childDisplay struct {
	Row   Row
	Edges []childDisplayEdge `json:",omitzero"`
}

func (d childDisplay) MarshalJSON() ([]byte, error) {
	type wire childDisplay
	return json.Marshal(wire(d), jsonv1.FormatDurationAsNano(true))
}

func (d *childDisplay) UnmarshalJSON(data []byte) error {
	type wire childDisplay
	return json.Unmarshal(data, (*wire)(d), jsonv1.FormatDurationAsNano(true), json.RejectUnknownMembers(true))
}

type childDisplayEdge struct {
	Attempt operation.ID `json:",omitzero"`
	Rework  uint64       `json:",omitzero"`
	Handle  operation.ID
	Status  operation.Status
	Child   Child
	Error   string `json:",omitzero"`
}

var childDisplayModel = New(SubagentOptions())

func (c *indexedChild) read(ctx context.Context, store *localfile.Store, id session.ID, reinterpreted func(uint64)) error {
	return store.ReadChildView(ctx, id, &c.cursor, func(header session.Session) {
		c.parent, c.handle, c.display = "", "", nil
		c.legacy = host.View{Session: sessionstore.Snapshot{Session: header}}
		c.p = projection{view: c.legacy, runtime: RuntimeUnknown,
			operations: make(map[operation.ID]operation.Operation), children: make(map[operation.ID]decodedChild),
			times: make(map[operation.ID]timing), responses: make(map[responseKey]bool),
			callTargets: make(map[string]string), targets: make(map[operation.ID]string), opSequences: make(map[operation.ID]sessionstore.Sequence)}
	}, func(item sessionstore.Item) {
		if item.Kind == sessionstore.ItemFork {
			c.parent, c.handle = "", ""
		}
		if r, ok := item.Data.(sessionstore.HostRecord); ok {
			switch r.Kind {
			case "configuration":
				if parent, handle := childIdentity(id, r); parent != "" {
					c.parent, c.handle = parent, handle
				}
			case sessionstore.HostProjectInstructions:
				metadata := r.ProjectInstructions.Metadata()
				c.legacy.ProjectInstructions = &metadata
				c.p.view.ProjectInstructions = &metadata
			}
		}
		if c.display == nil {
			c.display = childDisplayModel.observeItem(&c.p, host.ProjectHistoryItem(item), false)
			if s := c.p.selection; s != nil && s.Binding != "" {
				// The shared observer already used Binding to derive policy.
				// The public row never needs the raw runtime configuration.
				projected := *s
				projected.Binding = ""
				c.p.selection = &projected
			}
		}
	}, func(op operation.Operation) {
		if op.Type == operation.TypeRemoteJob {
			reinterpreted(1)
			child, ok, err := DecodeSubagent(id, op)
			c.p.rememberAttempt(child, op.ID)
			if child.Selection != nil {
				child.Selection.Binding = ""
			}
			if ok || err != nil {
				c.p.children[op.ID] = decodedChild{child, ok, err}
			} else {
				delete(c.p.children, op.ID)
			}
		}
		c.p.operations[op.ID] = operation.Operation{ID: op.ID, Type: op.Type, ToolName: op.ToolName, Status: op.Status}
	})
}

func (c *indexedChild) estimate() int64 {
	return measureProjection(&c.p).ProjectionBytes + c.cursor.EstimatedRetainedBytes() + int64(unsafe.Sizeof(indexedChild{})-unsafe.Sizeof(projection{}))
}

func (c *indexedChild) visible(id session.ID, owner *host.Session, path []session.ID) (childDisplay, error) {
	if c.display != nil {
		return childDisplay{}, c.display
	}
	p := owner.ChildModelProgress(path)
	c.p.view.ModelPhase, c.p.liveUsageRetryAt = p.Phase, p.UsageRetryAt
	out := childDisplay{Row: childDisplayModel.base(id, &c.p, time.Time{})}
	for _, op := range out.Row.Operations {
		if edge, ok := c.p.children[op.ID]; ok {
			e := childDisplayEdge{Handle: op.ID, Status: c.p.childStatus(op.ID, op.Status), Child: edge.child}
			if a, ok := c.p.attempts[op.ID]; ok {
				e.Attempt, e.Rework, e.Child.Launch = a.id, a.rework, a.launch
				e.Child.ParentApprovalPending = a.approval
			}
			if edge.err != nil {
				e.Error = edge.err.Error()
			}
			out.Edges = append(out.Edges, e)
		}
	}
	return out, nil
}

func (m *Model) setChildDisplay(id session.ID, d *childDisplay) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.sessions[id]
	if p != nil && reflect.DeepEqual(p.compact, d) {
		return false
	}
	var previous map[operation.ID]decodedChild
	if p != nil {
		previous = p.children
	}
	p = &projection{compact: d, runtime: d.Row.Runtime, cursor: d.Row.Cursor,
		view:     host.View{Session: sessionstore.Snapshot{Session: session.Session{ID: id}}},
		children: make(map[operation.ID]decodedChild, len(d.Edges)), operations: make(map[operation.ID]operation.Operation, len(d.Edges))}
	for _, e := range d.Edges {
		var err error
		if e.Error != "" {
			err = fmt.Errorf("%s", e.Error)
		}
		if e.Rework > 0 {
			p.rememberAttempt(Child{handle: e.Handle, rework: e.Rework, Launch: e.Child.Launch, ParentApprovalPending: e.Child.ParentApprovalPending}, e.Attempt)
		}
		p.children[e.Handle] = decodedChild{e.Child, e.Child.ID != "", err}
		p.operations[e.Handle] = operation.Operation{ID: e.Handle, Status: e.Status}
	}
	if !maps.EqualFunc(previous, p.children, sameRowLink) {
		m.index = nil
	}
	m.memory.replace(measureProjection(m.sessions[id]), measureProjection(p))
	m.sessions[id] = p
	m.rowChanged(id)
	return true
}

// Keep only public card metadata (a recent failed child can still have a
// card) and the canonical lineage. The history page and operation list do
// not outlive the display's observation scope.
func (m *Model) retireChildDisplay(id session.ID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.sessions[id]
	if p == nil || p.compact == nil {
		return false
	}
	before := measureProjection(p)
	r := p.compact.Row
	r.ProjectInstructions = nil
	var latest *OperationRow
	for i := range r.Operations {
		op := &r.Operations[i]
		if !terminal(op.Status) && (latest == nil || op.Sequence > latest.Sequence) {
			latest = op
		}
	}
	r.Operations = nil
	if latest != nil {
		r.Operations = []OperationRow{*latest}
	}
	if r.Finish != nil {
		r.Finish = &Finish{OperationID: r.Finish.OperationID, Status: r.Finish.Status, RecordedAt: r.Finish.RecordedAt}
	}
	p.compact = &childDisplay{Row: r, Edges: p.compact.Edges}
	m.memory.replace(before, measureProjection(p))
	m.rowChanged(id)
	return true
}

func childDisplayAt(r Row, now time.Time) Row {
	cutoff := now.Add(-10 * time.Minute)
	var recent []time.Time
	for _, at := range r.RecentActivity {
		if !at.Before(cutoff) && !at.After(now) {
			recent = append(recent, at)
		}
	}
	r.RecentActivity = recent
	r.Usage.Unknown = slices.Clone(r.Usage.Unknown)
	r.LastUsage.Unknown = slices.Clone(r.LastUsage.Unknown)
	return r
}
