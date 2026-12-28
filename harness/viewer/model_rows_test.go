package viewer

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestRowsIncrementalTreeAndPolling(t *testing.T) {
	m := New(Options{DecodeChild: childDecoder})
	parent := parentView(operation.StatusAwaiting)
	must(t, m.Replace("parent", parent))
	p := &Panel{client: NewClient(Remote{}, m, nil), parent: "parent", topologyVisible: true}
	check := func(want ...session.ID) {
		t.Helper()
		_, got := p.planChildren(epoch, 0)
		if !slices.Equal(got, want) {
			t.Fatalf("candidates %v, want %v", got, want)
		}
		rows := m.Rows(epoch)
		m.index = nil
		if cold := m.Rows(epoch); !reflect.DeepEqual(rows, cold) {
			t.Fatalf("incremental traversal does not match a cold rebuild\n%+v\n%+v", rows, cold)
		}
	}
	check("child")
	lead := childDisplay{Row: Row{ID: "child", Runtime: RuntimeRunning}, Edges: []childDisplayEdge{{Child: Child{ID: "worker"}, Handle: "sub", Status: operation.StatusAwaiting}}}
	m.setChildDisplay("child", &lead)
	check("child", "worker")
	worker := childDisplay{Row: Row{ID: "worker", Runtime: RuntimeRunning, Activity: "reading"}}
	before := m.index
	m.setChildDisplay("worker", &worker)
	if m.index != before {
		t.Fatal("leaf invalidated the full tree")
	}
	check("child", "worker")
	updated := lead
	updated.Row.Runtime = RuntimeStopped
	m.setChildDisplay("child", &updated)
	check("child")
	m.setChildDisplay("child", &lead)
	check("child", "worker")
	finished := worker
	finished.Row.Finish = &Finish{Status: "success", Summary: "done"}
	m.setChildDisplay("worker", &finished)
	check("child")
	m.retireChildDisplay("worker")
	check("child")
	if row(t, m, "worker").Finish.Summary != "" {
		t.Fatal("retired child retained its summary")
	}
	op := parent.Operations[0]
	op.Status = operation.StatusCompleted
	must(t, m.Apply("parent", host.Event{Generation: parent.Generation, Revision: 2, Kind: "operation", Operation: &op}))
	check()
	fork := host.HistoryItem{Sequence: 1, Kind: sessionstore.ItemFork, Data: sessionstore.Fork{}}
	must(t, m.Apply("parent", host.Event{Generation: parent.Generation, Revision: 3, Kind: "item", Item: &fork}))
	check()
	if row(t, m, "child").ParentID != "" {
		t.Fatal("fork kept parent")
	}
}

func TestRowsClockAndOperationOwnership(t *testing.T) {
	m := New(Options{DecodeChild: childDecoder})
	v := parentView(operation.StatusReady)
	op := v.Operations[0]
	v.History = host.HistoryPage{Items: []host.HistoryItem{input(1, "hello")}, NextAfter: 1}
	v.History.Items[0].RecordedAt = epoch
	must(t, m.Replace("parent", v))
	m.sessions["parent"].times[op.ID] = timing{start: epoch}
	s := m.Rows(epoch.Add(time.Minute))[0]
	if s.Operations[0].Elapsed.Value != time.Minute || len(s.RecentActivity) != 1 {
		t.Fatal("initial clock", s)
	}
	s.Operations[0].Status = operation.StatusFailed
	s.RecentActivity[0] = epoch.Add(time.Hour)
	after := m.Rows(epoch.Add(11 * time.Minute))[0]
	if after.Operations[0].Elapsed.Value != 11*time.Minute || after.Operations[0].Status != operation.StatusReady || len(after.RecentActivity) != 0 {
		t.Fatal("stale clock or alias", after)
	}
	op.Status = operation.StatusCompleted
	must(t, m.Apply("parent", host.Event{Generation: v.Generation, Revision: 2, Kind: "operation", Operation: &op}))
	if final := row(t, m, "parent").Operations[0]; final.Status != operation.StatusCompleted || final.Elapsed.Known {
		t.Fatal("finished", final)
	}
	if row(t, m, "child").ParentOperationStatus != operation.StatusCompleted {
		t.Fatal("stale child")
	}
	if s.Operations[0].Elapsed.Value != time.Minute {
		t.Fatal("retained snapshot mutated")
	}
}

func TestRowsCoalesceUpdatesWithoutSharingCompactActivity(t *testing.T) {
	m := New(Options{DecodeChild: childDecoder})
	must(t, m.Replace("parent", parentView(operation.StatusAwaiting)))
	original := childDisplay{Row: Row{ID: "child", Runtime: RuntimeRunning, RecentActivity: []time.Time{epoch, epoch.Add(5 * time.Minute)}, Operations: []OperationRow{{ID: "read", Status: operation.StatusReady}}}}
	m.setChildDisplay("child", &original)
	first := m.Rows(epoch.Add(5 * time.Minute))[1]
	for i := range 1000 {
		update := original
		update.Row.Cursor = sessionstore.Sequence(i + 1)
		m.setChildDisplay("child", &update)
	}
	if m.index == nil || len(m.index.changed) != 1 {
		t.Fatal("display refresh work grew with events")
	}
	first.RecentActivity[1] = epoch
	first.Operations[0].Status = operation.StatusCompleted
	latest := m.Rows(epoch.Add(11 * time.Minute))[1]
	if latest.Cursor != 1000 || len(latest.RecentActivity) != 1 || latest.RecentActivity[0] != epoch.Add(5*time.Minute) || latest.Operations[0].Status != operation.StatusReady {
		t.Fatalf("compact projection not isolated or stale %+v", latest)
	}
	if len(m.Rows(epoch.Add(16 * time.Minute))[1].RecentActivity) != 0 || len(latest.RecentActivity) != 1 {
		t.Fatal("activity window did not move independently")
	}
}

func TestRowsActiveClocksAndInsertions(t *testing.T) {
	m := New(Options{})
	v := view("root", "g", 1)
	v.Operations = []operation.Operation{{ID: "b", Type: operation.TypeShell, Status: operation.StatusReady}}
	must(t, m.Replace("root", v))
	m.sessions["root"].times["b"] = timing{start: epoch}
	original := m.Rows(epoch.Add(time.Minute))[0]
	for i, id := range []operation.ID{"a", "c"} {
		op := operation.Operation{ID: id, Type: operation.TypeShell, Status: operation.StatusCompleted}
		must(t, m.Apply("root", host.Event{Generation: "g", Revision: uint64(2 + i), Kind: "operation", Operation: &op}))
	}
	if got := m.Rows(epoch.Add(2 * time.Minute))[0].Operations; len(got) != 3 || got[0].ID != "a" || got[1].ID != "b" || got[2].ID != "c" || got[1].Elapsed.Value != 2*time.Minute {
		t.Fatal("ordered insertion or clock failed", got)
	}
	m.Disconnect("root")
	stopped := m.Rows(epoch.Add(3 * time.Minute))[0]
	if stopped.Elapsed.Known || stopped.Operations[1].Elapsed.Known {
		t.Fatal("disconnected clocks still running", stopped)
	}
	must(t, m.AppendPage("root", 0, view("root", "g", 4)))
	resumed := m.Rows(epoch.Add(4 * time.Minute))[0]
	if resumed.Operations[1].Elapsed.Value != 4*time.Minute || len(original.Operations) != 1 || original.Operations[0].Elapsed.Value != time.Minute {
		t.Fatal("resumed clock or retained frame changed")
	}
}
