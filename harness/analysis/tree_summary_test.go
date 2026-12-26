package analysis

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

// Each summary version's fingerprint of the stored and projected types, and
// the digest of the worker tier fixture's summaries. When either changes,
// increment summaryVersion and add its row; keep the earlier rows. Replace
// the current row only when this test's fixture itself changed.
var summaryVersions = map[int]struct{ types, summaries string }{
	9: {"910f87b751820156f12220ede89b806cbd7e0372aa5de42f96aaae6505b9b9d0", "8f77e256ccfb4e7c4074156fb42d813f11ae9acb7a8e1596af811da77f78c502"},
	8: {"7d162ccffa1c0d988adb5e5ae6f42cbbd37d7587e7c88498eeeab692a32a9b3f", "4c50a825b46f19aee6160f09735897fc0c28decf9a691f39b6b9d289a2fcbd9d"},
	7: {"48c6da63f9804bdf8b73ac7a8c5c2968837a298e8fd395735ac57579a26e6f4b", "7f2d07cd11a5f197957664eb2fcc6e0c96520db897f15a84bee58ef22e50f06f"},
	6: {"8642f5e7cbbf9484080f54912ce296e712db28066fb3c5447f5331b6dd43ea3d", "3e679bb694f321e05f86e8929c2533ca8cbeda6e02d43c8ee023109d68553059"},
	5: {"274ac80d425d0214f8d97744afe0d3aee7bd4feeb5fd33fcad94631a2d0e3bdb", "7925731aaa1a2e9b6b8e12b80b39db0b947de318e84da503f18f75f6fa87f909"},
	4: {"005e859bfce784a46d3d370483f9eeff5d22089e50efcdd6b8b7c3a9da404660", "5b289d0c65606526814757eb936337c161dc41a12488e0135d414dce50bc0ce3"},
	1: {"7e745d49a1b9ec914e50c0f9fa844be6802cd78a49be7b9f74b995d305ec2f76", "0e33fb630afe240af2227cd021a54f17f075ee36af267d1ba0b9df3db71b84da"},
	2: {"bafd93d36c2131e11cab0e0d54489c9601f12d06bd6fd6ed6e738df8c7379055", "3126ce14176ede72415e3b0373d3fc25b6d207ed3bdd5003fb8e704ef330e1ad"},
	3: {"005e859bfce784a46d3d370483f9eeff5d22089e50efcdd6b8b7c3a9da404660", "7057b314ae5f9f70ebba8bc765f05bac245fb2a3b3cef7211f1b0af7fcd76c72"},
}

// The parent status of each settled worker in the worker tier fixture.
var workerTierStatus = map[string]operation.Status{"flash-first": operation.StatusCompleted, "qwen-archived": operation.StatusCompleted,
	"flash-rework": operation.StatusCompleted, "qwen-no-timing": operation.StatusCompleted, "flash-failed": operation.StatusFailed,
	"qwen-canceled": operation.StatusCanceled}

type summaryTree struct {
	dir     string
	store   *localfile.Store
	fixture testsession.WorkerTierFixture
	now     time.Time
}

func newSummaryTree(t *testing.T) summaryTree {
	t.Helper()
	dir := t.TempDir()
	f := testsession.WriteWorkerTierTree(t, dir)
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	return summaryTree{dir: dir, store: store, fixture: f, now: f.At.Add(time.Hour)}
}

// archive moves the lead's workers, if asked, and then the lead, as their
// parents do once they settle. It returns the moved children.
func (s summaryTree) archive(t *testing.T, workers bool) []session.ID {
	t.Helper()
	var ids []session.ID
	move := func(e localfile.ArchiveEntry) {
		if moved, err := s.store.ArchiveChild(t.Context(), e); err != nil || !moved {
			t.Fatalf("archive %s: moved=%t, error=%v", e.ChildID, moved, err)
		}
		ids = append(ids, e.ChildID)
	}
	if workers {
		for _, handle := range slices.Sorted(maps.Keys(s.fixture.Workers)) {
			move(localfile.ArchiveEntry{ChildID: s.fixture.Workers[handle], ParentID: s.fixture.Lead, OperationID: operation.ID(handle), Status: workerTierStatus[handle]})
		}
	}
	move(localfile.ArchiveEntry{ChildID: s.fixture.Lead, ParentID: "main", OperationID: "lead-start", Status: operation.StatusCompleted})
	return ids
}

// addHistory appends a later turn with the record kinds that a finished
// child's report reads beyond the fixture's: context windows, requests and
// questions, tool calls with receipts and checkpoints, automatic permission,
// native tools, usage, subscription windows and a provider failure.
func (s summaryTree) addHistory(t *testing.T, id session.ID) {
	t.Helper()
	ctx := t.Context()
	hostRecord := func(r sessionstore.HostRecord) {
		r.Version = 1
		checkTreeReaderFixture(t, s.store.AppendHostRecord(ctx, id, r))
	}
	activity := func(a llm.ActivityRecord) {
		hostRecord(sessionstore.HostRecord{Kind: sessionstore.HostActivity, Activity: &a})
	}
	hostRecord(sessionstore.HostRecord{Kind: sessionstore.HostContext, Context: &sessionstore.ContextRecord{Kind: sessionstore.ContextWindowBoundary,
		Window: &sessionstore.WindowBoundary{Causes: []string{"threshold"}, ThresholdTokens: 1000, Estimator: "fixture", L2Tokens: 70, Tail: &sessionstore.WindowTail{Tokens: 20}}}})
	checkTreeReaderFixture(t, s.store.AppendTurn(ctx, id, session.Turn{ID: "more", PreviousTurnID: "turn", Type: session.TurnRegular, ContextStrategy: contextengine.WindowThreeLayer}))
	activity(llm.ActivityRecord{Kind: "claude_stream", ID: "more/stream/1", Provider: "claude-code", Model: "opus", Reason: `{"event":"message_start"}`,
		RequestUsage: &llm.RequestUsage{Input: new(int64(100)), Read: new(int64(10)), Write: new(int64(20))}})
	bash := func(call string) llm.Item {
		return llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: call, Name: "Bash"}}
	}
	checkTreeReaderFixture(t, s.store.AppendModelResponse(ctx, id, sessionstore.ModelResponse{TurnID: "more", Response: llm.Response{Provider: "claude-code", Model: "opus",
		Usage: llm.Usage{InputTokens: 100, CachedInputTokens: 10, CacheWriteInputTokens: 20, OutputTokens: 12}, Output: []llm.Item{bash("a"), bash("b")}}}))
	spec, err := operation.NewShellSpec(operation.ShellInput{Command: "true", Shell: "/bin/sh", Directory: s.dir}, s.dir, 1024)
	checkTreeReaderFixture(t, err)
	shell := operation.Operation{ToolName: "Bash", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusReady}
	ops := []operation.Operation{shell, shell}
	ops[0].ID, ops[0].Permission = "a", &permission.Decision{State: "full_access"}
	ops[1].ID = "b"
	for _, op := range ops {
		checkTreeReaderFixture(t, s.store.AppendToolCallStatus(ctx, id, sessionstore.ToolCallStatus{TurnID: "more", CallID: string(op.ID),
			Status: tool.CallStatus{WaitingFor: []operation.ID{op.ID}}, Operations: []operation.Operation{op}}))
	}
	q, err := contextstate.NewEvent("note:summary", contextstate.QuestionChanged, contextstate.Question{Status: contextstate.QuestionOpen, FirstLine: "【要確認】fixture question"})
	checkTreeReaderFixture(t, err)
	_, err = s.store.AppendContextEvent(ctx, id, q)
	checkTreeReaderFixture(t, err)
	started := time.Now().UTC()
	activity(llm.ActivityRecord{Kind: "native_bash", ID: "a", StartedAt: started, EndedAt: started.Add(time.Second)})
	for _, op := range ops {
		op.Status = operation.StatusCompleted
		checkTreeReaderFixture(t, s.store.SaveOperation(ctx, id, op))
	}
	activity(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", ID: "more", Model: "opus",
		Subscription: []llm.SubscriptionUsage{{Window: "five_hour", Status: "allowed", UsedPercent: new(40.0), ResetsAt: s.now.Add(time.Hour)}}})
	activity(llm.ActivityRecord{Kind: "claude_usage", ID: "more", Provider: "claude-code", Model: "opus", EndedAt: started.Add(2 * time.Second),
		Usage: &llm.Usage{InputTokens: 5, OutputTokens: 6, Raw: []byte(`{"fixture":1}`)}})
	checkTreeReaderFixture(t, s.store.AppendTurn(ctx, id, session.Turn{ID: "failed", PreviousTurnID: "more", Type: session.TurnRegular, ContextStrategy: contextengine.WindowThreeLayer}))
	checkTreeReaderFixture(t, s.store.AppendModelResponse(ctx, id, sessionstore.ModelResponse{TurnID: "failed", Response: llm.Response{Provider: "claude-code", Model: "opus",
		Failure: &llm.Failure{Code: "overloaded", Message: "fixture"}}}))
}

func (s summaryTree) read(t *testing.T, r *TreeReader) TreeData {
	t.Helper()
	data, err := r.Read(t.Context(), "main", s.now, nil, nil)
	checkTreeReaderFixture(t, err)
	return data
}

// fresh reads the tree as the first analysis of a newly started Host.
func (s summaryTree) fresh(t *testing.T) (TreeData, host.AnalysisMemorySnapshot) {
	t.Helper()
	var owner host.Host
	data := s.read(t, NewHostTreeReader(s.dir, &owner))
	return data, owner.MemorySnapshot().Analysis
}

func (s summaryTree) entry(t *testing.T, id session.ID) localfile.ArchiveEntry {
	t.Helper()
	e, err := s.store.ArchiveIndex(id)
	checkTreeReaderFixture(t, err)
	return e
}

func (s summaryTree) recordPath(t *testing.T, id session.ID) string {
	t.Helper()
	path, err := s.store.ResolveSessionPath(id)
	checkTreeReaderFixture(t, err)
	return path
}

// summaryPath is the summary beside an archived record, which localfile
// names after the child.
func (s summaryTree) summaryPath(t *testing.T, id session.ID) string {
	t.Helper()
	return filepath.Join(filepath.Dir(s.recordPath(t, id)), string(id)+".analysis.json")
}

func (s summaryTree) summary(t *testing.T, id session.ID) nodeSummary {
	t.Helper()
	data, err := s.store.ReadArchivedAnalysis(s.entry(t, id))
	checkTreeReaderFixture(t, err)
	summary, err := decodeNodeSummary(data, id)
	checkTreeReaderFixture(t, err)
	return summary
}

func (s summaryTree) recordSize(t *testing.T, ids ...session.ID) uint64 {
	t.Helper()
	var size uint64
	for _, id := range ids {
		info, err := os.Stat(s.recordPath(t, id))
		checkTreeReaderFixture(t, err)
		size += uint64(info.Size())
	}
	return size
}

// scramble overwrites an archived record in place with bytes of the same
// size and restores its modification time. Only a reader that opens the
// record can tell.
func (s summaryTree) scramble(t *testing.T, id session.ID) {
	t.Helper()
	path := s.recordPath(t, id)
	info, err := os.Stat(path)
	checkTreeReaderFixture(t, err)
	checkTreeReaderFixture(t, os.WriteFile(path, bytes.Repeat([]byte("x"), int(info.Size())), 0o600))
	checkTreeReaderFixture(t, os.Chtimes(path, time.Time{}, info.ModTime()))
}

func checkSameTree(t *testing.T, want, got TreeData) {
	t.Helper()
	if reflect.DeepEqual(want, got) {
		return
	}
	a, errA := json.Marshal(want, json.Deterministic(true))
	b, errB := json.Marshal(got, json.Deterministic(true))
	if errA != nil || errB != nil {
		t.Fatalf("reports differ; encode: %v, %v", errA, errB)
	}
	i := 0
	for i < min(len(a), len(b)) && a[i] == b[i] {
		i++
	}
	t.Fatalf("reports differ (encoded equal: %t) at byte %d:\nwant …%s\n got …%s", bytes.Equal(a, b), i,
		a[max(0, i-200):min(len(a), i+200)], b[max(0, i-200):min(len(b), i+200)])
}

func TestTreeReaderReportsArchivedChildrenFromSummaries(t *testing.T) {
	s := newSummaryTree(t)
	s.addHistory(t, s.fixture.Workers["flash-first"])
	archived := s.archive(t, true)

	// An older Host left no summaries: the first analysis reads every
	// record and keeps a summary beside each archived one.
	want, cold := s.fresh(t)
	if cold.RecordReads != 8 || cold.SummaryReads != 0 || cold.SummaryWrites != 7 {
		t.Fatalf("first analysis: %+v", cold)
	}
	flash := s.summary(t, s.fixture.Workers["flash-first"])
	if len(flash.Tools) != 2 || len(flash.Calls) == 0 || len(flash.Errors) != 1 || len(flash.UsageSamples) == 0 || len(flash.Subscription) == 0 ||
		len(flash.Routing) == 0 || flash.WindowStrategy == "" || len(flash.ContextResults[1].View.Windows) == 0 {
		t.Fatalf("the fixture does not exercise the summary: %+v", flash)
	}
	for _, id := range archived {
		if _, err := os.Stat(s.summaryPath(t, id)); err != nil {
			t.Fatal(err)
		}
	}

	// After a restart, the archived children are projected from their
	// summaries: only the live root's record is read.
	var owner host.Host
	r := NewHostTreeReader(s.dir, &owner)
	checkSameTree(t, want, s.read(t, r))
	warm := owner.MemorySnapshot().Analysis
	if warm.RecordReads != 1 || warm.SummaryReads != 7 || warm.SummaryWrites != 0 || warm.ReadBytes >= cold.ReadBytes {
		t.Fatalf("analysis after restart: %+v", warm)
	}
	checkSameTree(t, want, s.read(t, r))
	if again := owner.MemorySnapshot().Analysis; again.RecordReads != 1 || again.SummaryReads != 7 || again.ReadBytes != warm.ReadBytes {
		t.Fatalf("unchanged tree was read again: %+v", again)
	}

	// The summaries are used without opening the records at all.
	for _, id := range archived {
		s.scramble(t, id)
	}
	got, counts := s.fresh(t)
	checkSameTree(t, want, got)
	if counts.RecordReads != 1 || counts.SummaryReads != 7 {
		t.Fatalf("scrambled records: %+v", counts)
	}
}

func TestTreeReaderGzipSummaries(t *testing.T) {
	s := newSummaryTree(t)
	s.addHistory(t, s.fixture.Workers["flash-first"])
	s.archive(t, true)
	want, _ := s.fresh(t)
	for _, compress := range []bool{true, false} {
		checkTreeReaderFixture(t, s.store.ConvertArchives(t.Context(), compress, 0, nil))
		got, cold := s.fresh(t)
		checkSameTree(t, want, got)
		if cold.RecordReads != 8 || cold.SummaryWrites != 7 {
			t.Fatal("stale summaries after conversion", cold)
		}
		got, warm := s.fresh(t)
		checkSameTree(t, want, got)
		if warm.RecordReads != 1 || warm.SummaryReads != 7 {
			t.Fatal("summaries not reused", warm)
		}
	}
}

func TestTreeReaderSummaryMatchesArchivedWorkerTreeGolden(t *testing.T) {
	dir := t.TempDir()
	fixture := testsession.WriteWorkerTierTree(t, dir)
	store, err := localfile.New(dir)
	checkTreeReaderFixture(t, err)
	if moved, err := store.ArchiveChild(t.Context(), localfile.ArchiveEntry{ChildID: fixture.Lead, ParentID: "main", OperationID: "lead-start", Status: operation.StatusCompleted}); err != nil || !moved {
		t.Fatal("archive fixture", moved, err)
	}
	for i := range 2 {
		var owner host.Host
		data, err := NewHostTreeReader(dir, &owner).ReadExport(t.Context(), "main", fixture.At.Add(time.Hour), nil, nil)
		checkTreeReaderFixture(t, err)
		// The digests of TestProjectedTreeMatchesArchivedWorkerTree: the
		// archived lead is replayed first and then projected from its
		// summary, while its live workers are replayed both times.
		checkAnalysisGolden(t, data,
			"a1c8258d0ea7f9fbf4ff5178c54c29a4889f2d70bdff35fb7d00afcd6ba6b3d0",
			"e6f319a995ba0191e98c99647af8b61695d7284011d5e2deeade0a21a3fdee4c",
			"39846a833357030d6310d8b4d9031f40ae5fd045563fb43a813593c546b1f5ac")
		if a := owner.MemorySnapshot().Analysis; a.SummaryReads != int64(i) || a.SummaryWrites != int64(1-i) || a.RecordReads != int64(8-i) {
			t.Fatalf("read %d: %+v", i, a)
		}
	}
}

func TestTreeReaderRebuildsSummariesThatDoNotMatch(t *testing.T) {
	for _, c := range []struct {
		name   string
		worker string // the lead if empty
		change func(t *testing.T, s summaryTree, id session.ID)
	}{
		{"newer version", "", func(t *testing.T, s summaryTree, id session.ID) {
			summary := s.summary(t, id)
			summary.Version++
			data, err := encodeNodeSummary(summary)
			checkTreeReaderFixture(t, err)
			checkTreeReaderFixture(t, s.store.WriteArchivedAnalysis(s.entry(t, id), data))
		}},
		{"torn", "", func(t *testing.T, s summaryTree, id session.ID) {
			data, err := os.ReadFile(s.summaryPath(t, id))
			checkTreeReaderFixture(t, err)
			checkTreeReaderFixture(t, os.WriteFile(s.summaryPath(t, id), data[:len(data)/2], 0o600))
		}},
		// A sibling's summary with this record's identity, parent, selection
		// and role.
		{"another child", "flash-rework", func(t *testing.T, s summaryTree, id session.ID) {
			sibling := s.summary(t, s.fixture.Workers["flash-first"])
			sibling.End = s.summary(t, id).End
			data, err := encodeNodeSummary(sibling)
			checkTreeReaderFixture(t, err)
			checkTreeReaderFixture(t, s.store.WriteArchivedAnalysis(s.entry(t, id), data))
		}},
		{"unknown field", "", func(t *testing.T, s summaryTree, id session.ID) {
			data, err := os.ReadFile(s.summaryPath(t, id))
			checkTreeReaderFixture(t, err)
			data = append([]byte(`{"Unexpected":1,`), data[1:]...)
			checkTreeReaderFixture(t, os.WriteFile(s.summaryPath(t, id), data, 0o600))
		}},
		{"another selection", "", func(t *testing.T, s summaryTree, id session.ID) {
			summary := s.summary(t, id)
			summary.ContextFallback.Model = "another-model"
			data, err := encodeNodeSummary(summary)
			checkTreeReaderFixture(t, err)
			checkTreeReaderFixture(t, s.store.WriteArchivedAnalysis(s.entry(t, id), data))
		}},
		{"record modified later", "", func(t *testing.T, s summaryTree, id session.ID) {
			path := s.recordPath(t, id)
			info, err := os.Stat(path)
			checkTreeReaderFixture(t, err)
			checkTreeReaderFixture(t, os.Chtimes(path, time.Time{}, info.ModTime().Add(time.Second)))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSummaryTree(t)
			s.addHistory(t, s.fixture.Workers["flash-first"])
			archived := s.archive(t, true)
			want, _ := s.fresh(t)
			id := s.fixture.Lead
			if c.worker != "" {
				id = s.fixture.Workers[c.worker]
			}
			c.change(t, s, id)
			got, counts := s.fresh(t)
			checkSameTree(t, want, got)
			if counts.RecordReads != 2 || counts.SummaryReads != 6 || counts.SummaryWrites != 1 {
				t.Fatalf("mismatched summary of %s was not rebuilt from its record alone: %+v", id, counts)
			}
			info, err := os.Stat(s.recordPath(t, id))
			checkTreeReaderFixture(t, err)
			if summary := s.summary(t, id); summary.Version != summaryVersion || summary.End.Size != info.Size() || !summary.End.ModTime.Equal(info.ModTime()) {
				t.Fatalf("rebuilt summary: version %d, end %+v, record %d B %s", summary.Version, summary.End, info.Size(), info.ModTime())
			}
			got, counts = s.fresh(t)
			checkSameTree(t, want, got)
			if counts.RecordReads != 1 || counts.SummaryReads != int64(len(archived)) {
				t.Fatalf("rebuilt summary was not used: %+v", counts)
			}
		})
	}
}

// A record that no longer has the summary's identity is replayed, even when
// the summary itself is valid, and its new summary describes the new record.
func TestTreeReaderReplaysArchivedRecordThatChanged(t *testing.T) {
	s := newSummaryTree(t)
	archived := s.archive(t, true)
	before, _ := s.fresh(t)
	worker := s.fixture.Workers["flash-first"]
	path := s.recordPath(t, worker)
	data, err := os.ReadFile(path)
	checkTreeReaderFixture(t, err)
	// Drop the final finish record.
	last := bytes.LastIndexByte(data[:len(data)-1], '\n')
	checkTreeReaderFixture(t, os.WriteFile(path, data[:last+1], 0o600))
	got, counts := s.fresh(t)
	if counts.RecordReads != 2 || counts.SummaryReads != 6 || counts.SummaryWrites != 1 {
		t.Fatalf("changed record: %+v", counts)
	}
	if reflect.DeepEqual(before, got) {
		t.Fatal("the shortened record still reported its finish")
	}
	for _, id := range archived {
		checkTreeReaderFixture(t, os.Remove(s.summaryPath(t, id)))
	}
	replayed, _ := s.fresh(t)
	checkSameTree(t, replayed, got)
}

func TestTreeReaderReadsLiveAndPendingChildren(t *testing.T) {
	s := newSummaryTree(t)
	// Live children are read from their records every time.
	var owner host.Host
	r := NewHostTreeReader(s.dir, &owner)
	live := s.read(t, r)
	for range 2 {
		if _, counts := s.fresh(t); counts.RecordReads != 8 || counts.SummaryReads != 0 || counts.SummaryWrites != 0 {
			t.Fatalf("live tree: %+v", counts)
		}
	}
	if _, err := os.Stat(s.dir + "-archive"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("live tree left summaries: %v", err)
	}

	// The serving Host keeps the summaries once its cursors reach the
	// archived records.
	archived := s.archive(t, true)
	checkSameTree(t, live, s.read(t, r))
	if counts := owner.MemorySnapshot().Analysis; counts.RecordReads != 8 || counts.SummaryWrites != 7 {
		t.Fatalf("archived after the first analysis: %+v", counts)
	}
	got, counts := s.fresh(t)
	checkSameTree(t, live, got)
	if counts.RecordReads != 1 || counts.SummaryReads != 7 {
		t.Fatalf("summaries kept by the serving Host: %+v", counts)
	}

	// An archived record that grows is followed and summarized again.
	usage := llm.ActivityRecord{Kind: "claude_usage", ID: "turn", Provider: "claude-code", Model: "opus", EndedAt: s.now,
		Usage: &llm.Usage{InputTokens: 7, OutputTokens: 8}}
	worker := s.fixture.Workers["flash-rework"]
	checkTreeReaderFixture(t, s.store.AppendHostRecord(t.Context(), worker, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity, Activity: &usage}))
	grown := s.read(t, r)
	if counts := owner.MemorySnapshot().Analysis; counts.RecordReads != 9 || counts.SummaryWrites != 8 {
		t.Fatalf("grown archived record: %+v", counts)
	}
	if info, err := os.Stat(s.recordPath(t, worker)); err != nil || s.summary(t, worker).End.Size != info.Size() {
		t.Fatalf("summary of the grown record: %+v, %v", s.summary(t, worker).End, err)
	}
	got, counts = s.fresh(t)
	checkSameTree(t, grown, got)
	if reflect.DeepEqual(live, grown) || counts.RecordReads != 1 || counts.SummaryReads != 7 {
		t.Fatalf("grown record's summary: changed %t, %+v", !reflect.DeepEqual(live, grown), counts)
	}

	// A child whose archive index is still pending is read and not
	// summarized, while its index can still change.
	worker = s.fixture.Workers["qwen-archived"]
	checkTreeReaderFixture(t, os.Remove(s.summaryPath(t, worker)))
	index := filepath.Join(s.dir+"-archive", "index", string(worker)+".json")
	checkTreeReaderFixture(t, os.Rename(index, filepath.Join(s.dir+"-archive", "pending", string(worker)+".json")))
	got, counts = s.fresh(t)
	checkSameTree(t, grown, got)
	if counts.RecordReads != 2 || counts.SummaryReads != 6 || counts.SummaryWrites != 0 {
		t.Fatalf("pending archive: %+v", counts)
	}
	if _, err := os.Stat(s.summaryPath(t, worker)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pending archive was summarized: %v", err)
	}
	if len(archived) != 7 {
		t.Fatal(archived)
	}
}

// A frozen child is replayed again when its tree no longer derives the
// selection and role that its kept context projection used.
func TestTreeReaderReplaysFrozenChildWhoseDerivationChanged(t *testing.T) {
	s := newSummaryTree(t)
	s.archive(t, true)
	want, _ := s.fresh(t)
	var owner host.Host
	r := NewHostTreeReader(s.dir, &owner)
	checkSameTree(t, want, s.read(t, r))
	lead := r.root("main").nodes[s.fixture.Lead]
	if lead.projection.frozen == nil {
		t.Fatal("the lead was not projected from its summary")
	}
	// As if the lead's parent had recorded another role when the summary
	// was kept. The record itself has not changed.
	lead.projection.frozen.contextKey.role = "another-role"
	checkSameTree(t, want, s.read(t, r))
	counts := owner.MemorySnapshot().Analysis
	if lead = r.root("main").nodes[s.fixture.Lead]; lead.projection.frozen != nil || counts.RecordReads != 2 || counts.SummaryWrites != 1 {
		t.Fatalf("the lead was not replayed: frozen %t, %+v", lead.projection.frozen != nil, counts)
	}
	if summary := s.summary(t, s.fixture.Lead); summary.ContextRole != want.Report.Tree.Sessions[1].Layer {
		t.Fatalf("rewritten summary keeps role %q", summary.ContextRole)
	}
}

func TestNodeSummaryVersion(t *testing.T) {
	types := fmt.Sprintf("%x", sha256.Sum256([]byte(summaryTypes(t))))
	s := newSummaryTree(t)
	archived := s.archive(t, true)
	s.fresh(t)
	h := sha256.New()
	for _, id := range slices.Sorted(slices.Values(archived)) {
		summary := s.summary(t, id)
		summary.End = localfile.ArchivedAnalysisEnd{} // the identity of the file, not a derivation
		data, err := encodeNodeSummary(summary)
		checkTreeReaderFixture(t, err)
		h.Write(data)
		h.Write([]byte{'\n'})
	}
	summaries := fmt.Sprintf("%x", h.Sum(nil))
	if want, ok := summaryVersions[summaryVersion]; !ok || want.types != types || want.summaries != summaries {
		t.Fatalf("analysis summaries changed at version %d: types %s, summaries %s; recorded %+v.\n"+
			"Increment summaryVersion and add a row when a stored or projected type or a derivation changed.", summaryVersion, types, summaries, want)
	}
}

// summaryTypes describes the fields of every type that a summary stores,
// which decide its JSON layout, and of the analysis types that the replay
// projects into. JSON drops unexported fields, so a stored type must not
// have them.
func summaryTypes(t *testing.T) string {
	const module = "github.com/unreallabsai/unreal-agent/"
	local := reflect.TypeFor[nodeSummary]().PkgPath()
	// requestSummary carries these beside each request.
	carried := map[string]bool{"analysis.RequestMetric.turn": true, "analysis.RequestMetric.toolBatch": true}
	var b strings.Builder
	seen := make(map[reflect.Type]bool)
	var walk func(reflect.Type, bool)
	walk = func(typ reflect.Type, stored bool) {
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(typ.Elem(), stored)
			return
		case reflect.Map:
			walk(typ.Key(), stored)
			walk(typ.Elem(), stored)
			return
		case reflect.Struct:
		default:
			return
		}
		pkg := typ.PkgPath()
		if typ.Name() != "" && !strings.HasPrefix(pkg, module) || !stored && pkg != local || seen[typ] {
			return
		}
		seen[typ] = true
		fmt.Fprintf(&b, "%s %s {\n", pkg, typ)
		for i := range typ.NumField() {
			f := typ.Field(i)
			fmt.Fprintf(&b, "\t%s %s %q\n", f.Name, f.Type, f.Tag)
			if stored && !f.IsExported() && !carried[typ.String()+"."+f.Name] {
				t.Errorf("summary type %s stores unexported field %s", typ, f.Name)
			}
			walk(f.Type, stored)
		}
		b.WriteString("}\n")
	}
	walk(reflect.TypeFor[nodeSummary](), true)
	walk(reflect.TypeFor[TreeNode](), false)
	return b.String()
}
