package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	ledgerusage "github.com/unreallabsai/unreal-agent/harness/usage"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func TestReportedChargesAndBudgetOverrunInAnalysis(t *testing.T) {
	now := time.Now()
	var b ledgerusage.WindowBuilder
	for _, c := range []llm.Charge{
		{Currency: "USD", BillingSource: "go", Charged: new(0.6)},
		{Currency: "USD", BillingSource: "go-plus", Charged: new(1.2)},
	} {
		b.Add("worker", ledgerusage.Sample{At: now, Provider: "opencode-go", Model: "deepseek", Calls: 1, Charge: &c})
	}
	r := analysis.Report{At: now, Dashboard: &analysis.Dashboard{Children: []analysis.ChildSignal{{ID: "w", Title: "Monitor", State: "running"}}},
		Ledger: &subagent.UsageReport{All: b.Window(), Spend: []ledgerusage.Spend{{Provider: "opencode-go", Currency: "USD", Hourly: new(6.1)}},
			Sessions: []subagent.SessionUsage{{ID: "w", BudgetSteps: 1, Subtree: ledgerusage.Totals{Calls: 2}}}}}
	for _, tc := range []struct {
		view string
		want []string
	}{
		{"Usage", []string{"Tokens excluding cache reads"}},
		{"Agents", []string{"Calls / budget", "! 2/1"}},
	} {
		var text strings.Builder
		for _, row := range analysisRows(r, analysisTarget{view: tc.view, width: 120}, Theme{}) {
			text.WriteString(row.plain() + "\n")
		}
		if tc.view == "Usage" && (strings.Contains(text.String(), "$") || strings.Contains(text.String(), "EMA")) {
			t.Fatal("token analysis leaked charges or forecasts", text.String())
		}
		for _, want := range tc.want {
			if !strings.Contains(text.String(), want) {
				t.Fatalf("%s omitted %q:\n%s", tc.view, want, text.String())
			}
		}
	}
}

func TestUsageShowsSpendAndAllowanceEvenOnNarrowScreens(t *testing.T) {
	now := time.Now()
	s := Snapshot{SubscriptionUsage: llm.SubscriptionObservations{{Provider: "openai-codex", ObservedAt: now,
		SubscriptionUsage: llm.SubscriptionUsage{Window: "primary", ResetsAt: now.Add(time.Hour), UsedPercent: new(13.0), WindowMinutes: new(int64(300))}}}}
	u := UIState{Now: now, Spend: []ledgerusage.Spend{{Provider: "opencode-go", Currency: "USD", Today: new(87.8), Hourly: new(6.1)}}}
	footer := statisticsBar(s, u, makeLayout(190, 24)).plain()
	if strings.Contains(footer, "ChatGPT") || strings.Contains(footer, "$87.8") {
		t.Fatal(footer)
	}
	wide := usagePanelText(s, u, makeLayout(190, 24)).plain()
	if !strings.Contains(wide, "ChatGPT") || !strings.Contains(wide, "OpenCode Go 今日 $87.8 · $6.1/h") {
		t.Fatal(wide)
	}
	narrow := usagePanelText(s, u, makeLayout(75, 24)).plain()
	if !strings.Contains(narrow, "ChatGPT") || !strings.Contains(narrow, "OpenCode Go") {
		t.Fatal(narrow)
	}
}

func TestRunSpendPollingIsSeparateFromExplicitAnalyze(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := make(chan Key, 2)
		out := &screenObserver{}
		done := make(chan error, 1)
		start := time.Now()
		var mu sync.Mutex
		var spendCalls, usageCalls []time.Duration
		reads := func() ([]time.Duration, []time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(spendCalls), slices.Clone(usageCalls)
		}
		go func() {
			done <- Run(t.Context(), Config{
				Client: newFake(), ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true},
				InitialView: ViewChat, Size: func() (int, int) { return 150, 24 },
				Spend: func(context.Context) ([]ledgerusage.Spend, error) {
					mu.Lock()
					defer mu.Unlock()
					spendCalls = append(spendCalls, time.Since(start))
					switch len(spendCalls) {
					case 1:
						return []ledgerusage.Spend{{Provider: "opencode-go", Currency: "USD", Today: new(87.8)}}, nil
					case 2:
						return nil, errors.New("temporarily unavailable")
					default:
						return nil, nil
					}
				},
				AnalysisUsage: func(_ context.Context, since time.Duration, view viewer.AnalysisView) (subagent.UsageReport, error) {
					if view.View != "Agents" {
						t.Errorf("unexpected ledger view %q", view.View)
					}
					mu.Lock()
					usageCalls = append(usageCalls, since)
					mu.Unlock()
					return subagent.UsageReport{Root: "s", Since: since.String()}, nil
				},
			})
		}()
		defer func() {
			keys <- Key{Name: "detach"}
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		const footer = "OpenCode Go 今日 $87.8"
		synctest.Wait()
		if calls, _ := reads(); len(calls) != 0 || strings.Contains(out.text(), footer) {
			t.Fatal("charges shown when panel closed", out.text())
		}
		keys <- Key{Text: "/usage"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		spendReads, usageReads := reads()
		if len(spendReads) != 1 || spendReads[0] != 0 || len(usageReads) != 0 || !strings.Contains(out.text(), footer) {
			t.Fatalf("startup: Spend=%v Usage=%v\n%s", spendReads, usageReads, out.text())
		}
		time.Sleep(15*time.Second - time.Nanosecond)
		synctest.Wait()
		spendReads, usageReads = reads()
		if len(spendReads) != 1 || len(usageReads) != 0 {
			t.Fatalf("early poll: Spend=%v Usage=%v", spendReads, usageReads)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		spendReads, usageReads = reads()
		if len(spendReads) != 2 || spendReads[1] != 15*time.Second || len(usageReads) != 0 || !strings.Contains(out.text(), footer) || !strings.Contains(out.text(), "前回の値 ("+displayTime(start, "15:04:05")+")") {
			t.Fatalf("failed poll should keep the footer: Spend=%v Usage=%v\n%s", spendReads, usageReads, out.text())
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		spendReads, usageReads = reads()
		if len(spendReads) != 3 || spendReads[2] != 30*time.Second || len(usageReads) != 0 || strings.Contains(out.text(), footer) || strings.Contains(out.text(), "前回の値") {
			t.Fatalf("successful empty poll should clear the footer: Spend=%v Usage=%v\n%s", spendReads, usageReads, out.text())
		}
		keys <- Key{Name: "escape"}
		synctest.Wait()
		time.Sleep(16 * time.Second)
		synctest.Wait()
		if calls, _ := reads(); len(calls) != 3 {
			t.Fatalf("closed /usage kept polling: %v", calls)
		}
		keys <- Key{Text: "/analyze"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		if _, usageReads = reads(); len(usageReads) != 0 {
			t.Fatalf("analysis picker accessed ledger: %v", usageReads)
		}
		keys <- Key{Name: "down"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		if _, usageReads = reads(); len(usageReads) != 0 {
			t.Fatalf("token breakdown accessed charge ledger: %v", usageReads)
		}
		keys <- Key{Name: "escape"}
		synctest.Wait()
		for range 3 {
			keys <- Key{Name: "down"}
		}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		spendReads, usageReads = reads()
		if len(usageReads) != 1 || usageReads[0] != time.Hour || len(spendReads) != 3 {
			t.Fatalf("explicit /analyze: Spend=%v Usage=%v", spendReads, usageReads)
		}
	})
}

func TestRunSpendSlowReadFailureAndReopen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys, out, done := make(chan Key, 4), &screenObserver{}, make(chan error, 1)
		var attempts atomic.Int32
		go func() {
			done <- Run(t.Context(), Config{Client: newFake(), ID: "s", Keys: keys, Output: out,
				InitialView: ViewChat, Theme: &Theme{Plain: true}, Size: func() (int, int) { return 120, 24 },
				Spend: func(ctx context.Context) ([]ledgerusage.Spend, error) {
					if attempts.Add(1) == 1 {
						time.Sleep(16 * time.Second)
						return nil, errors.New("failed read")
					}
					return []ledgerusage.Spend{{Provider: "opencode-go", Currency: "USD", Today: new(8.5)}}, nil
				}})
		}()
		defer stopHumanUI(t, keys, done)
		keys <- Key{Text: "/usage"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		if !strings.Contains(out.text(), "料金を集計中") || strings.Contains(out.text(), "報告はまだありません") {
			t.Fatal("pending read shown as empty", out.text())
		}
		time.Sleep(16 * time.Second)
		synctest.Wait()
		if calls := attempts.Load(); calls != 1 || !strings.Contains(out.text(), "料金を取得できません") || strings.Contains(out.text(), "報告はまだありません") {
			t.Fatal("failed read not visible", calls, out.text())
		}
		time.Sleep(15*time.Second - time.Nanosecond)
		synctest.Wait()
		if calls := attempts.Load(); calls != 1 {
			t.Fatal("polled too soon after a slow read", calls)
		}
		keys <- Key{Name: "escape"}
		keys <- Key{Text: "/usage"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		if calls := attempts.Load(); calls != 2 || !strings.Contains(out.text(), "$8.5") || strings.Contains(out.text(), "料金を取得できません") {
			t.Fatal("reopening did not retry", calls, out.text())
		}
	})
}

func TestUsageSheetPreviousDayOnlyAfterFailure(t *testing.T) {
	at := time.Date(2026, 1, 7, 23, 59, 58, 0, time.Local)
	u := UIState{Now: at.Add(15 * time.Second), spendUpdatedAt: at, spendStatus: spendUnavailable,
		Spend: []ledgerusage.Spend{{Provider: "opencode-go", Currency: "USD", Today: new(1.5)}}}
	panel := func() string { return usagePanelText(Snapshot{}, u, makeLayout(130, 24)).plain() }
	if text := panel(); !strings.Contains(text, displayTime(at, "01/02 15:04:05")) || !strings.Contains(text, "01/07 $1.5") || strings.Contains(text, "今日") {
		t.Fatal(text)
	}
	u.Spend[0].Today = nil
	if text := panel(); strings.Contains(text, "前回の値") || strings.Contains(text, "23:59:58") {
		t.Fatal("empty previous value marked as available", text)
	}
}

func TestUsageSheetKeepsAmountsAfterPaging(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.View = ViewChat
	u.Sheet = &Sheet{usage: true}
	for i := range 14 {
		u.Spend = append(u.Spend, ledgerusage.Spend{Provider: fmt.Sprintf("Provider %02d", i), Currency: "USD", Today: new(float64(10 + i)), Hourly: new(6.5)})
	}
	for _, width := range []int{36, 39, 75} {
		lines := usageSheet(s, u, makeLayout(width, 18).main, 0).Lines
		for offset := 0; offset < len(lines); {
			u.Sheet.Offset = offset
			frame := RenderFrame(s, u, width, 18)
			if frame.SheetHeight == 0 || !strings.Contains(frameText(frame), strings.TrimSpace(lines[frame.SheetOffset])) {
				t.Fatalf("width %d first visible row clipped: %q\n%s", width, lines[frame.SheetOffset], frameText(frame))
			}
			offset += frame.SheetHeight
		}
	}
}

func TestUsageScreenIsIndependentAndNavigable(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.Entries = []Entry{{Role: "agent", Text: "transcript sentinel"}}
	u.Input = "draft sentinel"
	u.Sheet = &Sheet{usage: true}
	for i := range 48 {
		u.Spend = append(u.Spend, ledgerusage.Spend{Provider: fmt.Sprintf("item-%02d", i), Currency: "USD", Today: new(float64(i))})
	}
	for _, view := range []ViewMode{ViewChat, ViewSplit, ViewOrchestration} {
		u.View = view
		for _, size := range [][2]int{{1, 1}, {20, 2}, {46, 6}, {80, 24}, {120, 40}} {
			u.Sheet.Offset = 0
			w, h := size[0], size[1]
			f := RenderFrame(s, u, w, h)
			bounds(t, f, w, h)
			text := frameText(f)
			if !f.HideCursor || strings.Contains(text, "sentinel") || strings.Contains(text, "キャッシュヒット") {
				t.Fatal("usage panel leaked chat or composer", text)
			}
			if w < 80 {
				continue
			}
			if f.SheetHeight != h-2 || !strings.Contains(text, "残りの利用枠と料金") ||
				!strings.Contains(text, "詳細・リセット時刻は /analyze") || !strings.Contains(text, "Esc 閉じる") {
				t.Fatal("unusable full-screen panel", text)
			}
			for _, step := range []struct {
				name string
				want int
			}{
				{"down", 1}, {"up", 0}, {"wheeldown", 3}, {"wheelup", 0},
				{"pagedown", min(h-2, f.ScrollMax)}, {"pageup", 0}, {"end", f.ScrollMax}, {"home", 0},
			} {
				u.usageKey(Key{Name: step.name}, f)
				f = RenderFrame(s, u, w, h)
				if f.SheetOffset != step.want {
					t.Fatalf("%s: got offset %d, want %d", step.name, f.SheetOffset, step.want)
				}
			}
		}
	}
	u.usageKey(Key{Name: "enter", Paste: true}, Frame{})
	if !u.usageOpen() {
		t.Fatal("paste closed panel")
	}
	u.usageKey(Key{Name: "escape"}, Frame{})
	if u.usageOpen() || u.Input != "draft sentinel" {
		t.Fatal("dismissal lost draft")
	}
}

func TestUsageScreenDistinguishesMissingFromZero(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.Sheet = &Sheet{usage: true}
	panel := func() string { return frameText(RenderFrame(s, u, 120, 24)) }
	if !strings.Contains(panel(), "利用枠・料金の報告はまだありません。") {
		t.Fatal(panel())
	}
	u.Spend = []ledgerusage.Spend{{Provider: "opencode-go", Currency: "USD"}}
	if !strings.Contains(panel(), "OpenCode Go 料金不明") || strings.Contains(panel(), "$0") {
		t.Fatal(panel())
	}
	u.Spend[0].Today = new(0.0)
	if !strings.Contains(panel(), "$0.0") || strings.Contains(panel(), "料金不明") {
		t.Fatal(panel())
	}
}
