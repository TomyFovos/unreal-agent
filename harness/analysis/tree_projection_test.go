package analysis

import (
	"bytes"
	"crypto/sha256"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

// Based on the old all-history reader at f13bc0c, plus per-phase non-read input and output,
// marked message counts and shares,
// after fixing ObservedAt to the report clock. Include private dashboard
// evidence separately because Encode intentionally omits it from export.
func checkAnalysisGolden(t *testing.T, data TreeData, wantJSON, wantMarkdown, wantDashboard string) {
	t.Helper()
	checkAnalysisExportDigest(t, data.Report, "json", wantJSON)
	checkAnalysisExportDigest(t, data.Report, "markdown", wantMarkdown)
	var questions []string
	for _, e := range data.Report.Timeline {
		questions = append(questions, e.Question)
	}
	d := data.Report.Dashboard
	extra, err := json.Marshal(struct {
		Dashboard     *Dashboard
		Questions     []string
		Subscription  llm.SubscriptionObservations
		OpenLimit     time.Time
		OpenApprovals map[string]time.Time
	}{d, questions, data.Subscription, d.Wall.openLimit, d.Wall.openApprovals}, json.Deterministic(true), jsonv1.FormatDurationAsNano(true))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(extra)); got != wantDashboard {
		t.Fatalf("dashboard, questions or allowance evidence changed: sha256 %s, want %s\n%s", got, wantDashboard, extra)
	}
}

func checkAnalysisExportDigest(t *testing.T, r Report, format, want string) {
	t.Helper()
	b, err := Encode(r, format)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(b)); got != want {
		t.Fatalf("%s export changed: %d bytes, sha256 %s, want %s", format, len(b), got, want)
	}
}

func TestProjectedTreeMatchesArchivedWorkerTree(t *testing.T) {
	dir := t.TempDir()
	fixture := testsession.WriteWorkerTierTree(t, dir)
	store, err := localfile.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if moved, err := store.ArchiveChild(t.Context(), localfile.ArchiveEntry{ChildID: fixture.Lead, ParentID: "main", OperationID: "lead-start", Status: operation.StatusCompleted}); err != nil || !moved {
		t.Fatal("archive fixture", moved, err)
	}
	data, err := NewTreeReader(dir).ReadExport(t.Context(), "main", fixture.At.Add(time.Hour), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkAnalysisGolden(t, data,
		"a1c8258d0ea7f9fbf4ff5178c54c29a4889f2d70bdff35fb7d00afcd6ba6b3d0",
		"e6f319a995ba0191e98c99647af8b61695d7284011d5e2deeade0a21a3fdee4c",
		"39846a833357030d6310d8b4d9031f40ae5fd045563fb43a813593c546b1f5ac")
}

func TestProjectedTreePreservesPageReceiptTimingAndTimeline(t *testing.T) {
	const id = "main"
	start := time.Unix(1800000000, 0).UTC()
	at := func(second int) time.Time { return start.Add(time.Duration(second) * time.Second) }
	header := session.Session{ID: id, CreatedAt: start}
	n := NewTreeNode(id, true)
	n.Reset(header)
	var seq sessionstore.Sequence
	add := func(at time.Time, data any) {
		seq++
		n.Apply(sessionstore.Item{Sequence: seq, RecordedAt: at, Data: data})
	}
	op := func(v operation.Operation, status operation.Status) operation.Operation {
		v.Status = status
		n.Operation(v)
		return v
	}
	activity := func(a llm.ActivityRecord) sessionstore.HostRecord {
		return sessionstore.HostRecord{Kind: sessionstore.HostActivity, Activity: &a}
	}
	receipt := func(at time.Time, call string, waiting []operation.ID, ops ...operation.Operation) {
		add(at, sessionstore.ToolCallStatus{TurnID: "turn", CallID: call, Status: tool.CallStatus{WaitingFor: waiting}, Operations: ops})
	}
	add(at(0), sessionstore.HostRecord{Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"claude-code","model":{"id":"opus"}}}`)})
	add(at(1), sessionstore.HostRecord{Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{Kind: sessionstore.ContextWindowBoundary,
		Window: &sessionstore.WindowBoundary{Causes: []string{"threshold"}, ThresholdTokens: 1000, Estimator: "fixture", L2Tokens: 70, Tail: &sessionstore.WindowTail{Tokens: 20}}}})
	add(at(2), session.Turn{ID: "turn", ContextStrategy: contextengine.WindowThreeLayer})
	add(at(3), activity(llm.ActivityRecord{Kind: "claude_stream", ID: "turn/stream/1", Provider: "claude-code", Model: "opus", Reason: `{"event":"message_start"}`, RequestUsage: &llm.RequestUsage{Input: new(int64(100)), Read: new(int64(10)), Write: new(int64(20))}}))
	bash := func(id string) llm.Item {
		return llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: id, Name: "Bash"}}
	}
	add(at(4), sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{Model: "opus", Provider: "claude-code", Usage: llm.Usage{InputTokens: 100, CachedInputTokens: 10, CacheWriteInputTokens: 20, OutputTokens: 12},
		Output: []llm.Item{bash("a"), bash("b"), bash("c")}}})
	spec, err := operation.NewShellSpec(operation.ShellInput{Command: "unreal-agent subagent wait", Shell: "/bin/sh", Directory: t.TempDir()}, t.TempDir(), 1024)
	if err != nil {
		t.Fatal(err)
	}
	a := op(operation.Operation{ID: "a", ToolName: "Bash", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength}, operation.StatusReady)
	b := op(operation.Operation{ID: "b", ToolName: "Bash"}, operation.StatusReady)
	c := op(operation.Operation{ID: "c", ToolName: "Bash"}, operation.StatusReady)
	receipt(at(5), "a", []operation.ID{a.ID}, a)
	receipt(at(5), "b", []operation.ID{b.ID}, b)
	receipt(at(5), "c", []operation.ID{c.ID}, c)
	add(at(5), activity(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", ID: "turn", Model: "opus",
		Subscription: []llm.SubscriptionUsage{{Window: "five_hour", Status: "rejected", UsedPercent: new(75.0), ResetsAt: at(3600)}}}))
	add(at(6), sessionstore.HostRecord{Kind: sessionstore.HostApproval, Approval: &permission.Approval{Request: permission.Pending{ID: "pending"}}})
	add(at(6), activity(llm.ActivityRecord{Kind: "usage_limit_wait", StartedAt: at(6), RetryAt: at(3600)}))
	q, err := contextstate.NewEvent("note:test", contextstate.QuestionChanged, contextstate.Question{Status: contextstate.QuestionOpen, FirstLine: "【要確認】fixture question"})
	if err != nil {
		t.Fatal(err)
	}
	add(at(6), q)
	for seq < 256 { // historical page boundary
		add(at(7), nil)
	}
	// The most recent checkpoint for a is terminal, but no new status item
	// embeds it. b remains live in the first observation. c's terminal
	// receipt creates no duplicate event because page two starts at latest.
	_ = op(a, operation.StatusCompleted)
	c = op(c, operation.StatusCanceled)
	receipt(at(9), "a", []operation.ID{a.ID})
	receipt(at(9), "b", []operation.ID{b.ID})
	receipt(at(9), "c", []operation.ID{c.ID}, c)
	add(at(9), activity(llm.ActivityRecord{Kind: "host_start", Revision: "fixture"}))
	compare := func(wantJSON, wantMarkdown, wantDashboard string) Report {
		n.Observe(NodeObservation{Observed: true, Facts: &sessionstore.ContextFacts{Through: n.after}, LiveUsageRetryAt: at(3700)})
		projected := ProjectedTree([]*TreeNode{n}, at(30), false)
		report := projected.Report(at(30), []viewer.Row{{ID: id, Runtime: viewer.RuntimeRunning}})
		checkAnalysisGolden(t, TreeData{Report: report, Subscription: projected.SubscriptionObservations()}, wantJSON, wantMarkdown, wantDashboard)
		return report
	}
	first := compare(
		"4b2099455e9a30c1ea109b5210cfc94386171ecff87c4f952cdb9ca70dfcc9e0",
		"95bacd7d655d9bc64efaf541a873fefd6686263457a4080b74e236d8a3fcd9f7",
		"d3e0e27b8cfdba946bdf125eef4c59d160857f49456a190a857c2ec24478722a")
	if first.Tools.Completed != 1 || first.Tools.Unresolved != 1 || first.Tools.Canceled != 1 || first.Tools.Elapsed.Value != 10*time.Second || !first.Tools.ElapsedPartial {
		t.Fatalf("page two lost checkpoint-only elapsed or invented a duration: %+v", first.Tools)
	}
	var kinds []string
	for _, e := range first.Timeline {
		if e.At.Equal(at(5)) {
			kinds = append(kinds, e.Kind)
		}
		if e.Kind == "operation canceled" {
			t.Fatal("duplicate terminal timeline event after full latest on page two")
		}
	}
	if !slices.Equal(kinds, []string{"operation ready", "tool status", "operation ready", "tool status", "operation ready", "tool status", llm.ActivitySubscriptionUsage}) {
		t.Fatal("same-timestamp receipt event order:", kinds)
	}
	if first.Dashboard.Wall.openApprovals["pending"] != at(6) || first.Dashboard.Wall.openLimit != at(6) || first.UsageRetryAt != at(3700) || len(first.Dashboard.Context.Boundaries) != 1 {
		t.Fatal("lost pending wall/context evidence")
	}
	b = op(b, operation.StatusCompleted)
	receipt(at(10), "b", []operation.ID{b.ID}) // latest on the previous observation was still ready
	second := compare(
		"2cb15172f06669d88fc4d2232c3f4858148871be2d0b7acde51bb4b14db096f7",
		"af5ecf788654bff1b7c1827dd473f833705234a769bfad32aee92813e9fd8ac9",
		"246c9c7d3a8876e27b260279e35585e25f252badabd0fb3cf635509fd154be82")
	if second.Tools.Completed != 2 || !second.Tools.ElapsedPartial || second.Tools.Elapsed.Value != first.Tools.Elapsed.Value {
		t.Fatalf("checkpoint manufactured receipt timing on first appended page: %+v", second.Tools)
	}
	if n.acc.treeReceipts.receipts != nil || n.acc.treeReceipts.before != nil {
		t.Fatal("the batch kept obsolete receipt evidence after publishing")
	}
}

func TestProjectedTreeDiscardsPayloadAndRootOnlyChildData(t *testing.T) {
	const marker = "fixture-extra-payload-unused-by-analysis"
	at := time.Unix(1800000000, 0).UTC()
	raw := []byte(`{"extra":"` + strings.Repeat(marker, 64) + `"}`)
	for _, root := range []bool{false, true} {
		t.Run(map[bool]string{true: "root", false: "child"}[root], func(t *testing.T) {
			n := NewTreeNode("s", root)
			n.Reset(session.Session{ID: "s", CreatedAt: at})
			var seq sessionstore.Sequence
			add := func(data any) {
				seq++
				n.Apply(sessionstore.Item{Sequence: seq, RecordedAt: at.Add(time.Duration(seq) * time.Second), Data: data})
			}
			choice := &sessionstore.RuntimeSelection{Provider: "claude-code", Model: "opus", Binding: string(raw), Revision: 1}
			add(sessionstore.HostRecord{Kind: sessionstore.HostRuntimeApplied, Selection: choice})
			add(session.Turn{ID: "turn", RuntimeRevision: 1})
			usage := &llm.Usage{Raw: raw}
			add(sessionstore.HostRecord{Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: "claude_usage", ID: "turn", Provider: "claude-code", Model: "opus", Usage: usage}})
			add(sessionstore.HostRecord{Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: "child_start", ID: "fork", Usage: usage}})
			add(sessionstore.HostRecord{Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{Kind: "provider_conversation", Conversation: &llm.ConversationRecord{Compacted: true, Usage: usage}}})
			prev := []record.Locator{record.Locator(marker)}
			add(sessionstore.HostRecord{Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{Kind: sessionstore.ContextWindowBoundary,
				Window: &sessionstore.WindowBoundary{Tail: &sessionstore.WindowTail{Previous: &prev}}}})
			add(sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{Provider: "claude-code", Model: "opus", Output: []llm.Item{
				{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "call", Name: "Bash", Arguments: string(raw)}},
			}}})
			op := operation.Operation{ID: "bash", ToolName: "Bash", Status: operation.StatusFailed, State: raw}
			n.Operation(op)
			add(sessionstore.ToolCallStatus{TurnID: "turn", CallID: "call", Operations: []operation.Operation{op},
				Status: tool.CallStatus{WaitingFor: []operation.ID{op.ID}, OriginalError: raw, AcceptedResult: &llm.ToolResult{Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: marker}}}}})
			n.Observe(NodeObservation{Observed: true, Selection: choice, Facts: &sessionstore.ContextFacts{Through: seq}})
			if n.acc.active.Binding != "" || n.selection.Binding != "" || n.acc.context.window().boundary.Tail.Previous != nil || !n.acc.context.window().previousTail {
				t.Fatal("retained input blobs or lost context coverage")
			}
			if root {
				r := ProjectedTree([]*TreeNode{n}, at, false).Report(at, nil)
				encoded, err := Encode(r, "json")
				if err != nil || bytes.Contains(encoded, []byte(marker)) || len(r.Turns) != 1 || r.Tools.Failed != 1 || len(r.Activities) != 2 || len(r.Compactions) != 1 {
					t.Fatal("unsafe or incomplete root report", err, len(r.Activities), len(r.Compactions), r.Tools)
				}
			} else if len(n.acc.turns)+len(n.acc.events)+len(n.acc.compactions) != 0 || len(n.acc.activities) != 1 {
				t.Fatal("child retained root-only report data")
			}
			samples := n.acc.usageSamples("worker")
			if len(samples) != 2 || !samples[0].Usage.Known || samples[0].Usage.Input != 0 || samples[0].Usage.Partial {
				t.Fatal("reported zeroes became unknown after dropping raw usage:", samples)
			}
			b, err := json.Marshal(n.acc.activities)
			if err != nil || bytes.Contains(b, []byte(marker)) || len(usage.Raw) != len(raw) {
				t.Fatal("projection leaked payload or modified input")
			}
			n.Reset(session.Session{ID: "s", CreatedAt: at.Add(time.Hour)})
			if n.after != 0 || len(n.acc.operations) != 0 || len(n.acc.metrics.requests) != 0 || n.facts != nil || n.acc.childOnly == root {
				t.Fatal("reset retained stale state or changed root/child mode")
			}
		})
	}
}
