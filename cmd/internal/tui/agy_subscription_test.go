package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// agySampleWindows is what agyagent records from `agy usage --json`: the
// Gemini group's 5-hour and weekly buckets, then the Claude/GPT group's.
func agySampleWindows() []llm.SubscriptionUsage {
	five, week := int64(300), int64(10080)
	return []llm.SubscriptionUsage{
		{Window: "gemini-5h", UsedPercent: new((1 - 0.9947342872619629) * 100), WindowMinutes: &five, ResetsAt: time.Date(2026, 12, 19, 14, 34, 35, 0, time.UTC)},
		{Window: "gemini-weekly", UsedPercent: new((1 - 0.773492157459259) * 100), WindowMinutes: &week, ResetsAt: time.Date(2026, 12, 21, 14, 17, 12, 0, time.UTC)},
		{Window: "3p-5h", UsedPercent: new(0.0), WindowMinutes: &five},
		{Window: "3p-weekly", UsedPercent: new(0.0), WindowMinutes: &week},
	}
}

// subscriptionBar feeds the /usage panel; agy's windows keep their group
// labels there.
func TestSubscriptionFooterAntigravity(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var s Snapshot
	s.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "antigravity", Subscription: agySampleWindows()}, now)
	windows := subscriptionWindows(s, UIState{Now: now})
	for _, tc := range []struct {
		name  string
		ascii bool
		want  string
	}{
		{"UTF-8", false, " · agy Gemini 5h 残り99% · Gemini週 残り77% · Claude/GPT 5h 残り100% · Claude/GPT週 残り100%"},
		{"ASCII", true, " / agy Gemini 5h left 99% / Gemini7d left 77% / Claude/GPT 5h left 100% / Claude/GPT7d left 100%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			theme := Theme{Plain: true, ASCII: tc.ascii}
			if got := subscriptionBar(windows, theme, 200).plain(); got != tc.want {
				t.Fatalf("subscription bar:\ngot  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestSubscriptionWindowLabelAntigravity(t *testing.T) {
	if got := analysis.SubscriptionProviderName("antigravity"); got != "agy" {
		t.Fatalf("provider name = %q, want %q", got, "agy")
	}
	five, week := int64(300), int64(10080)
	for _, tc := range []struct {
		window    string
		minutes   *int64
		ja, ascii string
	}{
		{"gemini-5h", &five, "Gemini 5h", "Gemini 5h"},
		{"gemini-weekly", &week, "Gemini週", "Gemini7d"},
		{"3p-5h", &five, "Claude/GPT 5h", "Claude/GPT 5h"},
		{"3p-weekly", &week, "Claude/GPT週", "Claude/GPT7d"},
		{"other-5h", &five, "other 5h", "other 5h"},
		{"other-weekly", &week, "other週", "other7d"},
	} {
		w := analysis.SubscriptionWindow{SubscriptionObservation: llm.SubscriptionObservation{
			Provider: "antigravity", SubscriptionUsage: llm.SubscriptionUsage{Window: tc.window, WindowMinutes: tc.minutes},
		}}
		if got := subscriptionWindowLabel(w, Theme{Plain: true}); got != tc.ja {
			t.Errorf("%s label = %q, want %q", tc.window, got, tc.ja)
		}
		if got := subscriptionWindowLabel(w, Theme{Plain: true, ASCII: true}); got != tc.ascii {
			t.Errorf("%s ASCII label = %q, want %q", tc.window, got, tc.ascii)
		}
	}
}

// The analysis view names each agy window with the same label as the footer.
func TestAnalysisViewAntigravityAllowanceLabels(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var observations llm.SubscriptionObservations
	observations.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "antigravity", Subscription: agySampleWindows()}, now)
	r := analysis.Report{At: now, SubscriptionUsage: analysis.SubscriptionWindows(observations, now)}
	// allowanceGauge labels windows with Theme{ASCII: !p.ja}: the Japanese
	// analysis view uses the week symbol, the English one uses 7d.
	for _, view := range []struct {
		ja   bool
		want []string
	}{
		{true, []string{"agy Gemini 5h", "agy Gemini週", "agy Claude/GPT 5h", "agy Claude/GPT週"}},
		{false, []string{"agy Gemini 5h", "agy Gemini7d", "agy Claude/GPT 5h", "agy Claude/GPT7d"}},
	} {
		rows := analysisRows(r, analysisTarget{view: analysis.SubscriptionUsageView, width: 120, ja: view.ja}, Theme{Plain: true})
		var text strings.Builder
		for _, row := range rows {
			text.WriteString(row.plain())
			text.WriteByte('\n')
		}
		for _, want := range view.want {
			if !strings.Contains(text.String(), want) {
				t.Errorf("ja=%t analysis view lacks %q:\n%s", view.ja, want, text.String())
			}
		}
	}
}

// agy's quota reaches the /usage panel with its group labels, at any width
// and in either theme, while the footer keeps only generation statistics.
func TestUsageSheetAntigravityQuota(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	reset := time.Date(2026, 12, 19, 14, 34, 35, 0, time.UTC)
	s := idleSnapshot()
	s.SubscriptionUsage.Observe(llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "antigravity", Subscription: agySampleWindows()}, now)
	for _, tc := range []struct {
		name  string
		ascii bool
		want  string
	}{
		{"UTF-8", false, "agy Gemini 5h 残り99% · Gemini週 残り77% · Claude/GPT 5h 残り100% · Claude/GPT週 残り100%"},
		{"ASCII", true, "agy Gemini 5h left 99% / Gemini7d left 77% / Claude/GPT 5h left 100% / Claude/GPT7d left 100%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := UIState{Now: now, Theme: Theme{Plain: true, ASCII: tc.ascii}}
			sheet := usageSheet(s, u, makeLayout(120, 24).main, 0)
			if !sheet.usage || sheet.Title != u.Theme.symbol("残りの利用枠と料金", "Remaining allowances and charges") {
				t.Fatalf("sheet = %+v, want the rebuilt /usage panel", sheet)
			}
			if len(sheet.Lines) == 0 || sheet.Lines[0] != tc.want {
				t.Fatalf("/usage panel:\ngot  %q\nwant %q", sheet.Lines, tc.want)
			}
			if deadline := nextRender(s, u, ViewChat); !deadline.IsZero() {
				t.Fatal("closed /usage panel woke the idle display", deadline)
			}
			u.Sheet = &Sheet{usage: true}
			if deadline := nextRender(s, u, ViewChat); !deadline.Equal(reset) {
				t.Fatalf("/usage panel reset deadline = %v, want %v", deadline, reset)
			}
			for _, width := range []int{40, 80, 120} {
				f := RenderFrame(s, u, width, 24)
				bounds(t, f, width, 24)
				footer := f.Lines[len(f.Lines)-1]
				if strings.Contains(footer, "agy") || strings.Contains(footer, "残り") || strings.Contains(footer, "left ") {
					t.Fatalf("width %d: allowance leaked into footer: %q", width, footer)
				}
			}
			f := RenderFrame(s, u, 120, 24)
			if !strings.Contains(frameText(f), tc.want) {
				t.Fatalf("frame lacks the agy quota:\n%s", frameText(f))
			}
			// A narrow panel wraps the quota without overflowing its rows.
			narrow := usageSheet(s, u, makeLayout(44, 24).main, 0)
			room := makeLayout(44, 24).main - 2
			if len(narrow.Lines) < 2 {
				t.Fatalf("/usage panel did not wrap at width 44: %q", narrow.Lines)
			}
			for _, l := range narrow.Lines {
				if w := textLine(l, normal).width(); w > room {
					t.Fatalf("/usage line width %d > %d: %q", w, room, l)
				}
			}
			weekToken := "Gemini週"
			if tc.ascii {
				weekToken = "Gemini7d"
			}
			if joined := strings.Join(narrow.Lines, " "); !strings.Contains(joined, "agy Gemini 5h") || !strings.Contains(joined, weekToken) || !strings.Contains(joined, "Claude/GPT 5h") {
				t.Fatalf("wrapped /usage panel lost agy labels: %q", narrow.Lines)
			}
			// Closing the panel removes the quota from the rendered frame.
			closed := u
			closed.Sheet = nil
			if text := frameText(RenderFrame(s, closed, 120, 24)); strings.Contains(text, "agy") || strings.Contains(text, "残り99%") {
				t.Fatalf("closed /usage panel still shows the agy quota:\n%s", text)
			}
		})
	}
	// A window that reached its reset disappears until agy reports a new cycle.
	u := UIState{Now: reset, Theme: Theme{Plain: true}}
	lines := usageSheet(s, u, makeLayout(120, 24).main, 0).Lines
	text := strings.Join(lines, "\n")
	if strings.Contains(text, "Gemini 5h") || !strings.Contains(text, "Gemini週 残り77%") || !strings.Contains(text, "Claude/GPT 5h 残り100%") || !strings.Contains(text, "Claude/GPT週 残り100%") {
		t.Fatalf("/usage panel kept a reset window:\n%s", text)
	}
}
