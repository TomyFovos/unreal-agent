package agyagent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// usageTestRuns makes each test run's Unreal Session IDs distinct, so the
// process-wide usageProbes cooldown from an earlier run (-count=2, 3, ...)
// never blocks a later one. usageProbes.busy is left alone: a probe that
// leaks the busy slot must still fail these tests.
var usageTestRuns atomic.Uint64

func usageTestSession(base string) string {
	return fmt.Sprintf("%s-%d", base, usageTestRuns.Add(1))
}

func TestAgyUsageWindows(t *testing.T) {
	// The JSON lists each group's weekly bucket first, but windows are
	// recorded shorter window first (5h, then weekly) within each group, as the
	// other providers record them. Groups keep their JSON order.
	if weekly, five := strings.Index(agyUsageSample, `"id":"gemini-weekly"`), strings.Index(agyUsageSample, `"id":"gemini-5h"`); weekly < 0 || five < 0 || weekly > five {
		t.Fatalf("sample no longer lists the weekly bucket before the 5h bucket")
	}
	want := []struct {
		window   string
		minutes  int64
		used     float64
		resetsAt string
	}{
		{"gemini-5h", 300, (1 - 0.9947342872619629) * 100, "2026-12-19T14:34:35Z"},
		{"gemini-weekly", 10080, (1 - 0.773492157459259) * 100, "2026-12-21T14:17:12Z"},
		{"3p-5h", 300, 0, ""},
		{"3p-weekly", 10080, 0, ""},
	}
	windows := usageWindows([]byte(agyUsageSample))
	if len(windows) != len(want) {
		t.Fatalf("got %d windows: %+v", len(windows), windows)
	}
	for i, w := range windows {
		exp := want[i]
		if w.Window != exp.window || w.Status != "" || w.UsedPercent == nil || w.WindowMinutes == nil ||
			*w.WindowMinutes != exp.minutes || w.PercentFromClaudeUsage {
			t.Errorf("window %d: %+v, want %+v", i, w, exp)
			continue
		}
		if math.Abs(*w.UsedPercent-exp.used) > 1e-9 {
			t.Errorf("window %d UsedPercent = %v, want %v", i, *w.UsedPercent, exp.used)
		}
		if exp.resetsAt == "" && !w.ResetsAt.IsZero() || exp.resetsAt != "" && w.ResetsAt.Format(time.RFC3339) != exp.resetsAt {
			t.Errorf("window %d ResetsAt = %v, want %q", i, w.ResetsAt, exp.resetsAt)
		}
	}

	for _, tc := range []struct {
		name, output string
		windows      []string
		minutes      []int64
		used         []float64
		resets       []string
	}{
		{
			"status not success",
			strings.Replace(agyUsageSample, `"status":"SUCCESS"`, `"status":"ERROR"`, 1),
			nil, nil, nil, nil,
		},
		{"bad JSON", `{"status":`, nil, nil, nil, nil},
		{"no command data", `{"status":"SUCCESS","command":{"name":"usage"}}`, nil, nil, nil, nil},
		{
			"skips missing out-of-range and unknown buckets",
			`{"status":"SUCCESS","command":{"data":{"groups":[{"buckets":[` +
				`{"id":"missing","window":"5h"},` +
				`{"id":"negative","window":"5h","remaining_fraction":-0.01},` +
				`{"id":"over","window":"weekly","remaining_fraction":1.01},` +
				`{"id":"unknown-window","window":"monthly","remaining_fraction":0.5},` +
				`{"id":"no-window","remaining_fraction":0.5},` +
				`{"window":"5h","remaining_fraction":0.5},` +
				`{"id":"bad-reset","window":"5h","remaining_fraction":0,"reset_time":"tomorrow"},` +
				`{"id":"full","window":"weekly","remaining_fraction":1,"reset_time":""},` +
				`{"id":"empty","window":"5h","remaining_fraction":0,"reset_time":"2026-12-19T14:34:35Z"}` +
				`]},{"buckets":[{"id":"second-group","window":"weekly","remaining_fraction":0.5,"reset_time":"2026-12-21T14:17:12Z"}]}]}}}`,
			[]string{"bad-reset", "empty", "full", "second-group"},
			[]int64{300, 300, 10080, 10080},
			[]float64{100, 100, 0, 50},
			[]string{"", "2026-12-19T14:34:35Z", "", "2026-12-21T14:17:12Z"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			windows := usageWindows([]byte(tc.output))
			if len(windows) != len(tc.windows) {
				t.Fatalf("got %d windows: %+v", len(windows), windows)
			}
			for i, w := range windows {
				if w.Window != tc.windows[i] || w.Status != "" || w.UsedPercent == nil || *w.UsedPercent != tc.used[i] ||
					w.WindowMinutes == nil || *w.WindowMinutes != tc.minutes[i] || w.PercentFromClaudeUsage {
					t.Errorf("window %d: %+v", i, w)
				}
				if tc.resets[i] == "" && !w.ResetsAt.IsZero() || tc.resets[i] != "" && w.ResetsAt.Format(time.RFC3339) != tc.resets[i] {
					t.Errorf("window %d ResetsAt = %v, want %q", i, w.ResetsAt, tc.resets[i])
				}
			}
		})
	}
}

func TestAgyUsageProbeCooldownExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := usageProbeGate{started: make(map[string]time.Time)}
		if !g.reserve("session") {
			t.Fatal("initial probe wasn't reserved")
		}
		g.markStart("session")
		g.release()
		time.Sleep(usageProbeInterval - time.Second)
		if g.reserve("session") {
			t.Fatal("started within five minutes")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(g.started) != 0 || !g.reserve("session") {
			t.Fatal("expired cooldown remained")
		}
	})
}

type usageProbeLog struct {
	Args     []string `json:"args"`
	Dir      string   `json:"dir"`
	Mark     string   `json:"mark"`
	Socket   string   `json:"socket,omitempty"`
	Session  string   `json:"session,omitempty"`
	Hook     string   `json:"hook,omitempty"`
	Steering string   `json:"steering,omitempty"`
}

func readUsageProbes(t *testing.T, path string) []usageProbeLog {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	var probes []usageProbeLog
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var probe usageProbeLog
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			t.Fatalf("usage log line %q: %v", line, err)
		}
		probes = append(probes, probe)
	}
	return probes
}

// setEnv appends or replaces one environment entry in the harness's scripted
// environment after newHarness built it (the workspace path is only known then).
func (h *harness) setEnv(entry string) {
	key, _, _ := strings.Cut(entry, "=")
	environ := h.client.config.Environ
	h.client.config.Environ = func() []string {
		var out []string
		for _, kv := range environ() {
			if k, _, _ := strings.Cut(kv, "="); k != key {
				out = append(out, kv)
			}
		}
		return append(out, entry)
	}
}

func TestAgyUsageProbeAfterResponse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-log")
	h := newHarness(t, "basic",
		"AGYAGENT_USAGE_LOG="+path,
		"AGYAGENT_USAGE_MARK=base-env",
		HookBinaryEnv+"=/stale/hook",
		SteeringSocketEnv+"=/stale/socket",
	)
	h.setEnv("AGYAGENT_USAGE_DIR=" + h.workspace)
	h.client.config.Subagents = testAgySubagents(nil, nil)
	var pending func(context.Context)
	var admissions int
	var records []llm.ActivityRecord
	opt := llm.RequestOptions{
		Steering: func(context.Context) ([]llm.BatchInput, error) { return nil, nil },
		StartBackground: func(work func(context.Context)) bool {
			admissions++
			pending = work
			return true
		},
		RecordActivity: func(ctx context.Context, a llm.ActivityRecord) error {
			if a.Kind == llm.ActivitySubscriptionUsage {
				if ctx.Err() != nil || a.Usage != nil {
					t.Errorf("probe recorded canceled work or model usage: %+v, ctx=%v", a, ctx.Err())
				}
				records = append(records, a)
			}
			return nil
		},
	}
	request := llm.Request{Model: llm.Model{ID: "gemini-current", ReasoningEffort: llm.ReasoningEffortHigh}, Input: []llm.Item{agyTestUser("work")}}
	respond := func(client *Client, session, turn string) {
		t.Helper()
		requestCtx, cancel := context.WithCancel(t.Context())
		defer cancel() // the probe must use the owner lifetime instead
		opt.Identity = llm.RequestIdentity{SessionID: session, TurnID: turn}
		response, err := client.Respond(requestCtx, request, opt)
		if err != nil || response.Model != "gemini-current" || response.Usage.OutputTokens != 20 {
			t.Fatalf("normal response changed: %+v, %v", response, err)
		}
	}
	runPending := func() {
		t.Helper()
		if pending == nil {
			t.Fatal("expected pending probe")
		}
		work := pending
		pending = nil
		owner, cancel := context.WithCancel(t.Context())
		defer cancel()
		work(owner)
	}

	first, second := usageTestSession("usage-e2e-first"), usageTestSession("usage-e2e-second")
	respond(h.client, first, "turn-1")
	if probes := readUsageProbes(t, path); len(probes) != 0 || len(records) != 0 || pending == nil {
		t.Fatalf("probe ran before pending work: probes=%v records=%v pending=%v", probes, records, pending != nil)
	}
	if got := h.launches(); got != 1 {
		t.Fatalf("launches after the turn = %d, want 1 (the probe must not count as a launch)", got)
	}
	waitGone(t, h.waitPID(1), "agy process before the probe")

	// Hold the first admission while another client asks for the global slot.
	other, err := NewClient(h.client.config)
	if err != nil {
		t.Fatal(err)
	}
	respond(other, second, "turn-busy")
	if admissions != 1 {
		t.Fatalf("busy probe was admitted: %d", admissions)
	}
	runPending()
	recordsAfterFirst := len(records)
	if recordsAfterFirst != 1 {
		t.Fatalf("records after first probe = %d, want 1", recordsAfterFirst)
	}
	respond(other, first, "turn-cooldown")
	if admissions != 1 || pending != nil {
		t.Fatalf("same Unreal Session in another Client bypassed cooldown: admissions=%d pending=%v", admissions, pending != nil)
	}
	respond(other, second, "turn-2")
	if admissions != 2 || pending == nil {
		t.Fatalf("busy skip suppressed a later Session: admissions=%d pending=%v", admissions, pending != nil)
	}
	runPending()
	respond(other, second, "turn-cooldown-2")
	if admissions != 2 || pending != nil {
		t.Fatalf("second Session bypassed cooldown: admissions=%d pending=%v", admissions, pending != nil)
	}
	if len(records) != 2 {
		t.Fatalf("probe records = %v", records)
	}
	turnIDs := []string{"turn-1", "turn-2"}
	for i, a := range records {
		if a.ID != turnIDs[i] || a.Provider != ProviderID || a.Model != "gemini-current" || a.Effort != "high" || len(a.Subscription) != 4 || a.Usage != nil {
			t.Fatalf("probe %d was not tied to its response: %+v", i, a)
		}
		wantWindows := []struct {
			window  string
			minutes int64
			used    float64
		}{
			{"gemini-5h", 300, (1 - 0.9947342872619629) * 100},
			{"gemini-weekly", 10080, (1 - 0.773492157459259) * 100},
			{"3p-5h", 300, 0},
			{"3p-weekly", 10080, 0},
		}
		for j, w := range a.Subscription {
			if w.Window != wantWindows[j].window || w.WindowMinutes == nil || *w.WindowMinutes != wantWindows[j].minutes ||
				w.Status != "" || w.UsedPercent == nil || math.Abs(*w.UsedPercent-wantWindows[j].used) > 1e-9 || w.PercentFromClaudeUsage {
				t.Fatalf("probe %d window %d: %+v", i, j, w)
			}
		}
	}
	// Five turns ran; only those five claim a launch record.
	if got := h.launches(); got != 5 {
		t.Fatalf("launches = %d, want only the 5 agy processes counted", got)
	}
	probes := readUsageProbes(t, path)
	if len(probes) != 2 {
		t.Fatalf("probes = %d, want 2: %+v", len(probes), probes)
	}
	wantDir, err := filepath.EvalSymlinks(h.workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, probe := range probes {
		if !slices.Equal(probe.Args, []string{"usage", "--json"}) || probe.Mark != "base-env" {
			t.Fatalf("probe argv/env = %+v", probe)
		}
		gotDir, err := filepath.EvalSymlinks(probe.Dir)
		if err != nil || gotDir != wantDir {
			t.Fatalf("probe cwd = %q, want workspace %q: %v", probe.Dir, h.workspace, err)
		}
		if probe.Socket != "" || probe.Session != "" || probe.Hook != "" || probe.Steering != "" {
			t.Fatalf("probe env carried subagent/steering vars: %+v", probe)
		}
	}
	// The agy turn itself did receive the subagent and steering env.
	if record := h.launch(1); record.Socket == "" || record.Session == "" || record.Hook == "" || record.Steering == "" {
		t.Fatalf("agy launch lacked subagent/steering env: %+v", record)
	}
}

func TestAgyUsageProbeRecordsDefaultedEffort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-log")
	h := newHarness(t, "basic",
		"AGYAGENT_USAGE_LOG="+path,
		"AGYAGENT_AVAILABLE_MODELS=gemini-4-neon-high,gemini-4-neon-low",
	)
	h.setEnv("AGYAGENT_USAGE_DIR=" + h.workspace)
	var pending func(context.Context)
	var records []llm.ActivityRecord
	opt := llm.RequestOptions{
		Identity: llm.RequestIdentity{SessionID: usageTestSession("usage-default-effort"), TurnID: "turn-effort"},
		StartBackground: func(work func(context.Context)) bool {
			pending = work
			return true
		},
		RecordActivity: func(_ context.Context, a llm.ActivityRecord) error {
			records = append(records, a)
			return nil
		},
	}
	response, err := h.client.Respond(t.Context(), llm.Request{Model: llm.Model{ID: "gemini-4-neon"}, Input: []llm.Item{agyTestUser("work")}}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if response.Model != "gemini-4-neon" || pending == nil {
		t.Fatalf("response = %+v, pending = %v", response, pending != nil)
	}
	pending(t.Context())
	if len(records) != 1 || records[0].Model != "gemini-4-neon" || records[0].Effort != string(llm.ReasoningEffortHigh) || len(records[0].Subscription) != 4 {
		t.Fatalf("records = %+v, want the defaulted high effort", records)
	}
}

func TestAgyUsageProbeSilentFailureAndGuards(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		want int
	}{
		{"failed", "failed", 1},
		{"unknown", "unknown", 1},
		{"bad", "bad", 1},
		{"empty", "empty", 1},
		{"no owner", "", 0},
		{"no recorder", "", 0},
		{"closing owner", "", 2},
		{"canceled owner", "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage-log")
			h := newHarness(t, "basic",
				"AGYAGENT_USAGE_LOG="+path,
				"AGYAGENT_USAGE_MODE="+tc.mode,
			)
			h.setEnv("AGYAGENT_USAGE_DIR=" + h.workspace)
			var pending func(context.Context)
			admissions := 0
			var records []llm.ActivityRecord
			opt := llm.RequestOptions{
				Identity: llm.RequestIdentity{SessionID: usageTestSession("guards-" + tc.name), TurnID: "turn"},
				StartBackground: func(work func(context.Context)) bool {
					admissions++
					if tc.name == "closing owner" {
						return false
					}
					pending = work
					return true
				},
				RecordActivity: func(_ context.Context, a llm.ActivityRecord) error {
					if a.Kind == llm.ActivitySubscriptionUsage {
						records = append(records, a)
					}
					return nil
				},
			}
			switch tc.name {
			case "no owner":
				opt.StartBackground = nil
			case "no recorder":
				opt.RecordActivity = nil
			}
			for range 2 {
				response, err := h.client.Respond(t.Context(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("work")}}, opt)
				if err != nil || response.Stop != llm.StopComplete {
					t.Fatalf("response changed: %+v, %v", response, err)
				}
				if pending != nil {
					owner, cancel := context.WithCancel(t.Context())
					if tc.name == "canceled owner" {
						cancel()
					}
					pending(owner)
					pending = nil
					cancel()
				}
			}
			if admissions != tc.want {
				t.Fatalf("admissions = %d, want %d", admissions, tc.want)
			}
			if len(records) != 0 {
				t.Fatalf("records = %+v, want none", records)
			}
			probes := readUsageProbes(t, path)
			switch tc.name {
			case "failed", "unknown", "bad", "empty":
				if len(probes) != 1 {
					t.Fatalf("probes = %d, want one failed probe: %+v", len(probes), probes)
				}
			default:
				if len(probes) != 0 {
					t.Fatalf("unexpected probe ran: %+v", probes)
				}
			}
		})
	}

	t.Run("canceled request context", func(t *testing.T) {
		h := newHarness(t, "hold")
		admissions := 0
		opt := llm.RequestOptions{
			Identity: llm.RequestIdentity{SessionID: usageTestSession("guards-canceled-request"), TurnID: "turn"},
			StartBackground: func(func(context.Context)) bool {
				admissions++
				return true
			},
			RecordActivity: func(context.Context, llm.ActivityRecord) error { return nil },
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := h.client.Respond(ctx, llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("work")}}, opt)
			done <- err
		}()
		h.waitPID(1)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("Respond did not return after cancellation")
		}
		if admissions != 0 {
			t.Fatalf("admissions = %d, want 0 for a canceled request", admissions)
		}
	})

	t.Run("no prompt sent", func(t *testing.T) {
		h := newHarness(t, "auth")
		admissions := 0
		opt := llm.RequestOptions{
			Identity: llm.RequestIdentity{SessionID: usageTestSession("guards-no-prompt"), TurnID: "turn"},
			StartBackground: func(func(context.Context)) bool {
				admissions++
				return true
			},
			RecordActivity: func(context.Context, llm.ActivityRecord) error { return nil },
		}
		if _, err := h.client.Respond(t.Context(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("work")}}, opt); err == nil {
			t.Fatal("expected the sign-in error")
		}
		if admissions != 0 {
			t.Fatalf("admissions = %d, want 0 when session/prompt was never sent", admissions)
		}
	})

	t.Run("closing owner releases gate", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "usage-log")
		h := newHarness(t, "basic", "AGYAGENT_USAGE_LOG="+path, "AGYAGENT_USAGE_MODE=failed")
		h.setEnv("AGYAGENT_USAGE_DIR=" + h.workspace)
		admissions := 0
		record := func(context.Context, llm.ActivityRecord) error { return nil }
		session := usageTestSession("guards-after-closing")
		closing := llm.RequestOptions{
			Identity:        llm.RequestIdentity{SessionID: session, TurnID: "turn"},
			StartBackground: func(func(context.Context)) bool { return false },
			RecordActivity:  record,
		}
		if _, err := h.client.Respond(t.Context(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("work")}}, closing); err != nil {
			t.Fatal(err)
		}
		opt := llm.RequestOptions{
			Identity: llm.RequestIdentity{SessionID: session, TurnID: "turn"},
			StartBackground: func(work func(context.Context)) bool {
				admissions++
				work(t.Context())
				return true
			},
			RecordActivity: record,
		}
		if _, err := h.client.Respond(t.Context(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("work")}}, opt); err != nil {
			t.Fatal(err)
		}
		// A refused StartBackground must not leave the global slot held or the
		// Session cooled down.
		if admissions != 1 {
			t.Fatalf("admissions = %d, want 1 after the refused owner released the gate", admissions)
		}
		if got := readUsageProbes(t, path); len(got) != 1 {
			t.Fatalf("probes = %d, want 1: %+v", len(got), got)
		}
	})
}
