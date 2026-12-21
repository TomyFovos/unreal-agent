package claudeagent

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

const usageExample = `Current session: 10% used · resets Dec 1, 4:10pm (Asia/Tokyo)
Current week (all models): 44% used · resets Dec 5, 12am (Asia/Tokyo)
Current week (Fable): 18% used · resets Dec 5, 12am (Asia/Tokyo)`

func TestClaudeUsageWindows(t *testing.T) {
	now := time.Date(2026, time.December, 1, 5, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, output string
		windows      []string
		used         []float64
		resets       []string
	}{
		{"reported windows", usageJSON(usageExample), []string{"five_hour", "seven_day", "seven_day_fable"}, []float64{10, 44, 18},
			[]string{"2026-12-01T07:10:00Z", "2026-12-04T15:00:00Z", "2026-12-04T15:00:00Z"}},
		{"unknown lines and resets", usageJSON("unrecognized\nCurrent session: ?% used\nCurrent week (Sonnet): 0% used · resets tomorrow\nCurrent week (FABLE): 100% used · resets Dec 5, 12am (Invalid/Zone)\nCurrent session: 10% used"),
			[]string{"seven_day_sonnet", "seven_day_fable", "five_hour"}, []float64{0, 100, 10}, []string{"", "", ""}},
		{"all unknown", usageJSON("Usage unavailable\nCurrent session: unknown"), nil, nil, nil},
		{"invalid JSON", `{"result":`, nil, nil, nil},
		{"error result", `{"is_error":true,"result":"Current session: 10% used"}`, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			windows := usageWindows([]byte(tc.output), now)
			if len(windows) != len(tc.windows) {
				t.Fatalf("got %d windows: %+v", len(windows), windows)
			}
			for i, w := range windows {
				if w.Window != tc.windows[i] || w.Status != "" || w.UsedPercent == nil || *w.UsedPercent != tc.used[i] || w.WindowMinutes != nil || !w.PercentFromClaudeUsage {
					t.Errorf("window %d: %+v", i, w)
				}
				if tc.resets[i] == "" && !w.ResetsAt.IsZero() || tc.resets[i] != "" && w.ResetsAt.Format(time.RFC3339) != tc.resets[i] {
					t.Errorf("window %d reset: got %v, want %q", i, w.ResetsAt, tc.resets[i])
				}
			}
		})
	}
}

func TestClaudeUsageResetAtYearBoundary(t *testing.T) {
	for _, tc := range []struct{ name, now, hint, want string }{
		{"next local year", "2026-12-31T14:59:30Z", "Jan 1, 12am (Asia/Tokyo)", "2026-12-31T15:00:00Z"},
		{"previous local year", "2026-12-31T15:00:30Z", "Dec 31, 11:59pm (Asia/Tokyo)", "2026-12-31T14:59:00Z"},
		{"keep displayed minute", "2026-12-01T07:10:59Z", "Dec 1, 4:10pm (Asia/Tokyo)", "2026-12-01T07:10:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := parseUsageReset(tc.hint, now).Format(time.RFC3339); got != tc.want {
				t.Fatalf("reset = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestClaudeUsageResetAtSeparatedWindows(t *testing.T) {
	now := time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC)
	output := usageJSON("Current session: 52% used · resets Dec 20 at 4:30am (Asia/Tokyo)\nCurrent week (all models): 27% used · resets Dec 24 at 10pm (Asia/Tokyo)")
	windows := usageWindows([]byte(output), now)
	if len(windows) != 2 {
		t.Fatalf("got %d windows: %+v", len(windows), windows)
	}
	want := []struct {
		window string
		used   float64
		resets string
	}{
		{"five_hour", 52, "2026-12-19T19:30:00Z"},
		{"seven_day", 27, "2026-12-24T13:00:00Z"},
	}
	for i, w := range want {
		if windows[i].Window != w.window || windows[i].UsedPercent == nil || *windows[i].UsedPercent != w.used || !windows[i].PercentFromClaudeUsage {
			t.Errorf("window %d: %+v", i, windows[i])
		}
		if got := windows[i].ResetsAt.Format(time.RFC3339); got != w.resets {
			t.Errorf("window %d reset = %s, want %s", i, got, w.resets)
		}
	}
}

func TestClaudeUsageResetAtSeparatedYearBoundary(t *testing.T) {
	for _, tc := range []struct{ name, now, hint, want string }{
		{"next local year", "2026-12-31T14:59:30Z", "Jan 1 at 12am (Asia/Tokyo)", "2026-12-31T15:00:00Z"},
		{"previous local year", "2026-12-31T15:00:30Z", "Dec 31 at 11:59pm (Asia/Tokyo)", "2026-12-31T14:59:00Z"},
		{"keep displayed minute", "2026-12-01T07:10:59Z", "Dec 1 at 4:10pm (Asia/Tokyo)", "2026-12-01T07:10:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := parseUsageReset(tc.hint, now).Format(time.RFC3339); got != tc.want {
				t.Fatalf("reset = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestClaudeUsageResetExplicitYear(t *testing.T) {
	now := time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ name, hint, want string }{
		{"comma clock", "Dec 20, 2025, 4:30am (Asia/Tokyo)", "2025-12-19T19:30:00Z"},
		{"comma hour", "Dec 20, 2025, 3pm (Asia/Tokyo)", "2025-12-20T06:00:00Z"},
		{"at clock", "Dec 20, 2027 at 4:30am (Asia/Tokyo)", "2027-12-19T19:30:00Z"},
		{"at hour", "Dec 20, 2027 at 3pm (Asia/Tokyo)", "2027-12-20T06:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseUsageReset(tc.hint, now).Format(time.RFC3339); got != tc.want {
				t.Fatalf("reset = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestClaudeUsageResetTimeOnly(t *testing.T) {
	for _, tc := range []struct{ name, now, hint, want string }{
		{"next morning", "2026-12-19T12:00:00Z", "4:30am (Asia/Tokyo)", "2026-12-19T19:30:00Z"},
		{"later today", "2026-12-19T12:00:00Z", "10pm (Asia/Tokyo)", "2026-12-19T13:00:00Z"},
		{"padded clock", "2026-12-19T12:00:00Z", " 10pm  (Asia/Tokyo)", "2026-12-19T13:00:00Z"},
		{"past evening", "2026-12-19T14:00:00Z", "10pm (Asia/Tokyo)", "2026-12-19T13:00:00Z"},
		{"past morning", "2026-12-19T14:00:00Z", "1am (Asia/Tokyo)", "2026-12-19T16:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := parseUsageReset(tc.hint, now).Format(time.RFC3339); got != tc.want {
				t.Fatalf("reset = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestClaudeUsageProbeCooldownExpiry(t *testing.T) {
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

func TestClaudeUsageProbeAfterResponse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-starts")
	h := newHarness(t, "echo", "CLAUDEAGENT_USAGE_LOG="+path, "CLAUDE_CONFIG_DIR="+t.TempDir(),
		"ANTHROPIC_API_KEY=ambient-fake-key", "CLAUDE_CODE_USE_BEDROCK=1")
	h.client.config.Namespace = t.TempDir()
	var pending func(context.Context)
	var admissions int
	var records []llm.ActivityRecord
	opt := llm.RequestOptions{
		Tools: h.tools,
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
	request := llm.Request{Model: llm.Model{ID: "opus", ReasoningEffort: llm.ReasoningEffortHigh}, Input: []llm.Item{user("work")}}
	respond := func(client *Client, session, turn string) {
		t.Helper()
		requestCtx, cancel := context.WithCancel(t.Context())
		defer cancel() // the probe must use the owner lifetime instead
		opt.Identity = llm.RequestIdentity{SessionID: session, TurnID: turn}
		response, err := client.Respond(requestCtx, request, opt)
		if err != nil || response.Model != "claude-opus-5-5" || response.Usage.OutputTokens != 7 {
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
		work(t.Context())
	}
	respond(h.client, "first", "turn-1")
	if _, err := os.Stat(path); !os.IsNotExist(err) || len(records) != 0 || pending == nil {
		t.Fatalf("probe was not deferred: err=%v records=%v pending=%v", err, records, pending != nil)
	}

	// Hold the first admission while another client asks for the global slot.
	other, err := NewClient(h.client.config)
	if err != nil {
		t.Fatal(err)
	}
	respond(other, "second", "turn-busy")
	if admissions != 1 {
		t.Fatalf("busy probe was admitted: %d", admissions)
	}
	runPending()
	respond(other, "first", "turn-cooldown")
	if admissions != 1 || pending != nil {
		t.Fatalf("same canonical Session in another Client bypassed cooldown: %d", admissions)
	}
	respond(other, "second", "turn-2")
	if admissions != 2 {
		t.Fatalf("busy skip suppressed a later Session: %d", admissions)
	}
	runPending()
	if len(records) != 2 {
		t.Fatalf("probe records = %v", records)
	}
	for i, a := range records {
		if a.ID != fmt.Sprintf("turn-%d", i+1) || a.Provider != ProviderID || a.Model != "claude-opus-5-5" || a.Effort != "high" || len(a.Subscription) != 3 {
			t.Fatalf("probe %d was not tied to its response: %+v", i, a)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 subprocesses, launches: %q", data)
	}
	wantWorkspace, err := filepath.EvalSymlinks(h.workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range lines {
		var launch []string
		if err := json.Unmarshal([]byte(line), &launch); err != nil || len(launch) != 3 {
			t.Fatalf("probe used different launch context: %q, %v", line, err)
		}
		gotWorkspace := launch[0]
		if resolved, err := filepath.EvalSymlinks(gotWorkspace); err == nil {
			gotWorkspace = resolved
		}
		if gotWorkspace != wantWorkspace ||
			!slices.Contains(h.client.config.Environ(), "CLAUDE_CONFIG_DIR="+launch[1]) || launch[2] != "1" {
			t.Fatalf("probe used different launch context: %q, %v", line, err)
		}
	}
}

func TestClaudeUsageProbeSilentFailureAndGuards(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"failed", 1}, {"unknown", 1}, {"api", 0}, {"no owner", 0}, {"no recorder", 0},
		{"closing owner", 2}, {"canceled owner", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage-starts")
			scenario := "echo"
			if tc.name == "api" {
				scenario = "api_echo"
			}
			h := newHarness(t, scenario, "CLAUDEAGENT_USAGE_LOG="+path, "CLAUDEAGENT_USAGE_MODE="+tc.name)
			h.client.config.Namespace = t.TempDir()
			var pending func(context.Context)
			admissions := 0
			opt := llm.RequestOptions{
				Identity: llm.RequestIdentity{SessionID: "session", TurnID: "turn"},
				Tools:    h.tools,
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
						t.Errorf("unexpected usage record: %+v", a)
					}
					return nil
				},
			}
			switch tc.name {
			case "api":
				var err error
				h.client, err = NewAPIClient(h.client.config, credential.Material{Token: credential.NewSecret("chosen-api-test-key")})
				if err != nil {
					t.Fatal(err)
				}
			case "no owner":
				opt.StartBackground = nil
			case "no recorder":
				opt.RecordActivity = nil
			}
			for range 2 {
				_, err := h.client.Respond(t.Context(), llm.Request{Input: []llm.Item{user("work")}}, opt)
				if err != nil {
					t.Fatal(err)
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
			if tc.name == "failed" || tc.name == "unknown" {
				if data, err := os.ReadFile(path); err != nil || strings.Count(string(data), "\n") != 1 {
					t.Fatalf("expected one failed/unknown subprocess: %q, %v", data, err)
				}
			} else if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("unexpected usage subprocess: %v", err)
			}
		})
	}
}

func usageJSON(result string) string {
	data, _ := json.Marshal(map[string]any{"type": "result", "is_error": false, "result": result})
	return string(data)
}

func fakeUsageProbe(args []string) int {
	if !slices.Equal(args, []string{"-p", "/usage", "--output-format", "json", "--no-session-persistence"}) ||
		os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("CLAUDE_CODE_USE_BEDROCK") != "" {
		return 3
	}
	if path := os.Getenv("CLAUDEAGENT_USAGE_LOG"); path != "" {
		cwd, err := os.Getwd()
		if err != nil {
			return 4
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return 5
		}
		data, _ := json.Marshal([]string{cwd, os.Getenv("CLAUDE_CONFIG_DIR"), os.Getenv(disableAutoCompactEnv)})
		_, err = fmt.Fprintln(f, string(data))
		if closeErr := f.Close(); err != nil || closeErr != nil {
			return 6
		}
	}
	result := usageExample
	if os.Getenv("CLAUDEAGENT_USAGE_MODE") == "unknown" {
		result = "Usage unavailable"
	}
	fmt.Println(usageJSON(result))
	if os.Getenv("CLAUDEAGENT_USAGE_MODE") == "failed" {
		fmt.Fprintln(os.Stderr, "probe failed")
		return 1 // even a parseable result from a failed process is ignored
	}
	return 0
}
