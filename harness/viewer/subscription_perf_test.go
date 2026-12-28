package viewer

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

// A warmed subscription tree backed by real, synthetic session records.
// Keep the live files at their original paths, as with unarchived children.
func warmSubscriptionTree(tb testing.TB, archived, live int) (*subscriptionTree, []session.ID, *host.Host) {
	tb.Helper()
	dir := filepath.Join(tb.TempDir(), "sessions")
	ids := testsession.WriteSettledChildren(tb, dir, archived+live, 16)
	store, err := localfile.New(dir)
	if err != nil {
		tb.Fatal(err)
	}
	var cursor localfile.SubscriptionCursor
	var ops []operation.Operation
	_, _, err = store.ReadSubscription(tb.Context(), "main", &cursor, func() { ops = nil }, func(sessionstore.Item) {}, func(op operation.Operation) { ops = append(ops, op) })
	if err != nil {
		tb.Fatal(err)
	}
	for i, id := range ids[:archived] {
		status := []operation.Status{operation.StatusCompleted, operation.StatusFailed, operation.StatusCanceled}[i%3]
		moved, err := store.ArchiveChild(tb.Context(), localfile.ArchiveEntry{ChildID: id, ParentID: "main", OperationID: operation.ID(fmt.Sprintf("spawn-%04d", i)), Status: status})
		if err != nil || !moved {
			tb.Fatalf("archive %s: moved=%v err=%v", id, moved, err)
		}
	}
	owner := new(host.Host)
	tree := &subscriptionTree{parent: "main", store: store, metrics: owner.ChildReadCacheMetrics(), byID: make(map[session.ID]*subscriptionNode),
		changes: func() (bool, []operation.Operation) { batch := ops; ops = nil; return batch != nil, batch }}
	tb.Cleanup(tree.release)
	if _, err = tree.read(tb.Context()); err != nil {
		tb.Fatal(err)
	}
	if len(tree.checked) != len(ids) {
		tb.Fatalf("checked %d of %d", len(tree.checked), len(ids))
	}
	for i, id := range ids {
		n := tree.byID[id]
		if n == nil || n.unreadable || n.summarized != (i < archived) {
			tb.Fatalf("unexpected subscription node %s", id)
		}
	}
	return tree, ids, owner
}

func BenchmarkPerfSubscription(b *testing.B) {
	tree, _, owner := warmSubscriptionTree(b, 512, 16)
	before := owner.MemorySnapshot().ChildReadCache.Subscription
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := tree.read(ctx); err != nil {
			b.Fatal(err)
		}
	}
	after := owner.MemorySnapshot().ChildReadCache.Subscription
	b.ReportMetric(float64((after.Hits-before.Hits)+(after.Misses-before.Misses))/float64(b.N), "checks/op")
}
