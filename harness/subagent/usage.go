package subagent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/usage"
)

const childQueued = "child_queued"
const childStarted = "child_start"

type SessionUsage struct {
	ID, Parent                   session.ID
	Handle                       operation.ID `json:",omitempty"`
	Title, Role, Template, State string       `json:",omitempty"`
	BudgetSteps                  int          `json:",omitempty"`
	Partial                      bool         `json:",omitempty"`
	Own, Subtree                 usage.Totals
}

func (s SessionUsage) UsageText() string {
	budget := "none"
	if s.BudgetSteps > 0 {
		budget = fmt.Sprint(s.BudgetSteps)
	}
	calls := fmt.Sprint(s.Subtree.Calls)
	if s.Partial {
		if s.Subtree.Calls == 0 {
			calls = "unknown"
		} else {
			calls += " (partial)"
		}
	}
	return fmt.Sprintf("calls %s / budget %s · charge %s", calls, budget, s.Subtree.DollarText())
}

type UsageWindows struct {
	All, Last10m, Last60m, Recent usage.Window
}

type usageWindowsBuilder struct {
	recent, last10, last60 usage.WindowBuilder
}

func (w *usageWindowsBuilder) add(role string, sample usage.Sample, now time.Time, since time.Duration) {
	if sample.At.IsZero() || sample.At.After(now) {
		return
	}
	age := now.Sub(sample.At)
	if age <= 10*time.Minute {
		w.last10.Add(role, sample)
	}
	if age <= time.Hour {
		w.last60.Add(role, sample)
	}
	if age <= since {
		w.recent.Add(role, sample)
	}
}

func (w *usageWindowsBuilder) windows(all usage.Window) UsageWindows {
	return UsageWindows{All: all, Last10m: w.last10.Window(), Last60m: w.last60.Window(), Recent: w.recent.Window()}
}

type UsageReport struct {
	Root                          session.ID
	At                            time.Time
	Since                         string
	Partial                       bool
	All, Last10m, Last60m, Recent usage.Window
	Own                           UsageWindows
	CallsPerHour                  float64
	Allowances                    []usage.Allowance `json:",omitempty"`
	Spend                         []usage.Spend     `json:",omitempty"`
	Sessions, TopChildren         []SessionUsage    `json:",omitempty"`
}

// UsageReader caches only the usage projection. Its byte cursors follow
// immutable prefixes across archival and are independent of the Host's writer.
type UsageReader struct {
	mu        sync.Mutex
	store     *localfile.Store
	nodes     map[session.ID]*usageNode
	memory    *usageRetention
	all       map[session.ID]usageAll
	allowance map[session.ID]usageAllowance
}

func OpenUsageReader(directory string) (*UsageReader, error) {
	store, err := localfile.OpenExisting(directory)
	if err != nil {
		return nil, err
	}
	r := &UsageReader{store: store, nodes: make(map[session.ID]*usageNode), memory: new(usageRetention)}
	trackUsageReader(r)
	return r, nil
}

type usageNode struct {
	usage.Projection
	cursor            localfile.UsageCursor
	Parent            session.ID
	layer, template   string
	children          usageChildStarts
	queued            map[operation.ID]uint64
	started           map[operation.ID]bool
	notices           map[inbox.ID]bool
	history           usage.AllowanceHistory
	chargeRevision    uint64
	allowanceRevision uint64
	// spend is set for an archived child projected from the spend summary
	// beside its record. Such a node only serves spend: it has no samples,
	// totals, notices or allowance history.
	spend *spendNode
	// summarized is set once a spend summary of the archived record matched
	// or was written. Reading any bytes of the record clears it.
	summarized bool
}

type usageStart struct {
	limits                      admissionLimits
	attempt                     operation.ID
	ID                          session.ID
	Handle                      operation.ID
	Status                      operation.Status
	Template, Layer, usageTitle string
	budgetSteps                 int
	usageReceipt                bool
}

func (s usageStart) attemptID() operation.ID {
	if s.attempt != "" {
		return s.attempt
	}
	return s.Handle
}

type usageChildStarts struct{ starts map[operation.ID]usageStart }

func (s usageChildStarts) Ordered() []usageStart {
	out := make([]usageStart, 0, len(s.starts))
	for _, id := range slices.Sorted(maps.Keys(s.starts)) {
		out = append(out, s.starts[id])
	}
	return out
}

func (n *usageNode) update(id session.ID, op operation.Operation) {
	if op.Type != operation.TypeRemoteJob || op.ToolName != "" && op.ToolName != "SubagentStart" {
		return
	}
	if child, ok := n.children.starts[op.ID]; ok {
		// Usage has always reused the start metadata on a status update.
		child.Status = op.Status
		n.children.starts[op.ID] = child
		return
	}
	p, _, _ := childStartPlan(id, op)
	if p.Action == "continue" {
		if child, ok := n.children.starts[p.Handle]; ok {
			child.attempt = op.ID
			child.Status = op.Status
			n.children.starts[p.Handle] = child
		}
		return
	}
	if p.ChildID == "" {
		return
	}
	if n.children.starts == nil {
		n.children.starts = make(map[operation.ID]usageStart)
	}
	n.children.starts[op.ID] = usageStart{limits: purposeLimits(p.Configuration), ID: p.ChildID, Handle: op.ID, Status: op.Status, Template: p.Template, Layer: p.Configuration.Layer,
		usageTitle: childUsageTitle(p), budgetSteps: p.Brief.BudgetSteps, usageReceipt: p.UsageReceipt}
}

func (n *usageNode) reset(cutoff time.Time) {
	*n = usageNode{cursor: n.cursor, chargeRevision: n.chargeRevision + 1, allowanceRevision: n.allowanceRevision + 1}
	n.Prune(cutoff)
}

func (n *usageNode) apply(id session.ID, r localfile.UsageRecord, cutoff time.Time) {
	switch r.Kind {
	case sessionstore.ItemFork:
		n.reset(cutoff)
	case sessionstore.ItemTurn:
		n.Turn(r.Turn)
	}
	if r.Response != nil {
		prior := n.ClaudeSuccessAt()
		if sample, ok := n.ObserveResponse(r.At, *r.Response); ok && usage.HasChargeValue(sample.Charge) {
			n.chargeRevision++
		}
		if n.ClaudeSuccessAt().After(prior) {
			n.allowanceRevision++
		}
	}
	if h := r.Host; h != nil {
		if n.ObserveHost(r.At, *h) && h.Kind == sessionstore.HostReply && usage.HasChargeValue(h.Reply.Usage.Charge) {
			n.chargeRevision++
		}
		if h.Kind == "configuration" {
			var lineage struct {
				ParentID        session.ID
				Layer, Template string
			}
			if json.Unmarshal(h.Configuration, &lineage) == nil {
				n.Parent, n.layer, n.template = lineage.ParentID, lineage.Layer, lineage.Template
			}
		}
		usage.AllowanceObservations(r.At, *h, n.history.Add)
		if h.Activity != nil && h.Activity.Kind == llm.ActivitySubscriptionUsage {
			n.allowanceRevision++
		}
		if a := h.Activity; a != nil {
			switch a.Kind {
			case childQueued:
				if n.queued == nil {
					n.queued = make(map[operation.ID]uint64)
				}
				n.queued[operation.ID(a.ID)] = a.QueueOrder
			case childStarted:
				if n.started == nil {
					n.started = make(map[operation.ID]bool)
				}
				n.started[operation.ID(a.ID)] = true
			}
		}
	}
	if input := r.Input; input != nil {
		switch input.Kind {
		case inbox.InputPeer:
			if n.notices == nil {
				n.notices = make(map[inbox.ID]bool)
			}
			n.notices[input.ID] = true
		case inbox.InputControl:
			if op, err := sessionstore.DecodeOperationIntent(*input); err == nil {
				n.update(id, op)
			}
		}
	}
	for _, op := range r.Operations {
		n.update(id, op)
	}
}

func (r *UsageReader) readNode(ctx context.Context, id session.ID, purpose usagePurpose) (*usageNode, error) {
	return r.readNodeAt(ctx, id, purpose, usage.SpendCutoff(time.Now()))
}

func (r *UsageReader) readNodeAt(ctx context.Context, id session.ID, purpose usagePurpose, cutoff time.Time) (*usageNode, error) {
	return r.readNodeFor(ctx, id, purpose, cutoff, false)
}

// readNodeFor reads id for purpose. A child read for spend for the first
// time may be projected from the summary beside its archived record instead.
func (r *UsageReader) readNodeFor(ctx context.Context, id session.ID, purpose usagePurpose, cutoff time.Time, child bool) (*usageNode, error) {
	n := r.nodes[id]
	newNode := n == nil
	if newNode {
		n = new(usageNode)
		r.nodes[id] = n
		if child && purpose == usageSpend && r.thawSpend(id, n, cutoff) {
			r.observeUsageRead(purpose, true, 0, 0)
			r.observeUsageSummaries(1, 0)
			return n, nil
		}
	} else if s := n.spend; s != nil && (purpose != usageSpend || !s.last.Before(cutoff)) {
		// Any other use, or a sample in the current windows, needs the
		// projection of the record itself.
		*n = usageNode{}
	}
	before := n.SampleCount()
	n.Prune(cutoff)
	next, bytesRead, err := r.store.ReadUsage(ctx, id, n.cursor, func() { n.reset(cutoff) }, func(row localfile.UsageRecord) { n.apply(id, row, cutoff) })
	n.cursor = next
	r.observeUsageRead(purpose, newNode, n.SampleCount()-before, bytesRead)
	if bytesRead > 0 {
		n.summarized = false
	}
	if err == nil && n.spend == nil && !n.summarized && next.Archived() && r.keepSpendSummary(id, n) {
		r.observeUsageSummaries(0, 1)
	}
	return n, err
}

type usageEntry struct {
	SessionUsage
	node    *usageNode
	started bool
}

func (r *UsageReader) readTree(ctx context.Context, root session.ID, activeOnly bool, purpose usagePurpose) ([]usageEntry, error) {
	return r.readTreeAt(ctx, root, activeOnly, purpose, usage.SpendCutoff(time.Now()))
}

func (r *UsageReader) readTreeAt(ctx context.Context, root session.ID, activeOnly bool, purpose usagePurpose, cutoff time.Time) ([]usageEntry, error) {
	entries := []usageEntry{{SessionUsage: SessionUsage{ID: root}}}
	seen := map[session.ID]bool{root: true}
	for i := 0; i < len(entries); i++ {
		entry := &entries[i]
		n := entry.node
		if n == nil {
			var err error
			n, err = r.readNodeFor(ctx, entry.ID, purpose, cutoff, i > 0)
			if err != nil {
				if i == 0 || ctx.Err() != nil {
					return nil, err
				}
				entry.Partial = !errors.Is(err, fs.ErrNotExist) || entry.started
				continue
			}
			entry.node = n
		}
		if entry.Parent == "" {
			entry.Parent = n.Parent
		}
		if n.layer != "" {
			entry.Role = n.layer
		}
		if entry.Role == "" {
			entry.Role = "main"
			if entry.Parent != "" {
				entry.Role = RoleGroup(n.template)
			}
		}
		var next []usageEntry
		for _, c := range n.children.Ordered() {
			id := c.Handle
			if activeOnly && terminalStatus(c.Status) {
				continue
			}
			if seen[c.ID] {
				entry.Partial = true
				continue
			}
			seen[c.ID] = true
			layer := c.Layer
			if layer == "" {
				layer = ResolveLayer(c.Template, entry.Role)
			}
			state := string(c.Status)
			attempt := c.attemptID()
			started := n.started[attempt] || c.Status == operation.StatusCompleted || c.Status == operation.StatusAwaiting && n.queued[attempt] == 0
			if n.queued[attempt] > 0 && !started && !terminalStatus(c.Status) && c.Status != operation.StatusCanceling {
				state = "queued"
			}
			// The launch receipt can reuse a complete, unchanged projection.
			// Never restore an archived child or thaw a spend summary here.
			// A queued retry may have history even before this attempt starts.
			var cached *usageNode
			if purpose == usageLaunch {
				cached = r.nodes[c.ID]
				if cached == nil || cached.spend != nil || !r.store.UsageCurrent(c.ID, cached.cursor) {
					entry.Partial = entry.Partial || started || c.attempt != "" || terminalStatus(c.Status)
					continue
				}
			}
			next = append(next, usageEntry{SessionUsage: SessionUsage{ID: c.ID, Parent: entry.ID, Handle: id,
				Title: c.usageTitle, Role: layer, Template: c.Template, State: state, BudgetSteps: c.budgetSteps}, started: started, node: cached})
		}
		entries = append(entries, next...)
	}
	return entries, nil
}

func (p Plan) BudgetText() string {
	if p.Brief.BudgetSteps == 0 {
		return "none"
	}
	return fmt.Sprint(p.Brief.BudgetSteps)
}

func (p Plan) SelectionText() string {
	if p.Configuration != nil {
		if s := sessionstore.SelectionFromConfiguration(p.Configuration.Runtime); s != nil {
			return fmt.Sprintf("%s / %s / %s", usage.Label(s.Provider), usage.Label(s.Model), usage.Label(string(s.Effort)))
		}
	}
	return "unknown / unknown / unknown"
}

// VersionNoteLines returns the one-line model-version notices recorded for
// this start (Job 4, sections 4-a/5), in recording order.
func (p Plan) VersionNoteLines() []string {
	lines := make([]string, 0, len(p.VersionNotes))
	for _, n := range p.VersionNotes {
		if n.Text != "" {
			lines = append(lines, n.Text)
		}
	}
	return lines
}

func childUsageTitle(p Plan) string {
	title, _, _ := strings.Cut(strings.TrimSpace(p.Title()), "\n")
	text := []rune(usage.Label(title))
	if len(text) > 120 {
		return string(text[:117]) + "..."
	}
	return string(text)
}
