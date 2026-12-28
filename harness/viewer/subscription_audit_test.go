package viewer

import (
	"hash/crc32"
	"os"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

func TestSubscriptionArchiveRotationAndContinuation(t *testing.T) {
	const archived, live = 48, 2
	tree, ids, owner := warmSubscriptionTree(t, archived, live)
	// One complete rotation checks each archived file once. Live files
	// continue to be checked on every scan.
	before := owner.MemorySnapshot().ChildReadCache.Subscription
	for range subscriptionAuditScans {
		_, err := tree.read(t.Context())
		must(t, err)
	}
	after := owner.MemorySnapshot().ChildReadCache.Subscription
	if got := after.Hits - before.Hits; got != archived+live*subscriptionAuditScans || after.ReadBytes != before.ReadBytes {
		t.Fatalf("unchanged rotation before=%+v after=%+v", before, after)
	}
	// Pick a record well away from its next audit, so the normal cadence
	// can't accidentally satisfy a continuation test.
	var id session.ID
	for _, candidate := range ids[:archived] {
		if (uint64(crc32.ChecksumIEEE([]byte(candidate)))-tree.scan)%subscriptionAuditScans > 8 {
			id = candidate
			break
		}
	}
	if id == "" {
		t.Fatal("no cold record")
	}
	var changes []operation.Operation
	tree.changes = func() (bool, []operation.Operation) { batch := changes; changes = nil; return false, batch }
	at := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	appendUsage := func(child session.ID, percent float64) {
		t.Helper()
		path, err := tree.store.ResolveSessionPath(child)
		must(t, err)
		at = at.Add(time.Minute)
		testsession.AppendItem(t, path, at, sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", ID: "window", Model: "opus",
			Subscription: []llm.SubscriptionUsage{{Window: "seven_day", Status: "allowed", UsedPercent: &percent, ResetsAt: at.Add(5 * time.Hour)}}}})
	}
	check := func(want float64) {
		t.Helper()
		got, err := tree.read(t.Context())
		must(t, err)
		if len(got) != 1 || got[0].UsedPercent == nil || *got[0].UsedPercent != want {
			t.Fatalf("scan %d: got %+v, want %g", tree.scan, got, want)
		}
	}

	appendUsage(ids[archived], 10)
	check(10)
	spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "continue", ParentID: "main", Handle: tree.byID[id].lineage.handle, Text: "follow up", Rework: 1})
	must(t, err)
	attempt := opFromSpec("follow-up", spec)
	previous := attempt
	previous.ID, previous.Status = "older", operation.StatusCompleted
	changes = []operation.Operation{attempt, previous}
	appendUsage(id, 20)
	check(20)
	appendUsage(id, 30)
	check(30)
	attempt.Status = operation.StatusCompleted
	changes = []operation.Operation{attempt}
	appendUsage(id, 40)
	check(40)
	if len(tree.resumed) != 0 {
		t.Fatal("continued child stayed active after settlement")
	}

	// No event for an out-of-band append. A full audit cycle must still
	// pick it up without a notification from the parent.
	appendUsage(id, 50)
	for range subscriptionAuditScans - 1 {
		_, err = tree.read(t.Context())
		must(t, err)
	}
	check(50)
	// A changed live sibling triggers a merge: the archived observation
	// must remain in the result while its own check is deferred.
	path, err := tree.store.ResolveSessionPath(ids[archived])
	must(t, err)
	must(t, os.WriteFile(path, []byte("broken\n"), 0600))
	check(50)
	// Returning from a long detach must not wait another audit cycle.
	path, err = tree.store.ResolveSessionPath(id)
	must(t, err)
	must(t, os.WriteFile(path, []byte("broken\n"), 0600))
	tree.lastScan = time.Now().Add(-time.Minute)
	got, err := tree.read(t.Context())
	must(t, err)
	if len(got) != 0 || !tree.byID[id].unreadable {
		t.Fatalf("retained replaced branch: %+v", got)
	}
}

func TestSubscriptionResumedLeadReplaysNestedActivity(t *testing.T) {
	s := newFooterSubscription(t)
	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	want, order, _ := s.fresh(t)
	tree := s.tree(t, new(host.Host))
	defer tree.release()
	original := tree.changes
	spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "continue", ParentID: s.f.Root, Handle: "lead", Text: "follow up", Rework: 1})
	must(t, err)
	tree.changes = func() (bool, []operation.Operation) {
		reset, ops := original()
		return reset, append(ops, opFromSpec("follow-up", spec))
	}
	got, gotOrder := s.read(t, tree)
	checkSameSubscription(t, "active continuation", want, got, order, gotOrder)
	if tree.byID[s.f.Children["lead"]].sealed || !tree.byID[s.f.Children["old"]].sealed {
		t.Fatal("only the resumed lead should need replay to recover its active children")
	}
}
