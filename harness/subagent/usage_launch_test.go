package subagent

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/usage"
)

func TestLaunchUsageDoesNotReadArchivedSubtree(t *testing.T) {
	f := newUsageProjectionFixture(t)
	const root session.ID = "main"
	lead := ChildID(root, "lead")
	worker := ChildID(lead, "worker")
	now := time.Now()
	for _, id := range []session.ID{root, lead, worker} {
		f.create(id)
	}
	attachUsageChild(t, f, root, "lead")
	attachUsageChild(t, f, lead, "worker")
	for _, id := range []session.ID{root, lead, worker} {
		at := now.Add(-48 * time.Hour)
		f.append(id, at, sessionstore.ItemTurn, session.Turn{ID: "turn", Type: session.TurnRegular})
		f.append(id, at, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{
			ID: "answer", Model: "green", Provider: "metered", Stop: llm.StopComplete,
			Usage: llm.Usage{Charge: &llm.Charge{Currency: "USD", BillingSource: "plan", Charged: new(1.25), List: new(1.25)}},
		}})
	}
	for _, entry := range []localfile.ArchiveEntry{
		{ParentID: lead, ChildID: worker, OperationID: "worker"},
		{ParentID: root, ChildID: lead, OperationID: "lead"},
	} {
		entry.Status, entry.EndedAt = operation.StatusCompleted, now
		ok, err := f.store.ArchiveChild(t.Context(), entry)
		f.must(err)
		if !ok {
			t.Fatal("archive failed")
		}
	}
	mainPath, err := f.store.ResolveSessionPath(root)
	f.must(err)
	fi, err := os.Stat(mainPath)
	f.must(err)
	m := &Manager{usage: f.reader, config: Config{Owner: &host.Session{ID: root}}}
	// Concurrent starts share the same caller cursor. No one needs to
	// decompress a previous lead just to build a start receipt.
	var group sync.WaitGroup
	for range 5 {
		group.Go(func() {
			got := strings.Join(m.startUsage(t.Context()), "\n")
			if !strings.Contains(got, "partial") || !strings.Contains(got, "metered · 1 calls") {
				t.Errorf("missing partial usage: %q", got)
			}
		})
	}
	group.Wait()
	before := f.reader.MemorySnapshot()
	if before.Nodes != 1 || before.BytesRead.Report != fi.Size() {
		t.Fatalf("starts read more than one caller prefix (%d): %+v", fi.Size(), before)
	}
	full := f.read(root, now, time.Hour)
	if full.Partial || full.All.Totals.Calls != 3 {
		t.Fatalf("full ledger lost history: %+v", full.All)
	}
	want := usage.ProviderLines(full.All.ByProvider, full.Allowances)
	warm := f.reader.MemorySnapshot().BytesRead
	if got := m.startUsage(t.Context()); !reflect.DeepEqual(got, want) {
		t.Fatalf("cached usage = %v, want %v", got, want)
	}
	if got := f.reader.MemorySnapshot().BytesRead; got != warm {
		t.Fatalf("warm launch replayed logs: %v => %v", warm, got)
	}
}

func TestLaunchUsageDoesNotTrustChangedChild(t *testing.T) {
	f := newUsageProjectionFixture(t)
	const root session.ID = "main"
	child := ChildID(root, "a")
	f.create(root)
	f.create(child)
	attachUsageChild(t, f, root, "a")
	now := time.Now()
	f.response(child, now, "", "old", "one", nil, "", 1)
	f.read(root, now, time.Hour)
	f.response(child, now, "", "later", "two", nil, "", 1)
	delta := func() int64 { return f.reader.MemorySnapshot().BytesRead.Report }
	before := delta()
	got := strings.Join(f.reader.launchUsage(t.Context(), root, now), "\n")
	if !strings.Contains(got, "partial") || strings.Contains(got, "calls") || delta() != before {
		t.Fatalf("stale or reloaded child: %s, read %d bytes", got, delta()-before)
	}
	if report := f.read(root, now, time.Hour); report.All.Totals.Calls != 2 || report.Partial {
		t.Fatalf("ledger not refreshed: %+v", report.All)
	}
	f.response(root, now, "", "main", "one", nil, "", 1)
	got = strings.Join(f.reader.launchUsage(t.Context(), root, now), "\n")
	for _, want := range []string{"main", "old", "later"} {
		if !strings.Contains(got, fmt.Sprintf("%s · 1 calls", want)) {
			t.Errorf("missing %s: %q", want, got)
		}
	}
	if strings.Contains(got, "partial") {
		t.Fatal(got)
	}
}
func TestLaunchUsagePendingContinuationHasHistory(t *testing.T) {
	f := newUsageProjectionFixture(t)
	const root session.ID = "main"
	f.create(root)
	attachUsageChild(t, f, root, "prior")
	spec, err := NewSpec(Plan{Version: 1, Action: "continue", ParentID: root, Handle: "prior", Rework: 1, Text: "resume"})
	f.must(err)
	encoded, err := json.Marshal(spec)
	f.must(err)
	request, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{
		OperationID: "retry", ToolName: "SubagentStart", Spec: encoded,
	}})
	f.must(err)
	f.must(f.store.AppendInput(t.Context(), root, inbox.Input{Kind: inbox.InputControl, ID: "retry", Payload: request}))
	f.must(f.store.SaveOperation(t.Context(), root, operation.Operation{ID: "retry", Type: spec.Type, Version: spec.Version,
		State: spec.State, MaxOutputLength: spec.MaxOutputLength, ToolName: "SubagentStart", Status: operation.StatusReady}))
	got := strings.Join(f.reader.launchUsage(t.Context(), root, time.Now()), "\n")
	if !strings.Contains(got, "partial") || strings.Contains(got, "No recorded") {
		t.Fatalf("omitted history was treated as empty: %q", got)
	}
}

func TestLaunchUsageChargeOrderWithoutReplay(t *testing.T) {
	for _, age := range []time.Duration{0, 48 * time.Hour} {
		t.Run(age.String(), func(t *testing.T) {
			f := newUsageProjectionFixture(t)
			const root session.ID = "main"
			id := ChildID(root, "child")
			f.create(root)
			f.create(id)
			attachUsageChild(t, f, root, "child")
			now := time.Now()
			at := now.Add(-age)
			f.response(root, at, "", "metered", "a", new(0.001), "USD", 1)
			f.response(id, at, "", "metered", "a", new(0.002), "USD", 1)
			f.response(id, at, "", "metered", "a", new(0.022), "USD", 1)
			_, err := f.reader.ReadSessionUsage(t.Context(), root, now)
			f.must(err)
			before := f.reader.MemorySnapshot().BytesRead
			got := strings.Join(f.reader.launchUsage(t.Context(), root, now), "\n")
			want := "$0.02"
			if age > 0 {
				want = "unknown"
			}
			if !strings.Contains(got, "3 calls · charge "+want) || f.reader.MemorySnapshot().BytesRead != before {
				t.Fatalf("wrong charge or unwanted replay: %s", got)
			}
			report := f.read(root, now, time.Hour)
			if report.All.Totals.DollarText() != "$0.02" {
				t.Fatal(report.All.Totals.DollarText())
			}
			if got = strings.Join(f.reader.launchUsage(t.Context(), root, now), "\n"); !strings.Contains(got, "charge $0.02") {
				t.Fatalf("did not reuse exact ledger: %q", got)
			}
		})
	}
}
