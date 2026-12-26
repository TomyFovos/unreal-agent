package tui

import (
	"cmp"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"maps"
	"slices"
	"strings"
)

type usageRoute struct {
	purpose string
	analysis.ModelKey
}
type usageStats struct {
	mix   analysis.TokenMix
	calls analysis.CallGroup
}

func (p *analysisPainter) usageViews(r analysis.Report, d *analysis.Dashboard, complete bool) {
	routes := map[usageRoute]*usageStats{}
	groups := map[string]*usageStats{}
	purposes := map[session.ID]string{}
	row := func(k usageRoute) *usageStats {
		if routes[k] == nil {
			routes[k] = new(usageStats)
		}
		if groups[k.purpose] == nil {
			groups[k.purpose] = new(usageStats)
		}
		return routes[k]
	}
	for _, a := range d.Actors {
		purpose := knownLabel(a.Purpose)
		if a.Revision > 0 {
			purpose += fmt.Sprintf(" · v%d", a.Revision)
		}
		purposes[a.ID] = purpose
		for _, g := range a.Calls {
			row(usageRoute{purpose, g.ModelKey}).calls.Add(g)
			groups[purpose].calls.Add(g)
		}
	}
	var total analysis.TokenMix
	for _, u := range d.Usage {
		purpose := purposes[u.Session]
		if purpose == "" {
			purpose = knownLabel(u.Role)
		}
		key := u.ModelKey
		key.Effort = ""
		row(usageRoute{purpose, key}).mix.Add(u.Usage)
		groups[purpose].mix.Add(u.Usage)
		total.Add(u.Usage)
	}
	order := slices.SortedFunc(maps.Keys(groups), func(a, b string) int {
		return cmp.Or(compareUsage(groups[a].mix.Weighted, groups[b].mix.Weighted), cmp.Compare(a, b))
	})
	byRole := map[string][]usageRoute{}
	for k := range routes {
		byRole[k.purpose] = append(byRole[k.purpose], k)
	}
	p.section("Tokens excluding cache reads · share of session", "読取を除くトークン数と全体比")
	p.note(p.tr("Bars include all input and output", "棒の長さは読取を含む入力と出力の合計"), meta)
	parts := tokenParts(total)
	legends := []string{p.tr("R: cache read", "R：キャッシュから読み出した入力"), p.tr("W: cache write", "W：キャッシュに書き込んだ入力"), p.tr("U: uncached", "U：キャッシュを使わなかった入力"), p.tr("N: non-read input, write split unknown", "N：キャッシュから読み出していない入力（書き込み分の内訳は不明）"), p.tr("O: output", "O：出力")}
	var legend []string
	for i, part := range parts {
		if part.value > 0 {
			legend = append(legend, p.theme.symbol(part.mark, part.ascii)+" "+legends[i])
		}
	}
	if len(legend) > 0 {
		p.note(strings.Join(legend, "  "), meta)
	}
	if len(d.Actors) == 0 && len(r.RoleUsage) > 0 {
		p.section("By role", "役割別")
		for _, v := range r.RoleUsage {
			p.note(fmt.Sprintf(p.tr("%s  %s model calls · %s input tokens/call", "%s  呼出 %s回 · 平均入力 %s"), knownLabel(v.Role), metricText(v.Calls, func(v float64) string { return fmt.Sprint(v) }), metricText(v.InputTokensPerCall, tokensText)), normal)
		}
	}
	if len(order) == 0 {
		p.add(absentMeasure, meta)
		return
	}
	scale := 0.0
	for _, g := range groups {
		scale = max(scale, g.mix.Input.Value+g.mix.Output.Value)
	}
	for _, role := range order {
		rows := byRole[role]
		slices.SortFunc(rows, func(a, b usageRoute) int {
			return cmp.Or(compareUsage(routes[a].mix.Weighted, routes[b].mix.Weighted), cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model))
		})
		p.blank()
		if len(rows) > 1 {
			p.usageBar(role, *groups[role], total.Weighted, scale)
		}
		for _, k := range rows {
			name := "  " + analysisModel(k.ModelKey)
			if len(rows) == 1 {
				name = role + name
			}
			p.usageBar(name, *routes[k], total.Weighted, scale)
		}
	}
	if p.options.detail {
		models, _, _, _ := usageGroups(d)
		p.section("Hourly tokens excluding cache reads", "モデル別の時間推移（読取を除く）")
		for _, m := range models {
			trend, _ := analysis.HourlyTokens(d.Usage, r.CreatedAt, r.At, complete, &m.key)
			p.tokenGraph(analysisModel(m.key), trend)
		}
	}
}
func (p *analysisPainter) usageBar(name string, g usageStats, total analysis.Metric, scale float64) {
	m, c := g.mix, g.calls
	p.note(name+"  "+metricText(m.Weighted, tokensText)+"  "+metricText(ratioMetric(m.Weighted, total), percentText)+p.tr("  cache ", "  読取率 ")+metricText(m.Cache.Percent(), percentText), strong)
	parts := tokenParts(m)
	split := m.Read.Known && m.Read.Unknown == 0 && m.Input.Known && partsTotal(parts) == m.Input.Value+m.Output.Value
	if split && p.width >= 48 {
		p.barRow("", 0, "", normal, scale, parts...)
	}
	if p.options.detail || !split || p.width < 48 {
		raw := p.tr("Input ", "入力 ") + metricText(m.Input, tokensText)
		if split {
			raw = "R " + metricText(m.Read, tokensText) + "  W " + metricText(m.Write, tokensText) + "  U " + metricText(m.Uncached, tokensText)
			if m.UnsplitInput.Known {
				raw += "  N " + metricText(m.UnsplitInput, tokensText)
			}
		}
		p.note(raw+"  O "+metricText(m.Output, tokensText), meta)
	}
	mean := func(t int64, n int) string {
		if n == 0 {
			return absentMeasure
		}
		return tokensText(float64(t) / float64(n))
	}
	calls := absentMeasure
	if c.Total > 0 {
		calls = fmt.Sprint(c.Total)
		if c.Missing > 0 {
			calls += "+"
		}
	}
	p.note(fmt.Sprintf(p.tr("Calls %s  avg input %s  excluding reads %s (%d measured)", "呼出 %s回  平均入力 %s  読取を除く平均 %s（計測%d件）"), calls, mean(c.Input, c.Inputs), mean(c.NonRead, c.Pairs), c.Pairs), normal)
}
func (p *analysisPainter) subscriptions(r analysis.Report) {
	if len(r.SubscriptionUsage) == 0 {
		p.add(absentMeasure, meta)
	}
	for _, w := range r.SubscriptionUsage {
		window := subscriptionWindowLabel(w, Theme{ASCII: !p.ja})
		if window == "S" {
			window = p.tr("secondary", "副枠")
		} else if window == "P" {
			window = p.tr("primary", "主枠")
		}
		title := analysis.SubscriptionProviderName(w.Provider) + " " + window
		if w.State == "reset_since" {
			title += p.tr("  reset passed", "  リセット時刻経過")
		}
		if w.ResetsAt.After(r.At) {
			title += p.tr("  reset ", "  リセット ") + analysisTime(w.ResetsAt, r.At)
		}
		p.note(title, strong)
		active := false
		for _, cycle := range r.AllowanceCycles(w) {
			var known []analysis.Sample
			for _, s := range cycle.Samples {
				if s.Known {
					known = append(known, s)
				}
			}
			if len(known) == 0 {
				continue
			}
			first, last := known[0], known[len(known)-1]
			if !cycle.Reset.Equal(w.ResetsAt) || !cycle.Reset.After(r.At) {
				if p.options.detail {
					p.note(analysisTime(cycle.Reset, r.At)+p.tr("  last observed ", "  最終観測 ")+percentText(last.Value)+fmt.Sprintf(p.tr(" · %d samples", " · 観測%d件"), len(known)), meta)
				}
				continue
			}
			active = true
			if len(known) == 1 {
				text := p.tr("used ", "使用率 ") + percentText(last.Value)
				if w.Status == "rejected" {
					text += p.tr("  rejected", "  利用制限")
				}
				p.add(text, normal)
				continue
			}
			p.note(fmt.Sprintf(p.tr("%s  %s → %s (%+.1f points)", "%sで %s → %s（%+.1fポイント）"), secondsText(last.At.Sub(first.At).Seconds()), percentText(first.Value), percentText(last.Value), last.Value-first.Value), normal)
			p.chart(graph{height: 4, maximum: 100, format: percentText, series: []chartSeries{{points: cycle.Samples, st: liveStyle, mark: '#'}}})
		}
		if !active {
			if w.UsedPercent != nil && w.ResetsAt.IsZero() {
				p.add(p.tr("Used ", "使用率 ")+percentText(*w.UsedPercent), normal)
			} else {
				p.add(absentMeasure, meta)
			}
		}
		p.blank()
	}
}
