//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/usage"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// mobileSubscriptionData is one subscription row of the status stats.
type mobileSubscriptionData struct {
	Provider         string             `json:"provider"`
	Window           string             `json:"window"`
	Text             string             `json:"text"`
	RemainingPercent mobilePercentValue `json:"remainingPercent,omitzero"`
	ResetsAt         string             `json:"resetsAt,omitzero"`
	Stale            bool               `json:"stale,omitzero"`
}

// mobilePercentValue is a remaining percent that is known only when Set is
// true. It is a value type so subscription rows compare by value, and it
// encodes as the bare number when set and is omitted when not.
type mobilePercentValue struct {
	Value float64
	Set   bool
}

func (p mobilePercentValue) IsZero() bool { return !p.Set }

func (p mobilePercentValue) MarshalJSON() ([]byte, error) { return json.Marshal(p.Value) }

func (p *mobilePercentValue) UnmarshalJSON(data []byte) error {
	var value float64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	p.Value, p.Set = value, true
	return nil
}

// mobileSpendData is one spend row of the status stats.
type mobileSpendData struct {
	Provider string `json:"provider"`
	Text     string `json:"text"`
}

// mobileStatusStats is the stats object of the status part.
type mobileStatusStats struct {
	ContextInput    *float64                 `json:"contextInput,omitzero"`
	ContextWindow   int64                    `json:"contextWindow,omitzero"`
	OutputTPS       *float64                 `json:"outputTPS,omitzero"`
	OutputTPSApprox bool                     `json:"outputTPSApprox,omitzero"`
	CacheRatio      *float64                 `json:"cacheRatio,omitzero"`
	Subscriptions   []mobileSubscriptionData `json:"subscriptions,omitzero"`
	Spend           []mobileSpendData        `json:"spend,omitzero"`
}

// mobileOrchestrationStats is the stats object of an orchestration agent.
type mobileOrchestrationStats struct {
	Input          int64    `json:"input,omitzero"`
	OutputTPS      float64  `json:"outputTPS,omitzero"`
	OutputTPSKnown bool     `json:"outputTPSKnown,omitzero"`
	CacheRatio     *float64 `json:"cacheRatio,omitzero"`
}

// mobileStatusStatsData builds the status stats from the snapshot and the
// live values observed while the app has a chat stream open.
func mobileStatusStatsData(s tui.Snapshot, live mobileLiveState, now time.Time) *mobileStatusStats {
	stats := &mobileStatusStats{ContextWindow: s.CurrentContextWindow()}
	if current := s.CurrentStatistics(); current != nil {
		if input, known := current.ContextInput(); known {
			value := float64(input)
			stats.ContextInput = &value
		}
		if speed, known := current.OutputTPS(); known {
			value := speed
			stats.OutputTPS = &value
			stats.OutputTPSApprox = current.Source != "provider_api"
		}
		if s.Replies.Input > 0 {
			ratio := float64(s.Replies.Read) / float64(s.Replies.Input)
			stats.CacheRatio = &ratio
		} else if ratio, known := s.CacheTotal.CacheRatio(); known && s.Replies.Pending.Input == 0 {
			// Compatibility for Hosts without per-reply cache totals. Never
			// publish the tentative usage of an intermediate tool round.
			stats.CacheRatio = &ratio
		}
	}
	stats.Subscriptions = mobileSubscriptionRows(s, live.childUsage, now)
	stats.Spend = mobileSpendRows(live.spend)
	if stats.ContextInput == nil && stats.ContextWindow == 0 && stats.OutputTPS == nil &&
		!stats.OutputTPSApprox && stats.CacheRatio == nil && len(stats.Subscriptions) == 0 && len(stats.Spend) == 0 {
		return nil
	}
	return stats
}

// mobileSubscriptionRows mirrors subscriptionWindows and subscriptionBar with
// the width that keeps every shown window.
func mobileSubscriptionRows(s tui.Snapshot, child llm.SubscriptionObservations, now time.Time) []mobileSubscriptionData {
	if len(s.SubscriptionUsage)+len(child) == 0 {
		return nil
	}
	observed := slices.Clone(s.SubscriptionUsage)
	observed.Merge(child)
	windows := mobileFooterWindows(analysis.SubscriptionWindows(observed, now))
	out := make([]mobileSubscriptionData, 0, len(windows))
	for _, w := range windows {
		label := mobileSubscriptionWindowLabel(w)
		row := mobileSubscriptionData{
			Provider: analysis.SubscriptionProviderName(w.Provider),
			Window:   label,
		}
		var text string
		switch {
		case w.UsedPercent != nil:
			remaining := mobileRemainingPercent(*w.UsedPercent)
			row.RemainingPercent = mobilePercentValue{Value: remaining, Set: true}
			text = fmt.Sprintf("%s 残り%.0f%%", label, remaining)
			if w.Status == llm.SubscriptionOverageAllowed && remaining == 0 {
				text += " 超過可"
			}
		case w.State == "stale":
			row.Stale = true
			text = label + " —"
		case w.Status == llm.SubscriptionUnlimited:
			text = label + " 無制限"
		case w.Status == llm.SubscriptionUnknown && !w.ObservedAt.IsZero():
			text = label + " 不明"
		default:
			continue
		}
		if !w.ResetsAt.IsZero() {
			row.ResetsAt = w.ResetsAt.UTC().Format(time.RFC3339)
		}
		row.Text = strings.Join(strings.Fields(text), " ")
		out = append(out, row)
	}
	return out
}

func mobileFooterWindows(windows []analysis.SubscriptionWindow) []analysis.SubscriptionWindow {
	out := windows[:0]
	for _, w := range windows {
		if w.Provider == "github-copilot" && w.Window != "monthly" {
			continue
		}
		out = append(out, w)
	}
	return out
}

func mobileRemainingPercent(used float64) float64 {
	return min(100, max(0, 100-used))
}

func mobileSubscriptionWindowLabel(w analysis.SubscriptionWindow) string {
	const week = "週"
	if w.Provider == "claude" {
		if model := llm.ClaudeWeeklyModel(w.Window); model != "" {
			first, size := utf8.DecodeRuneInString(model)
			return string(unicode.ToUpper(first)) + model[size:] + week
		}
	}
	switch w.Window {
	case "five_hour":
		return "5h"
	case "seven_day":
		return week
	case "monthly":
		return "月"
	case "seven_day_opus":
		return "Opus" + week
	case "seven_day_sonnet":
		return "Sonnet" + week
	case "overage":
		return "超過"
	}
	if w.WindowMinutes != nil {
		switch *w.WindowMinutes {
		case 300:
			return "5h"
		case 10080:
			return week
		default:
			return fmt.Sprintf("%dm", *w.WindowMinutes)
		}
	}
	switch w.Window {
	case "primary":
		return "P"
	case "secondary":
		return "S"
	default:
		return w.Window
	}
}

// mobileSpendRows mirrors spendBar with the width that keeps every row.
func mobileSpendRows(rows []usage.Spend) []mobileSpendData {
	out := make([]mobileSpendData, 0, len(rows))
	for _, row := range rows {
		if row.Today == nil {
			continue
		}
		rate := "—"
		if row.Hourly != nil {
			rate = usage.Money(row.Currency, *row.Hourly, 1)
			if row.RatePartial {
				rate = "~" + rate
			}
		}
		today := usage.Money(row.Currency, *row.Today, 1)
		if row.TodayPartial {
			today += "+"
		}
		text := "今日 " + today + " · " + rate + "/h"
		out = append(out, mobileSpendData{
			Provider: analysis.SubscriptionProviderName(usage.Label(row.Provider)),
			Text:     strings.Join(strings.Fields(text), " "),
		})
	}
	return out
}

// mobileOrchestrationStatsFor builds the card stats of one orchestration row.
func mobileOrchestrationStatsFor(row viewer.Row) *mobileOrchestrationStats {
	stats := &mobileOrchestrationStats{}
	known := false
	latest := row.LastUsage
	if row.LastContext.Known {
		stats.Input = row.LastContext.Input
		known = true
	} else if latest.Known && latest.Input > 0 && !slices.Contains(latest.Unknown, llm.UsageInput) {
		stats.Input = latest.Input
		known = true
	}
	if row.OutputTPS > 0 {
		stats.OutputTPS = row.OutputTPS
		known = true
	}
	if row.OutputTPSKnown {
		stats.OutputTPSKnown = true
		known = true
	}
	if ratio, ok := row.Usage.CacheRatio(); ok {
		value := ratio
		stats.CacheRatio = &value
		known = true
	}
	if !known {
		return nil
	}
	return stats
}

// mobileStatusPartsEqual compares two encoded status parts at the TUI's
// displayed precision. All fields except stats must be equal; stats fields
// compare as the TUI renders them (rounded numbers, gauges, labels and rows).
func mobileStatusPartsEqual(oldData, newData []byte) bool {
	if string(oldData) == string(newData) {
		return true
	}
	var oldPart, newPart mobileStatusData
	if err := json.Unmarshal(oldData, &oldPart); err != nil {
		return false
	}
	if err := json.Unmarshal(newData, &newPart); err != nil {
		return false
	}
	oldStats, newStats := oldPart.Stats, newPart.Stats
	oldPart.Stats, newPart.Stats = nil, nil
	if !reflect.DeepEqual(oldPart, newPart) {
		return false
	}
	return mobileStatsDisplayKey(oldStats) == mobileStatsDisplayKey(newStats)
}

func mobileStatsDisplayKey(stats *mobileStatusStats) string {
	if stats == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "window=%d|", stats.ContextWindow)
	if stats.ContextInput != nil {
		input := *stats.ContextInput
		context := strings.ReplaceAll(strings.ReplaceAll(mobileStatusNumber(input), ".0k", "k"), ".0m", "m")
		if stats.ContextWindow > 0 {
			ratio := input / float64(stats.ContextWindow)
			role := 0
			if ratio >= .9 {
				role = 2
			} else if ratio >= .7 {
				role = 1
			}
			fmt.Fprintf(&b, "context=%s|%d|%d", context, mobileGaugeCells(ratio, 12), role)
		} else {
			fmt.Fprintf(&b, "context=%s", context)
		}
	}
	if stats.OutputTPS != nil {
		fmt.Fprintf(&b, "|tps=%.1f|approx=%t", *stats.OutputTPS, stats.OutputTPSApprox)
	}
	if stats.CacheRatio != nil {
		ratio := *stats.CacheRatio
		fmt.Fprintf(&b, "|cache=%.2f%%|%d", 100*ratio, mobileGaugeCells(ratio, 10))
	}
	fmt.Fprintf(&b, "|subs=%#v|spend=%#v", stats.Subscriptions, stats.Spend)
	return b.String()
}

func mobileStatusNumber(n float64) string {
	value := int64(n)
	if value >= 1000000 {
		return fmt.Sprintf("%.1fm", n/1000000)
	}
	if value >= 1000 {
		return fmt.Sprintf("%.1fk", n/1000)
	}
	return fmt.Sprint(value)
}

func mobileGaugeCells(ratio float64, cells int) int {
	filled := int(math.Round(ratio * float64(cells)))
	return max(0, min(cells, filled))
}
