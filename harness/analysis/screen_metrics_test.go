package analysis

import (
	"archive/zip"
	"bytes"
	"encoding/json/v2"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestCallAveragesExcludeUnknownPairs(t *testing.T) {
	var c CallGroup
	c.observe(true, new(int64(500)), new(int64(400)))
	c.observe(true, new(int64(250)), new(int64(50)))
	c.observe(true, new(int64(5000)), nil)
	c.observe(false, new(int64(200)), new(int64(10)))
	if c.Total != 3 || c.Pairs != 2 || c.NonRead != 300 || c.Inputs != 3 || c.Input != 5750 || c.Missing != 1 {
		t.Fatal(c)
	}
}
func TestConcurrentWorkUnionsOnlyObservedSpans(t *testing.T) {
	t0 := time.Unix(1950000000, 0).UTC()
	at := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Second) }
	wait, busy := ConcurrentWork([]TimeSpan{{at(1), at(100), TimeChildren}, {at(100), at(180), TimeModel}}, []TimeSpan{{at(2), at(62), TimeTools}, {at(2), at(62), TimeTools}, {at(45), at(80), TimeModel}, {at(80), at(95), TimeUnattributed}, {at(99), at(160), TimeTools}}, at(10), at(120))
	if wait != 90*time.Second || busy != 71*time.Second {
		t.Fatal(wait, busy)
	}
}
func TestAllowanceCyclesPreserveFullObservedWindow(t *testing.T) {
	now := time.Unix(1950000000, 0).UTC()
	next, prev := now.Add(time.Hour), now.Add(-4*time.Hour)
	r := Report{At: now, ContextMeasurements: &ContextMeasurements{}}
	add := func(at time.Time, end *time.Time, used *float64) {
		r.ContextMeasurements.Totals.Subscription = append(r.ContextMeasurements.Totals.Subscription, ContextSubscription{At: at, ContextDimensions: ContextDimensions{Provider: "p"}, Window: "primary", ResetsAt: end, UsedPercent: ContextNumber{Value: used}})
	}
	add(now.Add(-5*time.Hour), &prev, new(92.0))
	add(prev.Add(time.Minute), &next, new(32.0))
	add(now.Add(-time.Hour), &next, nil)
	add(now, &next, new(25.0))
	add(now.Add(time.Minute), &next, new(50.0))
	got := r.AllowanceCycles(SubscriptionWindow{SubscriptionObservation: llm.SubscriptionObservation{Provider: "p", SubscriptionUsage: llm.SubscriptionUsage{Window: "primary"}}})
	if len(got) != 2 || len(got[0].Samples) != 3 || got[0].Samples[1].Known || got[0].Samples[0].Value != 32 || got[0].Samples[2].Value != 25 {
		t.Fatal(got)
	}
}
func comparisonFixture() Report {
	now := time.Unix(1950000000, 0).UTC()
	at := func(n int) time.Time { return now.Add(time.Duration(n) * time.Minute) }
	p := ModelKey{Provider: "private-sentinel", Model: "secret-model", Effort: "high"}
	other := ModelKey{Model: "alias"}
	periods := []RoleInterval{{ID: "first", Start: at(0), End: at(2), Closed: true, ModelKey: p}, {ID: "second", Start: at(2), End: at(4), Closed: true, ModelKey: other}, {ID: "third", Start: at(4), ModelKey: p}}
	usage := func(n int64) viewer.Usage { return viewer.Usage{Known: true, Input: n, CachedInput: n / 2, Output: 3} }
	a := &OrchestrationReport{Actors: []Executor{
		{ID: "secret-actor", Periods: periods, Records: []Execution{{ModelKey: p, At: at(1), Period: "first", Usage: usage(10)}, {ModelKey: p, At: at(4), Period: "third", Usage: usage(20)}, {ModelKey: p, At: at(4), Inherited: true, Usage: usage(10000)}}},
		{ID: "child", Parent: "secret-actor", Records: []Execution{{ModelKey: p, Kind: "aggregate", At: at(2), Usage: usage(100)}}},
		{ID: "grandchild", Parent: "child", Records: []Execution{{ModelKey: p, At: at(3), Usage: usage(200)}}},
		{ID: "unknown", Records: []Execution{{Usage: usage(300)}}},
	}}
	w := &WorkLinks{Attempts: []WorkAttempt{{Attempt: "a", Child: "child", Work: "secret-job", OriginInterval: "first", Ordered: at(1), Finished: at(4), Outcome: "completed", ChangedPaths: []string{"/home/private"}},
		{Attempt: "b", Child: "grandchild", Work: "inner", ParentAttempt: "a", OriginInterval: "first", Ordered: at(2), Finished: at(3), Check: "passed"}}}
	return Report{Tree: &TreeReport{Work: w, Orchestration: a}, At: at(6)}
}
func TestTeamPeriodsKeepDistinctOrdersAndCrossings(t *testing.T) {
	r := comparisonFixture()
	got := TeamPeriods(r.Tree.Orchestration, r.Tree.Work)
	if len(got) != 4 || got[0].ByOrder.Input != 300 || got[0].ByTime.Input != 300 || got[1].ByOrder.Input != 310 || got[1].Own.Input != 10 || got[1].CarriedOut.Input != 300 || got[2].ByTime.Input != 300 || got[2].CarriedIn.Input != 300 || got[3].ByTime.Input != 20 {
		t.Fatal(got)
	}
}
func TestScopedBundleAliasesEveryReference(t *testing.T) {
	r := comparisonFixture()
	for _, tc := range []struct {
		kind, id string
		n        int
	}{{"all", "", 5}, {"order", "first", 3}, {"configuration", "first", 4}, {"observed", "second", 2}, {"work", "secret-job", 2}, {"time", "", 1}} {
		t.Run(tc.kind, func(t *testing.T) {
			r.BundleScope = BundleScope{Kind: tc.kind, ID: tc.id}
			if tc.kind == "time" {
				r.BundleScope.Start = r.At.Add(-2 * time.Minute)
				r.BundleScope.End = r.At
			}
			data, err := Encode(r, "Bundle")
			if err != nil {
				t.Fatal(err)
			}
			zipFile, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			if len(zipFile.File) != 3 {
				t.Fatal("expected three files")
			}
			var rows bundleRows
			for _, file := range zipFile.File {
				f, err := file.Open()
				if err != nil {
					t.Fatal(err)
				}
				contents, err := io.ReadAll(f)
				f.Close()
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range []string{"private-sentinel", "secret-", "/home/private", "grandchild"} {
					if strings.Contains(string(contents), v) {
						t.Fatal("raw label in", file.Name)
					}
				}
				if file.Name == "details.json" {
					if err := json.Unmarshal(contents, &rows); err != nil {
						t.Fatal(err)
					}
				}
			}
			if len(rows.Executions) != tc.n {
				t.Fatalf("got %d rows, expected %d", len(rows.Executions), tc.n)
			}
			if tc.kind == "work" && (len(rows.Attempts) != 2 || rows.Executions[0].Attempt != rows.Attempts[0].ID || rows.Executions[0].Provider != rows.Executions[1].Provider) {
				t.Fatal("lost relationship")
			}
		})
	}
	r.BundleScope = BundleScope{Kind: "work", ID: "unknown"}
	if _, err := Encode(r, "Bundle"); err == nil {
		t.Fatal("unknown scope silently widened")
	}
}
