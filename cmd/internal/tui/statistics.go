package tui

import (
	"fmt"
	"math"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// CurrentContextWindow uses the completed call's reported limit, then the
// selected model's catalog entry. A budgeting fallback is not a model limit.
func (s Snapshot) CurrentContextWindow() int64 {
	if g := currentStatistics(s); g != nil && g.ContextWindow > 0 {
		return g.ContextWindow
	}
	if s.Selection != nil {
		return max(0, s.Selection.ContextWindow)
	}
	return 0
}

// Show only a completed reply. Progress can contain many tentative estimates
// per second; switching to it would also blank the last sample between tools.
func statisticsBar(s Snapshot, u UIState, l layout) line {
	t := u.Theme
	unknown := t.symbol("—", "-")
	input, rate, cache := unknown, unknown, unknown
	compact := func(n int64) string {
		return strings.ReplaceAll(strings.ReplaceAll(number(n), ".0k", "k"), ".0m", "m")
	}
	window := s.CurrentContextWindow()
	// Layout reserves the last cell to prevent auto-wrap. Use the physical
	// terminal width when choosing which labels and gauges to show.
	wide, medium := l.width >= 103, l.width >= 79
	var contextBar, speedBars, cacheBar line
	if stats := currentStatistics(s); stats != nil {
		if n, known := stats.ContextInput(); known {
			input = compact(n)
			if wide && window > 0 {
				contextBar = footerGauge(float64(n)/float64(window), false, t)
			}
		}
		if value, known := stats.OutputTPS(); known {
			rate = fmt.Sprintf("%.1f tok/s", value)
			if stats.Source != "provider_api" {
				rate = "~" + rate
			}
		}
		if medium {
			speedBars = generationBars(s, t)
		}
		if s.Replies.Input > 0 {
			ratio := float64(s.Replies.Read) / float64(s.Replies.Input)
			cache = fmt.Sprintf("%.1f%%", 100*ratio)
			if medium {
				cacheBar = footerGauge(ratio, true, t)
			}
		}
	}

	// Align numeric ends, including missing values, so that a new sample
	// cannot move the adjacent columns. The right column stays at the edge.
	if window > 0 {
		input += "/" + compact(window)
	}
	values := [3]string{cache, rate, input}
	fields := [3]int{6, 12, 11}
	gap, inset := 4, 1
	if l.width >= 119 {
		gap = 5
	} else if medium {
		gap = 3
	} else if l.width < 36 {
		gap, inset = 1, 0
		fields = [3]int{}
		if len([]rune(strings.Join(values[:], " "))) > l.width {
			values[1] = strings.TrimSuffix(rate, " tok/s")
		}
	}
	var out line
	pad := func(n int) {
		for range n {
			out = append(out, glyph{text: " ", width: 1})
		}
	}
	// Labels contain double-width glyphs. Track terminal cells separately
	// from slice length when positioning the right-aligned context.
	appendColumn := func(i int, label string, bars line, reserved int) {
		if label != "" {
			out = append(out, textLine(label+" ", visualStyle(dimColor))...)
			pad(reserved - bars.width())
			out = append(out, bars...)
		}
		value := textLine(values[i], normal)
		pad(fields[i] - value.width())
		out = append(out, value...)
	}
	pad(inset)
	if medium {
		appendColumn(0, "キャッシュヒット", cacheBar, 11)
		pad(gap)
		appendColumn(1, "速度", speedBars, 9)
	} else {
		appendColumn(0, "", nil, 0)
		pad(gap)
		appendColumn(1, "", nil, 0)
	}
	label, size := "", max(fields[2], len([]rune(values[2])))
	if wide {
		label = "コンテキスト"
		size += 13 + 11
	}
	pad(max(1, l.width-inset-size-out.width()))
	appendColumn(2, label, contextBar, 11)
	return out.clip(l.width)
}

func currentStatistics(s Snapshot) *llm.GenerationStatistics {
	stats := s.LastGeneration
	if stats != nil && stats.Model != "" && s.Selection != nil && stats.Model != s.Selection.Model {
		return nil
	}
	return stats
}

// Cache reflects the fraction of the final tick. Low-color terminals
// encode the same distinction in the glyph rather than relying on shades.
func footerGauge(ratio float64, partial bool, t Theme) line {
	amount := int(math.Round(min(1, max(0, ratio)) * 1000))
	if !partial {
		amount = (amount + 50) / 100 * 100
	}
	bar := make(line, 0, 11)
	for i := range 10 {
		pct := min(100, max(0, amount-i*100))
		level := (pct + 5) / 10
		if pct != 0 && pct != 100 {
			level = min(9, max(1, level))
		}
		mark := "▍"
		if t.ASCII || t.Plain || t.NoColor || t.Depth == Color16 {
			switch pct {
			case 0:
				mark = t.symbol("░", ".")
			case 100:
				mark = t.symbol("█", "#")
			default:
				step := min(7, max(1, (pct*8+50)/100))
				mark = t.symbol(string([]rune(" ▏▎▍▌▋▊▉")[step]), "+")
			}
		}
		bar = append(bar, glyph{text: mark, width: 1, style: visualStyle(gaugeEmpty + colorRole(level))})
	}
	return append(bar, glyph{text: " ", width: 1})
}

func generationBars(s Snapshot, t Theme) line {
	history := s.SpeedHistory
	if stats := currentStatistics(s); stats != nil && len(history) == 0 {
		history = []llm.GenerationStatistics{*stats}
	}
	if len(history) > 8 {
		history = history[len(history)-8:]
	}
	maximum := 0.0
	for _, stats := range history {
		if rate, known := stats.OutputTPS(); known {
			maximum = max(maximum, rate)
		}
	}
	var out line
	for _, stats := range history {
		rate, known := stats.OutputTPS()
		mark := t.symbol("—", "-")
		if known {
			level := 0
			if maximum > 0 {
				level = int(math.Round(rate / maximum * 6))
			}
			mark = string([]rune("▁▂▃▄▅▆▇")[level])
			if t.ASCII {
				mark = string([]rune(".:--==#")[level])
			}
		}
		out = append(out, glyph{text: mark, width: 1, style: visualStyle(gaugeFull)})
	}
	if len(out) > 0 {
		out = append(out, glyph{text: " ", width: 1})
	}
	return out
}
