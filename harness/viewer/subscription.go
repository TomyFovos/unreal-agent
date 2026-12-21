package viewer

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"reflect"
	"slices"
	"time"
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

type subscriptionLineage struct {
	parent session.ID
	handle operation.ID
}

type subscriptionNode struct {
	id         session.ID
	cursor     localfile.SubscriptionCursor
	lineage    subscriptionLineage
	provider   string // empty until a valid selection is observed
	latest     llm.SubscriptionObservations
	starts     subagent.SubscriptionChildStarts
	unreadable bool
	bytes      int64
	scan       uint64
	// sealed is set for an archived child projected from the summary beside
	// its record. order then replaces starts and the cursor's Operation order.
	sealed bool
	order  []subagent.SubscriptionChildStart
	// summarized is set once a summary of the archived record matched or was
	// written. Reading any bytes of the record clears it.
	summarized bool
}

// childStarts returns n's own child starts in the order of their Operations.
func (n *subscriptionNode) childStarts() []subagent.SubscriptionChildStart {
	if n.sealed {
		return n.order
	}
	starts := n.starts.Ordered()
	slices.SortFunc(starts, func(a, b subagent.SubscriptionChildStart) int { return n.cursor.OperationOrder(a.Handle, b.Handle) })
	return starts
}

// Immediate fields and occupied index slots only. String backing and
// allocator metadata are not included, as in the other diagnostics.
func (n *subscriptionNode) estimatedBytes() int64 {
	return int64(unsafe.Sizeof(*n)) + n.starts.EstimatedRetainedBytes() +
		n.cursor.EstimatedRetainedBytes() +
		slots[llm.SubscriptionObservation](cap(n.latest)) + slots[subagent.SubscriptionChildStart](cap(n.order))
}

func (n *subscriptionNode) observe(item sessionstore.Item) {
	switch r := item.Data.(type) {
	case sessionstore.HostRecord:
		switch r.Kind {
		case "configuration":
			if n.provider == "" {
				if selection := sessionstore.SelectionFromConfiguration(r.Configuration); selection != nil {
					n.provider = selection.Provider
				}
			}
			var config subagent.ChildConfig
			if json.Unmarshal(r.Configuration, &config) == nil && config.Validate() == nil && config.ChildID == n.id {
				n.lineage = subscriptionLineage{config.ParentID, config.OperationID}
			}
		case sessionstore.HostRuntimeApplied:
			n.provider = r.Selection.Provider // validated by ReadSubscription
		case sessionstore.HostActivity:
			if r.Activity != nil {
				n.latest.Observe(*r.Activity, item.RecordedAt)
			}
		}
	case sessionstore.ModelResponse:
		r.ObserveSubscriptionSuccessWithProvider(&n.latest, n.provider, item.RecordedAt)
	default:
		if item.Kind == sessionstore.ItemFork {
			n.provider, n.lineage = "", subscriptionLineage{}
			// Allowance observations (including prior successes) are inherited.
		}
	}
}

type subscriptionTree struct {
	root    subagent.SubscriptionChildStarts
	parent  session.ID
	changes func() (bool, []operation.Operation)
	store   *localfile.Store
	metrics *host.ChildReadCacheMetrics
	byID    map[session.ID]*subscriptionNode
	checked []*subscriptionNode // candidates from the previous verified traversal, including unreadable logs
	scan    uint64
	latest  llm.SubscriptionObservations
	dirty   bool
}

func (r *subscriptionTree) refresh(ctx context.Context, n *subscriptionNode) {
	n.scan = r.scan
	if n.bytes == 0 && r.thaw(n) {
		// Never read before: projected without opening the archived record.
		r.dirty = true
		r.metrics.Subscription().SummaryRead()
		n.bytes = n.estimatedBytes()
		r.metrics.Subscription().ObserveEntries(1, n.bytes)
		return
	}
	oldLineage, oldUnreadable := n.lineage, n.unreadable
	var oldLatest llm.SubscriptionObservations
	observed := false
	var interpreted uint64
	read, changed, err := r.store.ReadSubscription(ctx, n.id, &n.cursor, func() {
		r.dirty = true
		n.lineage, n.provider, n.latest = subscriptionLineage{}, "", nil
		n.starts = subagent.SubscriptionChildStarts{}
		n.sealed, n.order, n.summarized = false, nil, false
	}, func(item sessionstore.Item) {
		if !observed {
			// A shallow copy suffices for comparing immutable window payloads.
			oldLatest = slices.Clone(n.latest)
			observed = true
		}
		n.observe(item)
	}, func(op operation.Operation) {
		interpreted++
		if n.starts.Apply(n.id, op) {
			r.dirty = true
		}
	})
	if changed {
		r.metrics.Subscription().Miss()
		r.metrics.Subscription().Read(read)
		if read > 0 {
			n.summarized = false
		}
		bytes := n.estimatedBytes()
		var entries int64
		if n.bytes == 0 {
			entries = 1
		}
		r.metrics.Subscription().ObserveEntries(entries, bytes-n.bytes)
		n.bytes = bytes
	} else {
		r.metrics.Subscription().Hit()
	}
	r.metrics.Reinterpreted(interpreted)
	n.unreadable = err != nil
	// The footer must drop an unreadable branch without losing observations
	// from its siblings. Surface archive failures once per changed log, not
	// on every one-second check of the same cached error.
	if err != nil && ctx.Err() == nil && changed && n.cursor.Archived() {
		slog.WarnContext(ctx, "read archived subscription usage", "session", n.id, "error", err)
	}
	if err == nil && !n.sealed && !n.summarized && n.cursor.Archived() && r.summarize(n) {
		r.metrics.Subscription().SummaryWritten()
	}
	if oldUnreadable != n.unreadable || oldLineage != n.lineage || observed && !reflect.DeepEqual(oldLatest, n.latest) {
		r.dirty = true
	}
}

func (r *subscriptionTree) read(ctx context.Context) (llm.SubscriptionObservations, error) {
	r.scan++
	reset, updated := r.changes()
	if reset {
		r.root = subagent.SubscriptionChildStarts{}
		r.dirty = true
	}
	var interpreted uint64
	for _, op := range updated {
		if op.Type == operation.TypeRemoteJob {
			interpreted++
		}
		if r.root.Apply(r.parent, op) {
			r.dirty = true
		}
	}
	r.metrics.Reinterpreted(interpreted)
	for _, n := range r.checked {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		r.refresh(ctx, n)
	}
	if !r.dirty {
		return r.latest, context.Cause(ctx)
	}
	return r.merge(ctx)
}

func (r *subscriptionTree) merge(ctx context.Context) (llm.SubscriptionObservations, error) {
	// This is deliberately breadth first. Two windows at the same timestamp,
	// and reset jitter / status-only updates, make Merge order-sensitive.
	type edge struct {
		parent session.ID
		child  subagent.SubscriptionChildStart
	}
	var queue []edge
	for _, start := range r.root.Ordered() { // live root is ordered by Operation ID
		queue = append(queue, edge{r.parent, start})
	}
	seen := map[session.ID]bool{r.parent: true}
	keep := make(map[session.ID]bool)
	var checked []*subscriptionNode
	var latest llm.SubscriptionObservations
	for i := 0; i < len(queue); i++ {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		e := queue[i]
		id := e.child.ID
		if seen[id] {
			continue
		}
		n := r.byID[id]
		if n == nil {
			n = &subscriptionNode{id: id}
			r.byID[id] = n
		}
		if n.scan != r.scan {
			r.refresh(ctx, n)
		}
		if !keep[id] {
			keep[id] = true
			checked = append(checked, n)
		}
		if n.unreadable || n.lineage != (subscriptionLineage{e.parent, e.child.Handle}) {
			continue
		}
		seen[id] = true
		latest.Merge(n.latest)
		for _, start := range n.childStarts() {
			queue = append(queue, edge{id, start})
		}
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	for id, n := range r.byID {
		if !keep[id] {
			if n.bytes != 0 {
				r.metrics.Subscription().ObserveEntries(-1, -n.bytes)
			}
			delete(r.byID, id)
		}
	}
	r.checked, r.latest, r.dirty = checked, latest, false
	return latest, nil
}

func (r *subscriptionTree) release() {
	for _, n := range r.byID {
		if n.bytes != 0 {
			r.metrics.Subscription().ObserveEntries(-1, -n.bytes)
		}
	}
}

func (r ParentReader) watchSubscription(ctx context.Context, after host.ObservationVersion) (host.ObservationVersion, llm.SubscriptionObservations, error) {
	owner, err := r.owner(ctx)
	if err != nil {
		return host.ObservationVersion{}, nil, err
	}
	return owner.WatchDescendantSubscriptionUsage(ctx, after, func(store *localfile.Store, changes func() (bool, []operation.Operation)) (func(context.Context) (llm.SubscriptionObservations, error), func()) {
		tree := &subscriptionTree{parent: owner.ID, changes: changes, store: store, metrics: r.Host.ChildReadCacheMetrics(), byID: make(map[session.ID]*subscriptionNode)}
		shared := r.SharedSubscription
		read := func(ctx context.Context) (llm.SubscriptionObservations, error) {
			descendants, err := tree.read(ctx)
			if err != nil || shared == nil {
				return descendants, err
			}
			// Shared usage spans Sessions and folders. A shared read failure
			// degrades to the descendant observations rather than failing the
			// watch.
			sharedUsage, sharedErr := shared()
			if sharedErr != nil || len(sharedUsage) == 0 {
				return descendants, nil
			}
			merged := descendants.Clone()
			merged.Merge(sharedUsage)
			return merged, nil
		}
		return read, tree.release
	})
}

func (r Remote) watchSubscription(ctx context.Context, after host.ObservationVersion) (host.ObservationVersion, llm.SubscriptionObservations, error) {
	reply, err := r.exchange(ctx, extensionRequest{Action: "watch_subscription", ParentID: r.ParentID, SubscriptionAfter: &after})
	if err != nil {
		return host.ObservationVersion{}, nil, err
	}
	if reply.SubscriptionVersion == nil {
		return host.ObservationVersion{}, nil, &ExtensionError{Code: "invalid_reply"}
	}
	return *reply.SubscriptionVersion, reply.SubscriptionUsage, nil
}

func (p *Panel) watchSubscription() {
	r, ok := p.client.Reader.(interface {
		watchSubscription(context.Context, host.ObservationVersion) (host.ObservationVersion, llm.SubscriptionObservations, error)
	})
	if !ok {
		return
	}
	var after host.ObservationVersion
	for p.ctx.Err() == nil {
		version, usage, err := r.watchSubscription(p.ctx, after)
		if err != nil {
			if !pause(p.ctx, time.Second) {
				return
			}
			continue // keep the last value if the request fails
		}
		after = version
		p.setSubscriptionUsage(usage)
	}
}

func (p *Panel) setSubscriptionUsage(usage llm.SubscriptionObservations) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !reflect.DeepEqual(p.subscriptionUsage, usage) {
		p.subscriptionUsage = usage
		p.snapshotVersion++
		p.notify()
	}
}
