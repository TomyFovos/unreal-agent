package subagent

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/usage"
)

// referenceUsage uses the old ledger fold: keep every effective Sample, build
// All and the time windows in BFS/response order, then merge the child totals
// bottom-up. The caller supplies the independently expected reconciled rows.
func referenceUsage(report UsageReport, samples [][]usage.Sample) UsageReport {
	var all, ownAll usage.WindowBuilder
	var windows, own usageWindowsBuilder
	spend := usage.NewSpendBuilder(report.At)
	builders := make([]usage.TotalsBuilder, len(samples))
	selected, _ := time.ParseDuration(report.Since)
	for i, set := range samples {
		role := report.Sessions[i].Role
		for _, s := range set {
			all.Add(role, s)
			windows.add(role, s, report.At, selected)
			spend.Add(s)
			builders[i].Add(s)
			if i == 0 {
				ownAll.Add(role, s)
				own.add(role, s, report.At, selected)
			}
		}
		report.Sessions[i].Own = builders[i].Totals()
	}
	for i := len(samples) - 1; i >= 0; i-- {
		row := &report.Sessions[i]
		row.Subtree = builders[i].Totals()
		if i > 0 {
			builders[0].Merge(row.Subtree)
		}
	}
	if len(report.TopChildren) != 0 {
		report.TopChildren[0] = report.Sessions[1]
	}
	w := windows.windows(all.Window())
	report.All, report.Last10m, report.Last60m, report.Recent = w.All, w.Last10m, w.Last60m, w.Recent
	report.Own = own.windows(ownAll.Window())
	report.CallsPerHour = float64(w.Recent.Totals.Calls) / selected.Hours()
	report.Spend = spend.Spend(report.Partial)
	return report
}

type usageProjectionFixture struct {
	t      *testing.T
	store  *localfile.Store
	reader *UsageReader
	seq    map[session.ID]int
}

func newUsageProjectionFixture(t *testing.T) *usageProjectionFixture {
	dir := t.TempDir()
	s, err := localfile.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenUsageReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	return &usageProjectionFixture{t, s, r, make(map[session.ID]int)}
}

func (f *usageProjectionFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}
func (f *usageProjectionFixture) create(id session.ID) {
	f.t.Helper()
	_, err := f.store.Create(f.t.Context(), id)
	f.must(err)
}
func (f *usageProjectionFixture) append(id session.ID, at time.Time, kind sessionstore.ItemKind, data any) int64 {
	f.t.Helper()
	// Write a canonical envelope so RecordedAt can cover midnight, old and
	// nonmonotonic observations independently of the test wall clock.
	f.seq[id]++
	line, err := json.Marshal(struct {
		Type string                           `json:"type"`
		Data struct{ Item sessionstore.Item } `json:"data"`
	}{Type: "item", Data: struct{ Item sessionstore.Item }{sessionstore.Item{Sequence: sessionstore.Sequence(f.seq[id]), RecordedAt: at, Kind: kind, Data: data}}})
	f.must(err)
	path, err := f.store.ResolveSessionPath(id)
	f.must(err)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	f.must(err)
	n, err := file.Write(append(line, '\n'))
	f.must(err)
	f.must(file.Close())
	return int64(n)
}
func (f *usageProjectionFixture) response(id session.ID, at time.Time, turn session.TurnID, provider, model string, value *float64, currency string, calls int) (usage.Sample, int64) {
	f.t.Helper()
	var charge *llm.Charge
	if currency != "" {
		charge = &llm.Charge{Currency: currency, BillingSource: "plan", Charged: value, List: value}
	}
	n := f.append(id, at, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: turn, Response: llm.Response{
		ID: fmt.Sprint(f.seq[id]), Provider: provider, Model: model, Usage: llm.Usage{Charge: charge},
	}})
	return usage.Sample{At: at, Provider: provider, Model: model, Calls: calls, Charge: charge}, n
}
func (f *usageProjectionFixture) activity(id session.ID, at time.Time, a llm.ActivityRecord) {
	f.t.Helper()
	f.append(id, at, sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &a})
}
func (f *usageProjectionFixture) read(root session.ID, now time.Time, since time.Duration) UsageReport {
	f.t.Helper()
	report, err := f.reader.Read(f.t.Context(), root, now, since)
	f.must(err)
	return report
}

func attachUsageChild(t *testing.T, f *usageProjectionFixture, root session.ID, handle operation.ID) {
	t.Helper()
	spec, err := NewSpec(Plan{Version: 1, Action: "start", ParentID: root, Template: "worker", Configuration: &Template{
		Workspace: t.TempDir(), Layer: "worker", Runtime: jsontext.Value(`{}`),
	}, Brief: BriefFields{BudgetSteps: 3}})
	f.must(err)
	raw, err := json.Marshal(spec)
	f.must(err)
	intent, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: string(handle), ToolName: "SubagentStart", Spec: raw}})
	f.must(err)
	f.must(f.store.AppendInput(t.Context(), root, inbox.Input{Kind: inbox.InputControl, ID: "start", Payload: intent}))
	f.seq[root]++
	op := operation.Operation{ID: handle, Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, ToolName: "SubagentStart", Status: operation.StatusReady}
	f.must(f.store.SaveOperation(t.Context(), root, op))
	op.Status = operation.StatusCompleted
	f.must(f.store.SaveOperation(t.Context(), root, op))
}

func TestReadSessionUsageSharesCursorsAndSkipsChargeReplay(t *testing.T) {
	f := newUsageProjectionFixture(t)
	const root session.ID = "root"
	child := ChildID(root, "child")
	worker := ChildID(child, "worker")
	f.create(root)
	f.create(child)
	attachUsageChild(t, f, root, "child")
	attachUsageChild(t, f, child, "worker")
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	// Old charges shared across sessions require replay for the full ledger.
	for _, id := range []session.ID{root, child} {
		f.response(id, now.Add(-48*time.Hour), "", "metered", "green", new(1.2), "USD", 1)
	}
	_, err := f.reader.ReadSpend(t.Context(), root, now)
	f.must(err)
	before := f.reader.MemorySnapshot().BytesRead.Report
	read := func() []SessionUsage {
		t.Helper()
		rows, err := f.reader.ReadSessionUsage(t.Context(), root, now)
		f.must(err)
		return rows
	}
	got := read()
	if len(got) != 3 || !got[0].Partial || !got[1].Partial || got[1].BudgetSteps != 3 || got[1].Subtree.Calls != 1 {
		t.Fatalf("missing worker not reflected: %+v", got)
	}
	if delta := f.reader.MemorySnapshot().BytesRead.Report - before; delta != 0 {
		t.Fatalf("session rows reread %d bytes of unchanged history", delta)
	}
	if want := f.read(root, now, time.Hour).Sessions; !reflect.DeepEqual(got, want) {
		t.Fatalf("partial rows = %+v, want %+v", got, want)
	}
	if f.reader.MemorySnapshot().BytesRead.Report == before {
		t.Fatal("fixture did not exercise historical charge replay")
	}
	f.create(worker)
	f.response(worker, now, "", "metered", "green", nil, "", 1)
	got = read()
	if len(got) != 3 || got[0].Partial || got[1].Subtree.Calls != 2 || got[2].BudgetSteps != 3 {
		t.Fatalf("worker not included in session totals: %+v", got)
	}
	if want := f.read(root, now, time.Hour).Sessions; !reflect.DeepEqual(got, want) {
		t.Fatalf("updated rows = %+v, want %+v", got, want)
	}
}

func TestUsageProjectionMatchesCanonicalOrderAndOldWindows(t *testing.T) {
	f := newUsageProjectionFixture(t)
	const root session.ID = "root"
	const handle operation.ID = "worker"
	child := ChildID(root, handle)
	f.create(root)
	f.create(child)
	attachUsageChild(t, f, root, handle)
	// Archive before the handcrafted response rows: the archive's location is
	// canonical, and all following reads should cross its durable index.
	moved, err := f.store.ArchiveChild(t.Context(), localfile.ArchiveEntry{ChildID: child, ParentID: root, OperationID: handle, Status: operation.StatusCompleted})
	f.must(err)
	if !moved {
		t.Fatal("child was not archived")
	}
	now := time.Date(2026, 11, 30, 2, 30, 0, 0, time.FixedZone("local", 9*3600))
	rows := make([][]usage.Sample, 2)
	put := func(i int, at time.Time, value *float64, currency string) int64 {
		id := root
		if i == 1 {
			id = child
		}
		s, n := f.response(id, at, "", "metered", "green", value, currency, 1)
		rows[i] = append(rows[i], s)
		return n
	}
	put(0, now.Add(-5*time.Hour), new(1e16), "USD")
	put(0, now.Add(-time.Minute), new(0.0), "EUR")
	put(0, now.Add(-10*time.Minute), nil, "")
	put(1, now.Add(-time.Hour), new(1.0), "USD")
	put(1, now.Add(-4*time.Hour), new(1.0), "USD") // appended later, still added second
	put(1, now.Add(time.Minute), nil, "USD")
	put(1, now.Add(-150*time.Minute), new(3.0), "GBP") // midnight, included in Today
	put(1, now.Add(-180*time.Minute), new(2.0), "GBP") // exactly at the rate cutoff
	check := func(now time.Time, since time.Duration) UsageReport {
		t.Helper()
		got := f.read(root, now, since)
		if len(got.Sessions) != 2 || len(got.TopChildren) != 1 || got.Partial || got.TopChildren[0].ID != child || got.TopChildren[0].Role != "worker" || got.TopChildren[0].BudgetSteps != 3 {
			t.Fatalf("tree = %+v", got.Sessions)
		}
		want := got
		want.Sessions = append([]SessionUsage(nil), got.Sessions...)
		want.TopChildren = append([]SessionUsage(nil), got.TopChildren...)
		want = referenceUsage(want, rows)
		actual, err := json.Marshal(got, json.Deterministic(true))
		f.must(err)
		expected, err := json.Marshal(want, json.Deterministic(true))
		f.must(err)
		if string(actual) != string(expected) {
			t.Fatalf("ledger differs from sample fold:\n got %s\nwant %s", actual, expected)
		}
		spend, err := f.reader.ReadSpend(t.Context(), root, now)
		f.must(err)
		if !reflect.DeepEqual(spend, want.Spend) {
			t.Fatalf("spend = %#v, want %#v", spend, want.Spend)
		}
		return got
	}
	got := check(now, time.Hour)
	if got.All.Totals.Calls != 8 || got.Last10m.Totals.Calls != 2 || got.Last60m.Totals.Calls != 3 || f.reader.MemorySnapshot().Samples != 6 {
		t.Fatalf("expected 8/2/3 calls and 6 retained samples, got %d/%d/%d slots=%d", got.All.Totals.Calls, got.Last10m.Totals.Calls, got.Last60m.Totals.Calls, f.reader.MemorySnapshot().Samples)
	}
	// The initial result and the cached aggregate have independent ownership.
	for _, charge := range got.All.Totals.Charges {
		if charge.Currency == "USD" && charge.Charged.Value != nil {
			*charge.Charged.Value = -1
		}
	}
	before := f.reader.MemorySnapshot().BytesRead.Report
	check(now.Add(time.Second), time.Hour)
	if bytes := f.reader.MemorySnapshot().BytesRead.Report - before; bytes != 0 {
		t.Fatalf("unchanged default report and Spend reread %d bytes", bytes)
	}
	appendBytes := put(0, now.Add(-time.Second), nil, "")
	check(now.Add(time.Second), time.Hour)
	if got := f.reader.MemorySnapshot().BytesRead.Report - before; got != appendBytes {
		t.Fatalf("non-charge append read %d B, want only %d B", got, appendBytes)
	}
	before = f.reader.MemorySnapshot().BytesRead.Report
	retained := f.reader.MemorySnapshot().Samples
	check(now, 6*time.Hour)
	if snap := f.reader.MemorySnapshot(); snap.BytesRead.Report <= before || snap.Samples != retained {
		t.Fatalf("arbitrary since changed permanent retention or failed to read old evidence: %+v, wanted %d samples and >%d bytes", snap, retained, before)
	}
	// Same instant, different local midnight (and backwards simulated time)
	// can refer to samples already pruned by a previous report.
	check(now.In(time.UTC).Add(-2*time.Hour), time.Hour)
}

func TestUsageProjectionReconcilesEveryLateClaudeStream(t *testing.T) {
	f := newUsageProjectionFixture(t)
	const id session.ID = "claude"
	f.create(id)
	now := time.Date(2026, 11, 30, 13, 0, 0, 0, time.UTC)
	f.append(id, now.Add(-10*time.Hour), sessionstore.ItemTurn, session.Turn{ID: "origin"})
	f.append(id, now.Add(-10*time.Hour), sessionstore.ItemTurn, session.Turn{ID: "next", ToolContinuation: "origin"})
	var streams []usage.Sample
	start := func(event, provider, model string, at time.Time, input *int64) {
		t.Helper()
		f.activity(id, now, llm.ActivityRecord{Kind: "claude_stream", ID: event, Provider: provider, Model: model, Reason: `{"event":"message_start"}`, StartedAt: at,
			RequestUsage: &llm.RequestUsage{Input: input}})
		streams = append(streams, usage.Sample{At: at, Provider: provider, Model: model, Calls: 1, Input: input})
	}
	start("origin/stream/4", "claude", "one", now.Add(-30*time.Hour), new(int64(100)))
	start("origin/stream/1", "claude", "two", now.Add(-20*time.Minute), nil)
	start("next/stream/7", "fallback", "other", now.Add(-5*time.Minute), new(int64(0)))
	start("other/stream/1", "claude", "one", now.Add(-time.Minute), new(int64(2)))
	check := func(expected []usage.Sample, count int) {
		t.Helper()
		got := f.read(id, now, time.Hour)
		want := got
		want.Sessions = append([]SessionUsage(nil), got.Sessions...)
		want = referenceUsage(want, [][]usage.Sample{expected})
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("reports differ: actual calls=%d expected=%d", got.All.Totals.Calls, want.All.Totals.Calls)
		}
		if actual := f.reader.MemorySnapshot().Samples; actual != count {
			t.Fatalf("retained %d samples, want %d", actual, count)
		}
	}
	check(streams, 3)
	response, _ := f.response(id, now, "next", "claude", "answer", new(0.0), "USD", 3)
	check([]usage.Sample{response, streams[3]}, 2)
	// Already reconciled IDs remain deduplicated; lower new IDs and requests
	// from another continuation are not dropped by a high-water mark.
	start("origin/stream/4", "claude", "one", now.Add(-30*time.Hour), new(int64(200)))
	start("origin/stream/2", "claude", "late", now.Add(-time.Minute), new(int64(3)))
	check([]usage.Sample{response, streams[3], streams[5]}, 3)
	latest, _ := f.response(id, now, "origin", "claude", "again", nil, "", 1)
	check([]usage.Sample{response, latest, streams[3]}, 3)
}

func TestUsageProjectionForkReplacementAndPartialSpend(t *testing.T) {
	f := newUsageProjectionFixture(t)
	const root, child = session.ID("root"), session.ID("fork-child")
	f.create(root)
	f.create(child)
	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	f.response(child, now.Add(-48*time.Hour), "", "inherited", "model", new(20.0), "GBP", 1)
	f.append(child, now.Add(-12*time.Hour), sessionstore.ItemFork, sessionstore.Fork{ParentID: root, PreviousTurnID: "previous"})
	f.response(child, now.Add(-8*time.Hour), "", "owned", "model", new(1.0), "JPY", 1)
	got := f.read(child, now, 24*time.Hour)
	if got.All.Totals.Calls != 1 || got.Recent.Totals.Calls != 1 || len(got.Spend) != 1 || got.Spend[0].Currency != "JPY" || *got.Spend[0].Today != 1 {
		t.Fatalf("fork usage = %+v", got)
	}
	f.create(child) // replace the inode under the cached Session ID
	f.seq[child] = 0
	f.response(child, now.Add(-24*time.Hour), "", "replacement", "model", new(2.0), "EUR", 1)
	got = f.read(child, now, time.Hour)
	if got.All.Totals.Calls != 1 || got.Recent.Totals.Calls != 0 || f.reader.MemorySnapshot().Samples != 0 || len(got.Spend) != 1 || got.Spend[0].Currency != "EUR" || *got.Spend[0].Today != 0 || *got.Spend[0].Hourly != 0 {
		t.Fatalf("replacement usage = %+v", got)
	}
	const handle operation.ID = "missing"
	attachUsageChild(t, f, root, handle)
	f.response(root, now.Add(-25*time.Hour), "", "metered", "model", new(1.0), "USD", 1)
	got = f.read(root, now, time.Hour)
	spend, err := f.reader.ReadSpend(t.Context(), root, now)
	f.must(err)
	if !got.Partial || !got.TopChildren[0].Partial || len(spend) != 1 || !reflect.DeepEqual(spend, got.Spend) || spend[0].Today != nil || spend[0].Hourly != nil || !spend[0].TodayPartial || !spend[0].RatePartial {
		t.Fatalf("partial usage = %t children=%+v spend=%+v", got.Partial, got.TopChildren, spend)
	}
}

func TestUsageProjectionAllowanceFallbackPreservesForecast(t *testing.T) {
	f := newUsageProjectionFixture(t)
	const id = "root"
	f.create(id)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	// Read the normal latest window first, then verify the history fallback
	// for a merge that supplies an earlier percent timestamp.
	window := func(point float64, at time.Time) llm.SubscriptionObservation {
		return llm.SubscriptionObservation{Provider: "codex", ObservedAt: at, SubscriptionUsage: llm.SubscriptionUsage{
			Window: "week", Status: "allowed", UsedPercent: new(point), WindowMinutes: new(int64(10080)), ResetsAt: now.Add(24 * time.Hour),
		}}
	}
	points := []llm.SubscriptionObservation{window(15, now.Add(-6*time.Hour)), window(22, now.Add(-5*time.Hour)), window(40, now)}
	for _, p := range points {
		f.activity(id, p.ObservedAt, llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: p.Provider, Subscription: []llm.SubscriptionUsage{p.SubscriptionUsage}})
	}
	got := f.read(id, now, time.Hour)
	if want := usage.Allowances(now, llm.SubscriptionObservations{points[2]}, points); !reflect.DeepEqual(got.Allowances, want) {
		t.Fatalf("allowances mismatch: got %+v want %+v", got.Allowances, want)
	}
	n := f.reader.nodes[id]
	entries := []usageEntry{{SessionUsage: SessionUsage{ID: id}, node: n}}
	old := llm.SubscriptionObservations{points[1]}
	before := f.reader.MemorySnapshot().BytesRead.Report
	forecast, err := f.reader.readAllowances(t.Context(), id, entries, old, now)
	f.must(err)
	if !n.history.NeedsReplay(old) || !reflect.DeepEqual(forecast, usage.Allowances(now, old, points)) {
		t.Fatalf("old forecast = %+v", forecast)
	}
	after := f.reader.MemorySnapshot().BytesRead.Report
	_, err = f.reader.readAllowances(t.Context(), id, entries, old, now)
	f.must(err)
	if after <= before || f.reader.MemorySnapshot().BytesRead.Report != after {
		t.Fatal("old allowance evidence should only be read once per unchanged prefix")
	}
}

func TestUsageReplyIsIndependentOfWorkingStream(t *testing.T) {
	f := newUsageProjectionFixture(t)
	const id session.ID = "reply-usage"
	f.create(id)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Minute)
	f.append(id, at, sessionstore.ItemHostRecord, sessionstore.HostRecord{
		Version: 1, Kind: "configuration", Configuration: jsontext.Value(`{"Provider":{"provider":"claude","model":{"id":"working"}}}`),
	})
	f.append(id, at, sessionstore.ItemTurn, session.Turn{ID: "working"})
	f.activity(id, at, llm.ActivityRecord{Kind: "claude_stream", ID: "working/stream/1", Provider: "claude", Model: "working",
		Reason: `{"event":"message_start"}`, StartedAt: at, RequestUsage: &llm.RequestUsage{Input: new(int64(25))}})
	reply := func(input inbox.ID, u *llm.Usage) {
		f.append(id, at, sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply,
			Reply: &sessionstore.Reply{InputID: input, Class: sessionstore.ReplyClassAnswer, Model: "answer", Text: "private", Usage: u}})
	}
	u := &llm.Usage{Provider: "opencode-go", InputTokens: 100, CachedInputTokens: 90, OutputTokens: 12, ReasoningTokens: 5,
		Charge: &llm.Charge{Currency: "USD", Charged: new(0.25)}}
	reply("q", u)
	reply("q", u) // replay of the same answer
	reply("not-measured", nil)
	before := f.read(id, now, time.Hour)
	if before.All.Totals.Calls != 2 || before.All.Totals.Input.Value == nil || *before.All.Totals.Input.Value != 125 {
		t.Fatalf("working stream or reply lost: %+v", before.All)
	}
	f.append(id, at, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: "working", Response: llm.Response{
		ID: "normal", Provider: "claude", Model: "working", Usage: llm.Usage{InputTokens: 27, OutputTokens: 8},
	}})
	reply("older", &llm.Usage{InputTokens: 11, OutputTokens: 3}) // no recorded provider
	report := f.read(id, now, time.Hour)
	for _, w := range []usage.Window{report.All, report.Last10m, report.Own.Last60m} {
		if w.Totals.Calls != 3 || w.Totals.Input.Value == nil || *w.Totals.Input.Value != 138 || w.Totals.Output.Value == nil || *w.Totals.Output.Value != 23 ||
			w.Totals.CacheRead.Value == nil || *w.Totals.CacheRead.Value != 90 || len(w.Totals.Charges) != 1 || w.Totals.Charges[0].Charged.Value == nil || *w.Totals.Charges[0].Charged.Value != 0.25 {
			t.Fatalf("bad reply totals %+v", w)
		}
		if len(w.ByModel) != 3 || w.ByModel[0].Provider != "" || w.ByModel[0].Model != "answer" ||
			w.ByModel[1].Provider != "claude" || w.ByModel[1].Calls != 1 || w.ByModel[2].Provider != "opencode-go" || w.ByModel[2].Model != "answer" {
			t.Fatalf("wrong provider or model attribution %+v", w.ByModel)
		}
	}
	tally, err := f.reader.tally(t.Context(), id, "")
	f.must(err)
	if tally.count != 1 || tally.providers["claude"] != 1 || len(tally.providers) != 1 {
		t.Fatalf("reply changed the working budget: %+v", tally)
	}
	// Re-read the same cursor, then force a window replay from the log.
	if again := f.read(id, now, time.Hour); !reflect.DeepEqual(again, report) {
		t.Fatal("reply counted again on an unchanged cursor")
	}
	if later := f.read(id, now.Add(48*time.Hour), 72*time.Hour); later.All.Totals.Calls != 3 || later.Last10m.Totals.Calls != 0 || later.Recent.Totals.Calls != 3 {
		t.Fatalf("reply replay changed totals %+v", later.All)
	}
	_, _, err = f.store.ReadUsage(t.Context(), id, localfile.UsageCursor{}, nil, func(row localfile.UsageRecord) {
		if h := row.Host; h != nil && h.Reply != nil && h.Reply.Text != "" {
			t.Error("reply text entered the usage projection")
		}
	})
	f.must(err)
}
