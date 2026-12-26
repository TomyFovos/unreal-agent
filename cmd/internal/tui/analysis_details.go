package tui

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func (p *analysisPainter) contextView(r analysis.Report, c analysis.ContextSignal) {
	measurements := r.ContextMeasurements
	if r.Tree != nil && r.Tree.ContextMeasurements != nil {
		measurements = r.Tree.ContextMeasurements
	}
	d := r.Dashboard
	if d == nil {
		d = &analysis.Dashboard{}
	}
	first, steady := c.First, c.Steady
	for _, v := range d.Contexts {
		first.Add(v.Signal.First)
		steady.Add(v.Signal.Steady)
	}
	idx := p.focus(len(d.Contexts) + 1)
	selected := p.tr("Main", "メイン")
	if idx > 0 {
		x := d.Contexts[idx-1]
		selected = fmt.Sprintf(p.tr("Child #%d", "子 #%d"), idx)
		for _, row := range d.Children {
			if row.ID == x.ID {
				selected += "  " + analysisChildTitle(row)
				break
			}
		}
		c = x.Signal
	}
	p.note(fmt.Sprintf(p.tr("%s · %d rebuilds", "%s · 再構築%d回"), selected, len(c.Boundaries)), strong)
	p.section("Request input · tokens", "リクエストごとの入力トークン数")
	markers := make([]time.Time, 0, len(c.Boundaries))
	for _, b := range c.Boundaries {
		markers = append(markers, b.At)
	}
	p.chart(graph{height: 5, format: tokensText, markers: markers, includeMarkers: true,
		series: []chartSeries{{points: datedSamples(c.Requests), st: youStyle, mark: '#'}}})
	p.add(p.theme.symbol("┬", "+")+" "+p.tr("boundary", "再構築境界"), meta)
	p.blank()
	p.section("Rebuild causes · multiple possible", "再構築の理由（複数あり）")
	causes := make(map[string]int)
	for _, b := range c.Boundaries {
		for i, cause := range b.Causes {
			if cause != "" && !slices.Contains(b.Causes[:i], cause) {
				causes[cause]++
			}
		}
	}
	for _, cause := range slices.Sorted(maps.Keys(causes)) {
		label := cause
		if p.ja {
			switch cause {
			case "threshold":
				label = "しきい値到達"
			case "mid_turn":
				label = "応答途中"
			case "admission":
				label = "入力受け入れ時"
			case "header_change":
				label = "ヘッダーの変更"
			case "provider_overflow":
				label = "接続先の上限超過"
			}
		}
		p.note(fmt.Sprintf(p.tr("%s  %d / %d", "%s  %d回（全%d回）"), label, causes[cause], len(c.Boundaries)), normal)
	}
	if len(causes) == 0 {
		p.add(absentMeasure, meta)
	}
	p.blank()
	p.section("Cache read share · first after boundary vs steady", "キャッシュ読取率　再構築後の初回とそれ以外")
	show := func(label string, a, b analysis.CacheTotals, x, y, u, v analysis.Metric) {
		p.note(label, strong)
		p.cacheGauge(p.tr("First", "初回"), 10, x)
		p.cacheGauge(p.tr("Steady", "その他"), 10, y)
		p.note(fmt.Sprintf(p.tr("Measured %d / %d · writes %s / %s", "読取率の計測件数 %d・%d  書込 %s・%s"), a.Count, b.Count, metricText(u, tokensText), metricText(v, tokensText)), meta)
	}
	show(selected, c.First, c.Steady, c.FirstRead, c.SteadyRead, c.FirstWrites, c.OtherWrites)
	if len(d.Contexts) > 0 {
		show(p.tr("Team", "チーム全体"), first, steady, first.Rate(), steady.Rate(), d.BoundaryWrites, d.OtherWrites)
	}
	p.section("Latest rebuild · estimated tokens", "直近の再構築で残した量（推定トークン数）")
	total := c.L1.Value + c.L2.Value
	suffix := "L1 " + metricText(c.L1, tokensText) + "  L2 " + metricText(c.L2, tokensText)
	p.barRow("", 0, suffix, meta, total, barPart{c.L1.Value, "█", "#", youStyle}, barPart{c.L2.Value, "▓", "=", liveStyle})
	if p.options.detail {
		p.note(p.tr("Rebuild threshold W ", "再構築しきい値 W ")+metricText(c.Threshold, tokensText)+p.tr(" · increment after the first rebuild", "（2回目以降は前回からの増分）"), meta)
		p.contextPolicies(measurements)
	}
	if idx == 0 && r.ContextPackage != nil && r.ContextPackage.Excluded > 0 {
		d := r.ContextPackage
		if d.CanonicalUnits > 0 {
			p.add(fmt.Sprintf(p.tr("Security exclusions %d / %d", "セキュリティ除外 %d / %d"), d.Excluded, d.CanonicalUnits), warningStyle)
		}
	}
	if c.Legacy > 0 {
		p.add(fmt.Sprintf(p.tr("legacy summary-strategy records: %d", "旧要約方式の記録 %d 件"), c.Legacy), meta)
	}
}

func (p *analysisPainter) contextPolicies(c *analysis.ContextMeasurements) {
	if c == nil {
		return
	}
	wrap := func(text string) {
		p.rows = append(p.rows, wrapLine(textLine(SafeText(text), meta), p.width, false, 2)...)
	}
	settings := func(policy sessionstore.WindowPolicy) {
		wrap(fmt.Sprintf(p.tr("  Recent %d · excerpt %d chars · rewarm %dm · input cap %d · fallback %d · reserves %d + %d",
			"  直近 %d · 抜粋 %d 字 · 再加温 %d 分 · 入力上限 %d · 既定窓 %d · 予約 %d + %d"),
			policy.RecentEventCount, policy.ToolOutputExcerptChars, policy.CacheRewarmMinutes,
			policy.InputBudget, policy.FallbackWindow, policy.ResponseReserve, policy.ProtocolReserve))
		if policy.ChildArtifactWindows > 1 {
			wrap(fmt.Sprintf(p.tr("  Child artifacts · %d rebuilds", "  子の成果物 · 再構築 %d 回まで保持"), policy.ChildArtifactWindows))
		}
	}
	if len(c.ActivePolicies) > 0 {
		p.section("Latest applied policy by route and role", "ルート・役割別の適用済みポリシー")
		for _, route := range c.ActivePolicies {
			name := route.Provider
			if name == "" {
				name = p.tr("Default", "既定")
			}
			if route.Role != "" {
				name += " / " + route.Role
			}
			wrap(name + "  " + windowPolicyText(route.Policy))
			settings(route.Policy)
		}
		p.blank()
	}
	showedPeriods := false
	for _, s := range c.Sessions {
		if len(s.PolicyPeriods) == 0 {
			continue
		}
		if !showedPeriods {
			p.section("Rebuilds by policy period", "ポリシー期間別の再構築")
			showedPeriods = true
		}
		p.add(p.tr("Session ", "セッション ")+string(s.Session), strong)
		for _, period := range s.PolicyPeriods {
			policy := p.tr("unknown policy", "ポリシー不明")
			if period.Policy != nil {
				policy = windowPolicyText(*period.Policy)
			}
			dates := absentMeasure
			if period.From != nil {
				dates = displayTime(*period.From, "01/02 15:04:05")
			}
			if period.Until != nil {
				dates += " → " + displayTime(*period.Until, "01/02 15:04:05")
			}
			name := knownLabel(period.Provider)
			if period.Role != "" {
				name += " / " + knownLabel(period.Role)
			}
			wrap(name + "  " + dates + "  " + policy)
			if period.Policy != nil {
				settings(*period.Policy)
			}
			metric := func(key string, format func(float64) string) string {
				n := period.Numbers[key]
				if n.Value == nil {
					return absentMeasure
				}
				return metricText(analysis.Metric{Value: *n.Value, Known: true, Unknown: n.Missing}, format)
			}
			wrap(fmt.Sprintf(p.tr("  Rebuilds %s · mean after %s tokens · first cache read %s · L3 show %s / find %s",
				"  再構築 %s 回 · 直後平均 %s トークン · 初回読取率 %s · L3 show %s / find %s"),
				metric("rebuilds", tokensText), metric("boundary_after_tokens", tokensText),
				metric("first_cache_read_share", percentText), metric("record_show_calls", tokensText), metric("record_find_calls", tokensText)))
		}
	}
	if showedPeriods {
		p.blank()
	}
}

func windowPolicyText(policy sessionstore.WindowPolicy) string {
	return fmt.Sprintf("W %d · ×%g · L2 %d", policy.WindowThresholdTokens, policy.PostRebuildRatio, policy.L2TargetTokens)
}

func (p *analysisPainter) agents(now time.Time, d *analysis.Dashboard, ledger *subagent.UsageReport) {
	_, _, tokens, total := usageGroups(d)
	ranked := rankedChildren(d.Children, tokens)
	if len(ranked) == 0 {
		p.add(absentMeasure, meta)
		return
	}
	durationOf := func(c analysis.ChildSignal) analysis.Metric {
		end := c.End
		if c.State == "running" {
			end = now
		}
		if c.Start.IsZero() || end.IsZero() || end.Before(c.Start) {
			return analysis.Metric{}
		}
		return analysis.Metric{Known: true, Value: end.Sub(c.Start).Seconds()}
	}
	longest := 0.0
	for _, c := range ranked {
		longest = max(longest, durationOf(c).Value)
	}
	budgetWidth := 0
	childUsage := make(map[session.ID]subagent.SessionUsage)
	if ledger != nil {
		budgetWidth = 16
		for _, row := range ledger.Sessions {
			childUsage[row.ID] = row
		}
	}
	wide := p.width >= 145+budgetWidth
	roleWidth, modelWidth := 11, 19
	modelLabel := func(c analysis.ChildSignal) string {
		if c.Effort == "" {
			return knownLabel(c.Model)
		}
		return knownLabel(c.Model) + p.theme.symbol("·", "/") + c.Effort
	}
	for _, child := range ranked {
		modelWidth = max(modelWidth, uniseg.StringWidth(modelLabel(child))+1)
	}
	modelWidth = min(modelWidth, max(10, p.width-49-budgetWidth))
	titleWidth := min(34, max(10, p.width-modelWidth-roleWidth-26-budgetWidth))
	if wide {
		titleWidth = min(titleWidth, max(10, p.width-modelWidth-78-budgetWidth))
	}
	if p.width < 60 {
		titleWidth, roleWidth, modelWidth = max(9, p.width-24-budgetWidth), 0, 0
	}
	rowLabel := func(title, role, model, state string, st style) line {
		label := p.titleCell(title, titleWidth, strong)
		return joined(label, padCell("", titleWidth-label.width()+1, normal), padCell(role, roleWidth, normal), padCell(model, modelWidth, normal), padCell(state, 11, st))
	}
	header := rowLabel(p.tr("Title", "タイトル"), p.tr("Role", "役割"), p.tr("Model·effort", "モデル・effort"), p.tr("State", "状態"), strong)
	if budgetWidth > 0 {
		header = append(header, padCell(p.tr("Calls / budget", "呼出 / 予算"), budgetWidth, strong)...)
	}
	if wide {
		header = append(header, padCell(p.tr("Result", "結果"), 13, strong)...)
		header = append(header, padCell(p.tr("Time / max", "時間 / 最大"), 19, strong)...)
		header = append(header, padCell(p.tr("Weighted / total", "加重 / 全体"), 21, strong)...)
		header = append(header, padCell(p.tr("Cache", "読取率"), 9, strong)...)
		header = append(header, textLine(p.tr("Since last", "最終活動から"), strong)...)
	} else {
		header = append(header, textLine(p.tr("Result", "結果"), strong)...)
	}
	p.rows = append(p.rows, header.clip(p.width))
	for _, child := range ranked {
		state, result := p.childStatus(child)
		stateColor := normal
		if child.Result == "failed" {
			stateColor = failureStyle
		}
		model := modelLabel(child)
		if uniseg.StringWidth(model) >= modelWidth {
			model = knownLabel(child.Model)
		}
		childLedger, observed := childUsage[child.ID]
		if childLedger.State == "queued" {
			state = p.tr("Queued", "待機列")
		}
		row := rowLabel(analysisChildTitle(child), knownLabel(child.Role), model, state, stateColor)
		if budgetWidth > 0 {
			text, st := absentMeasure, normal
			if observed {
				budget := p.tr("none", "なし")
				if childLedger.BudgetSteps > 0 {
					budget = strconv.Itoa(childLedger.BudgetSteps)
				}
				calls := strconv.Itoa(childLedger.Subtree.Calls)
				if childLedger.Partial {
					if childLedger.Subtree.Calls == 0 {
						calls = absentMeasure
					} else {
						calls += "+"
					}
				}
				text = calls + "/" + budget
				if childLedger.BudgetSteps > 0 && childLedger.Subtree.Calls > childLedger.BudgetSteps {
					text = "! " + text
					st = warningStyle
				}
			}
			row = append(row, padCell(text, budgetWidth, st)...)
		}
		row = append(row, padCell(result, 13, stateColor)...)
		m := tokens[child.ID]
		cache, share := m.Cache.Percent(), ratioMetric(m.Weighted, total.Weighted)
		d := durationOf(child)
		took := metricText(d, secondsText)
		amount := metricText(m.Weighted, tokensText)
		cacheLabel := metricText(cache, percentText) + p.severity(cacheStyle(cache))
		age, ageStyle := absentMeasure, meta
		if child.State == "running" && !child.LastActivity.IsZero() && !child.LastActivity.After(now) {
			gap := now.Sub(child.LastActivity)
			ageStyle = staleStyle(gap)
			age = duration(gap) + p.severity(ageStyle)
		}
		var detailed line
		component := func(width int, value, scale float64, label string, st style) {
			bar := p.stack(width, scale, barPart{value, "█", "#", st})
			detailed = append(detailed, bar...)
			detailed = append(detailed, textLine(strings.Repeat(" ", width-bar.width()), normal)...)
			detailed = append(detailed, textLine(" "+label+"  ", st)...)
		}
		if wide {
			component(6, d.Value, longest, took, youStyle)
			detailed = append(detailed, padCell("", max(0, 19-detailed.width()), normal)...)
			before := detailed.width()
			component(6, m.Weighted.Value, total.Weighted.Value, amount+" "+metricText(share, percentText), liveStyle)
			detailed = append(detailed, padCell("", max(0, 21-(detailed.width()-before)), normal)...)
			detailed = append(detailed, padCell(cacheLabel, 9, cacheStyle(cache))...)
			p.rows = append(p.rows, joined(row, detailed, textLine(age, ageStyle)).clip(p.width))
		} else {
			p.rows = append(p.rows, row.clip(p.width))
			if p.width >= 54 {
				component(5, d.Value, longest, took, youStyle)
			}
			component(5, m.Weighted.Value, total.Weighted.Value, amount+" "+metricText(share, percentText), liveStyle)
			detailed = append(detailed, textLine(p.tr("Cache ", "読取 ")+cacheLabel+"  ", cacheStyle(cache))...)
			if child.State == "running" {
				detailed = append(detailed, textLine(p.tr("Last ", "活動 ")+age, ageStyle)...)
			}
			p.rows = append(p.rows, joined(textLine("  ", normal), detailed).clip(p.width))
		}
	}
	if !wide {
		p.add(p.tr("Bars · time vs longest, weighted tokens vs Session", "棒 · 時間は最長比、加重トークンは全体比"), meta)
	}
}

func knownLabel(s string) string {
	if s == "" || s == "unknown" {
		return absentMeasure
	}
	return s
}

func (p *analysisPainter) childStatus(c analysis.ChildSignal) (state, result string) {
	switch c.State {
	case "running":
		state = p.tr("Running", "稼働中")
	case "stopped":
		state = p.tr("Stopped", "停止")
	case "ended":
		state = p.tr("Ended", "終了")
	default:
		state = knownLabel(c.State)
	}
	result = p.resultName(c.Result)
	return
}

func (p *analysisPainter) resultName(key string) string {
	switch key {
	case "completed":
		return p.tr("Completed", "完了")
	case "failed", "error":
		return p.tr("Failed", "失敗")
	case "canceled":
		return p.tr("Canceled", "取消")
	case "running":
		return p.tr("Running", "稼働中")
	case "unknown":
		return p.tr("Unknown", "不明")
	}
	return knownLabel(key)
}

func secondsText(v float64) string {
	if v > 0 && v < 1 {
		return fmt.Sprintf("%.2fs", v)
	}
	return duration(time.Duration(v * float64(time.Second)))
}

type toolGroup struct {
	calls, canceled                             int
	durations                                   []float64
	name                                        string
	elapsed                                     analysis.Metric
	failed, resolved, unfinished, unknownResult int
}

func failureRate(failed, resolved int) analysis.Metric {
	if resolved <= 0 {
		return analysis.Metric{}
	}
	return analysis.Metric{Known: true, Value: 100 * float64(failed) / float64(resolved)}
}

func (p *analysisPainter) tools(d *analysis.Dashboard, legacy []analysis.Tool) {
	totals := make(map[string]*toolGroup)
	var slow []analysis.ToolSample
	var total float64
	for _, call := range d.Tools {
		if call.ChildWait {
			continue
		}
		group := totals[call.Name]
		if group == nil {
			group = &toolGroup{name: knownLabel(call.Name)}
			totals[call.Name] = group
		}
		group.calls++
		m := call.Duration()
		if m.Known {
			group.durations = append(group.durations, m.Value)
			group.elapsed.Known = true
			group.elapsed.Value += m.Value
			total += m.Value
			slow = append(slow, call)
		} else {
			group.elapsed.Unknown++
		}
		switch call.Result {
		case "failed":
			group.failed++
			group.resolved++
		case "completed":
			group.resolved++
		case "canceled":
			group.canceled++
		case "unknown":
			group.unknownResult++
		case "":
			group.unfinished++
		}
	}
	if len(d.Tools) == 0 {
		for _, tool := range legacy {
			elapsed := analysis.Metric{Value: tool.Elapsed.Value.Seconds(), Known: tool.Elapsed.Known}
			if tool.ElapsedPartial {
				elapsed.Unknown++
			}
			totals[tool.Name] = &toolGroup{name: tool.Name, calls: tool.Calls, canceled: tool.Canceled, elapsed: elapsed, failed: tool.Failed, resolved: tool.Completed + tool.Failed, unfinished: tool.Unresolved}
			total += elapsed.Value
		}
	}
	groups := make([]*toolGroup, 0, len(totals))
	for _, group := range totals {
		groups = append(groups, group)
	}
	slices.SortFunc(groups, func(a, b *toolGroup) int {
		return cmp.Or(compareUsage(a.elapsed, b.elapsed), cmp.Compare(a.name, b.name))
	})
	p.section("Tool time · share of measured call time", "ツール時間 · 計測済みの呼出時間に占める割合")
	for _, group := range groups {
		label := min(28, p.width/3)
		share := ratioMetric(group.elapsed, analysis.Metric{Known: total > 0, Value: total})
		p.barRow(group.name, label, metricText(group.elapsed, secondsText)+"  "+metricText(share, percentText), normal, total,
			barPart{group.elapsed.Value, "█", "#", youStyle})
		calls := absentMeasure
		if group.calls > 0 {
			calls = strconv.Itoa(group.calls)
		}
		info := fmt.Sprintf(p.tr("Calls %s  failed %d/%d  canceled %d", "呼出 %s回  失敗 %d/%d  取消 %d"), calls, group.failed, group.resolved, group.canceled)
		if n := len(group.durations); n > 0 {
			slices.Sort(group.durations)
			info += p.tr("  median ", "  中央値 ") + secondsText((group.durations[(n-1)/2]+group.durations[n/2])/2) + p.tr("  max ", "  最長 ") + secondsText(group.durations[n-1])
		}
		p.note(info, meta)
		rate := failureRate(group.failed, group.resolved)
		rate.Unknown = group.unfinished + group.unknownResult
		st := rateStyle(rate)
		suffix := metricText(rate, percentText) + p.severity(st)
		if group.unknownResult > 0 {
			suffix += fmt.Sprintf(p.tr("  %d result unknown", "  結果不明 %d"), group.unknownResult)
		}
		if group.unfinished > 0 {
			suffix += fmt.Sprintf(p.tr("  %d incomplete", "  未完了 %d"), group.unfinished)
		}
		p.gauge(p.tr("  Failure rate", "  失敗率"), label, rate, suffix, st)
	}
	if len(groups) == 0 {
		p.add(absentMeasure, meta)
	}
	if !p.options.detail {
		return
	}
	p.blank()
	p.section("Slowest calls · relative to the longest", "最も遅い呼出 · 最長の呼出との比較")
	if len(slow) == 0 {
		p.add(absentMeasure, meta)
		return
	}
	slices.SortFunc(slow, func(a, b analysis.ToolSample) int {
		return cmp.Or(cmp.Compare(b.Duration().Value, a.Duration().Value), b.End.Compare(a.End), cmp.Compare(a.Name, b.Name))
	})
	maximum := slow[0].Duration().Value
	for _, call := range slow[:min(5, len(slow))] {
		d := call.Duration()
		p.barRow(call.Name, min(28, p.width/3), metricText(d, secondsText), normal, maximum, barPart{d.Value, "█", "#", youStyle})
	}
}

func eventKind(kind string) string {
	switch kind {
	case "provider retry":
		return "provider"
	case "child failure":
		return "child"
	default:
		return kind
	}
}

func (p *analysisPainter) failureBars(r analysis.Report, d *analysis.Dashboard, complete, all bool) {
	p.section("Failures · last hour / Session · hourly rate", "失敗 · 直近1時間 / 全体 · 1時間の失敗率")
	kinds := []string{"tool", "child", "provider"}
	labels := []string{p.tr("Tools", "ツール"), p.tr("Children", "子"), p.tr("Provider", "プロバイダ")}
	resolved := make(map[string]int)
	for _, t := range d.Tools {
		if (t.Result == "failed" || t.Result == "completed") && recentHour(t.End, r.At) {
			resolved["tool"]++
		}
	}
	for _, c := range d.Children {
		if (c.Result == "failed" || c.Result == "completed") && recentHour(c.End, r.At) {
			resolved["child"]++
		}
	}
	if all {
		kinds = append(kinds, "crash", "connection", "session")
		labels = append(labels, p.tr("Crashes", "クラッシュ"), p.tr("Connection", "接続"), p.tr("Session", "セッション"))
	}
	for i, kind := range kinds {
		last, total, undated := 0, 0, false
		for _, e := range d.Failures {
			if eventKind(e.Kind) != kind {
				continue
			}
			total++
			undated = undated || e.At.IsZero()
			if recentHour(e.At, r.At) {
				last++
			}
		}
		lastText, totalText := fmt.Sprint(last), fmt.Sprint(total)
		if !complete {
			if total == 0 {
				lastText, totalText = absentMeasure, absentMeasure
			} else {
				lastText, totalText = "~"+lastText, "~"+totalText
			}
		}
		if undated && complete {
			lastText = "~" + lastText
		}
		if kind == "provider" {
			resolved[kind] = last
			for _, at := range d.ProviderOK {
				if recentHour(at, r.At) {
					resolved[kind]++
				}
			}
		}
		rate := failureRate(last, resolved[kind])
		if !complete || undated {
			rate.Unknown++
		}
		st := rateStyle(rate)
		suffix := lastText + " / " + totalText
		if i < 3 {
			suffix += "  " + metricText(rate, percentText) + p.severity(st)
		}
		p.barRow(labels[i], 15, suffix, st, float64(total), barPart{float64(last), "█", "#", st}, barPart{float64(total - last), "░", "-", meta})
	}
}

func (p *analysisPainter) errors(r analysis.Report, d *analysis.Dashboard, complete bool) {
	p.incidents(r, d)
	if p.options.detail {
		p.failureBars(r, d, complete, true)
	}
	p.blank()
	p.section("Recorded errors · recovery not inferred", "エラー記録（復旧の判定は別）")
	events := slices.Clone(d.Failures)
	slices.SortFunc(events, func(a, b analysis.Event) int {
		return cmp.Or(b.At.Compare(a.At), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	shown := 0
	for _, e := range events {
		if e.Kind == "tool" && !p.options.detail {
			continue
		}
		label := e.Kind
		if p.ja {
			switch e.Kind {
			case "child", "child failure":
				label = "子の失敗"
			case "provider retry":
				label = "接続先の再試行"
			case "tool":
				label = "ツール"
			case "provider":
				label = "接続先"
			}
		}
		p.add(analysisTime(e.At, r.At)+"  "+label+"  "+safeDiagnostic(knownLabel(e.Name)), failureStyle)
		shown++
	}
	if shown == 0 {
		p.add(absentMeasure, meta)
	}
}

func (p *analysisPainter) timeView(r analysis.Report, d *analysis.Dashboard, complete bool) {
	start, end, index := analysisRange(r, d, p.options.focus)
	rangeName := []string{p.tr("Session", "全体"), p.tr("Last hour", "直近1時間"), p.tr("Last day", "直近24時間"), p.tr("Since last input", "直近の入力以降")}[index]
	spans := d.Wall.Partition(end, complete)
	if len(spans) == 0 {
		p.add(absentMeasure, meta)
		return
	}
	totals := analysis.SpanTotals(spans, start, end)
	parts := [analysis.TimeKinds]barPart{
		{0, "░", "-", meta}, {0, "·", ".", meta}, {0, "█", "#", liveStyle},
		{0, "▓", "=", youStyle}, {0, "▒", "+", successStyle}, {0, "▰", "~", warningStyle}, {0, "▮", "|", failureStyle},
	}
	labels := [analysis.TimeKinds]string{p.tr("Idle", "アイドル"), p.tr("Unattributed", "内訳不明"), p.tr("Model generation", "モデル生成"),
		p.tr("Tools", "ツール"), p.tr("Waiting for children", "子の完了待ち"), p.tr("Usage limit", "利用制限待ち"), p.tr("Approval", "承認待ち")}
	stack := func(times [analysis.TimeKinds]time.Duration) []barPart {
		values := parts
		for i, t := range times {
			if p.options.hideIdle && i == int(analysis.TimeIdle) {
				continue
			}
			values[i].value = t.Seconds()
		}
		return values[:]
	}
	total := end.Sub(start).Seconds()
	if p.options.hideIdle {
		total -= totals[analysis.TimeIdle].Seconds()
		p.add(p.tr("Excluding idle time", "休止時間を除外"), meta)
	}
	if total <= 0 {
		p.add(absentMeasure, meta)
		return
	}
	p.barRow(rangeName, 14, secondsText(total)+"  100%", normal, total, stack(totals)...)
	for i, part := range parts {
		if p.options.hideIdle && i == int(analysis.TimeIdle) {
			continue
		}
		share := absentMeasure
		if totals[i] > 0 {
			share = secondsText(totals[i].Seconds()) + "  " + percentText(100*totals[i].Seconds()/total)
		}
		p.add(p.theme.symbol(part.mark, part.ascii)+" "+labels[i]+"  "+share, part.st)
	}
	p.blank()
	p.timeBreakdown(r, d, start, end, spans)
	p.section("Per hour · identical consecutive hours grouped", "時間別 · 同じ内訳の連続時間はまとめて表示")
	for at, cursor := end.Add(-time.Nanosecond).Truncate(time.Hour), len(spans)-1; at.Add(time.Hour).After(start); {
		through := at.Add(time.Hour)
		for cursor > 0 && !spans[cursor].Start.Before(through) {
			cursor--
		}
		first, from := at, cursor
		latest := spans[cursor]
		if !latest.Start.After(at) && !latest.End.Before(through) {
			first = latest.Start.Truncate(time.Hour)
			if first.Before(latest.Start) {
				first = first.Add(time.Hour)
			}
		} else {
			for from > 0 && spans[from-1].End.After(at) {
				from--
			}
		}
		lo, hi := at, through
		if lo.Before(start) {
			lo = start
		}
		if hi.After(end) {
			hi = end
		}
		if first.Before(start.Truncate(time.Hour)) {
			first = start.Truncate(time.Hour)
		}
		times := analysis.SpanTotals(spans[from:cursor+1], lo, hi)
		values := stack(times)
		label := displayTime(at, "01/02 15:04")
		suffix := secondsText(partsTotal(values)) + " / 1h"
		if first.Before(at) {
			label = displayTime(first, "01/02 15:04") + p.theme.symbol("–", "-") + displayTime(through, "01/02 15:04")
			suffix += fmt.Sprintf(" ×%gh", through.Sub(first).Hours())
		}
		p.barRow(label, uniseg.StringWidth(label)+2, suffix, normal, time.Hour.Seconds(), values...)
		at, cursor = first.Add(-time.Hour), from
	}
}

func analysisRange(r analysis.Report, d *analysis.Dashboard, focus int) (time.Time, time.Time, int) {
	start, end := d.Wall.Start, d.Wall.End
	if end.IsZero() {
		end = d.Wall.LastRecord
	}
	if d.State == "running" || d.State == "usage_limit_wait" {
		end = r.At
	}
	index := (focus%4 + 4) % 4
	switch index {
	case 1:
		start = end.Add(-time.Hour)
		if start.Before(d.Wall.Start) {
			start = d.Wall.Start
		}
	case 2:
		start = end.Add(-24 * time.Hour)
		if start.Before(d.Wall.Start) {
			start = d.Wall.Start
		}
	case 3:
		index = 0
		if r.Tree != nil && r.Tree.Work != nil && len(d.Actors) > 0 {
			for _, req := range r.Tree.Work.Requests {
				if req.Session == d.Actors[0].Ref && !req.At.After(end) && req.At.After(start) {
					index = 3
					start = req.At
				}
			}
		}
	}

	return start, end, index
}
