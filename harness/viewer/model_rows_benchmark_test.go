package viewer

import (
	"fmt"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// A synthetic long-running panel matching the observed projection sizes.
// The initialization, including the first cold traversal, is outside the timer.
func BenchmarkPerfRows(b *testing.B) {
	const totalOps, children, retained, live, childOps = 55351, 2149, 539, 15, 120
	m := New(Options{DecodeChild: childDecoder})
	root := view("root", "g", 1)
	id := func(i int) session.ID { return session.ID(fmt.Sprintf("child-%04d", i)) }
	for i := range totalOps - live*childOps {
		op := operation.Operation{ID: operation.ID(fmt.Sprintf("op-%05d", i)), Type: "tool", ToolName: "read", Status: operation.StatusCompleted}
		if i < children {
			op.Type, op.ToolName = "child", string(id(i))
		}
		if i < live {
			op.Status = operation.StatusAwaiting
		}
		root.Operations = append(root.Operations, op)
	}
	if err := m.Replace("root", root); err != nil {
		b.Fatal(err)
	}
	for _, op := range root.Operations[:live] {
		m.sessions["root"].times[op.ID] = timing{start: epoch}
	}
	for i := range retained {
		d := &childDisplay{Row: Row{ID: id(i), Runtime: RuntimeStopped}}
		if i < live {
			d.Row.Runtime = RuntimeRunning
			for j := range childOps {
				d.Row.Operations = append(d.Row.Operations, OperationRow{ID: operation.ID(fmt.Sprintf("step-%03d", j)), Status: operation.StatusCompleted})
			}
		}
		m.setChildDisplay(id(i), d)
	}
	p := &Panel{parent: "root", topologyVisible: true, client: NewClient(nil, m, nil)}
	now := epoch.Add(time.Minute)
	if s := p.Snapshot(now); len(s.Rows) != children+1 || len(s.Rows[0].Operations) != totalOps-live*childOps {
		b.Fatal("unexpected snapshot shape")
	}
	if _, wanted := p.planChildren(now, 0); len(wanted) != live {
		b.Fatal("unexpected candidate count", len(wanted))
	}
	b.Run("Snapshot", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			now = now.Add(time.Second)
			s := p.Snapshot(now)
			if s.Rows[0].Operations[0].Elapsed.Value != now.Sub(epoch) {
				b.Fatal("clock did not advance")
			}
		}
	})
	b.Run("Plan", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			now = now.Add(time.Second)
			if _, wanted := p.planChildren(now, 0); len(wanted) != live {
				b.Fatal("lost child")
			}
		}
	})
	b.Run("ChildUpdate", func(b *testing.B) {
		next := *m.sessions[id(0)].compact
		b.ReportAllocs()
		for b.Loop() {
			now = now.Add(time.Second)
			update := next
			update.Row.Cursor++
			next = update
			if !m.setChildDisplay(update.Row.ID, &update) {
				b.Fatal("missing update")
			}
			if _, wanted := p.planChildren(now, 0); len(wanted) != live {
				b.Fatal("lost child")
			}
			if p.Snapshot(now).Rows[1].Cursor != update.Row.Cursor {
				b.Fatal("stale row")
			}
		}
	})
}
