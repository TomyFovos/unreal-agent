package analysis

import (
	"bytes"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestAnalysisScreenWireOmitsUnselectedValues(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	d := TreeData{Report: Report{Session: "main", At: now, Tree: &TreeReport{Partial: true,
		ContextMeasurements: &ContextMeasurements{ActivePolicies: []ContextRoutePolicy{{Provider: "p"}},
			Totals: ContextScope{Subscription: []ContextSubscription{{Window: "weekly", At: now}}}}},
		Turns: []Turn{{Number: 5}}, Timeline: []Event{{Kind: "question", Question: "detail", At: now}},
		Dashboard: &Dashboard{Usage: []UsageSample{{Session: "main", Role: "main", At: now, Usage: viewer.Usage{Known: true, Input: 10}}},
			Wall: WallSignal{Start: now.Add(-time.Hour)}, Tools: []ToolSample{{Name: "Bash", End: now, Result: "completed"}}}}}
	for _, tc := range []struct {
		view   viewer.AnalysisView
		want   []string
		absent []string
	}{
		{viewer.AnalysisView{View: "Time", Raw: true}, []string{`"Timeline"`, `"Questions"`}, []string{`"Wall"`, `"Usage"`, `"Turns"`}},
		{viewer.AnalysisView{View: "Time"}, []string{`"Wall"`}, []string{`"Timeline"`, `"Questions"`, `"Turns"`}},
		{viewer.AnalysisView{View: "Turns"}, []string{`"Turns"`}, []string{`"Timeline"`, `"Wall"`, `"Tools"`}},
		{viewer.AnalysisView{View: "Overview"}, []string{`"Usage"`}, []string{`"Tools"`, `"Timeline"`, `"Turns"`, `"Wall"`, `"Bash"`}},
		{viewer.AnalysisView{View: "Context"}, []string{`"ActivePolicies"`}, []string{`"Subscription"`, `"Timeline"`, `"Turns"`}},
		{viewer.AnalysisView{View: SubscriptionUsageView}, []string{`"weekly"`}, []string{`"ActivePolicies"`, `"Timeline"`, `"Turns"`}},
	} {
		b, err := json.Marshal(d.Screen(tc.view))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range tc.want {
			if !bytes.Contains(b, []byte(want)) {
				t.Errorf("%+v missing %s: %s", tc.view, want, b)
			}
		}
		for _, key := range tc.absent {
			if bytes.Contains(b, []byte(key)) {
				t.Errorf("%+v sent unused %s: %s", tc.view, key, b)
			}
		}
		var got TreeData
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if got.Report.Session != d.Report.Session || !got.Report.Tree.Partial {
			t.Fatal("selected projection lost common fields", got.Report.Tree)
		}
	}
}
