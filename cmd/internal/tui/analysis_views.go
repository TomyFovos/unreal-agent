package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

var analysisLabels = map[string]string{
	"Overview": "概要", "Usage": "トークン消費内訳", analysis.SubscriptionUsageView: "利用枠の推移", "Context": "コンテキスト使用状況", "Agents": "子エージェント別実績", "Tools": "ツール別実績", "Time": "経過時間の内訳", "Errors": "エラー履歴", "Turns": "ターン別トークン数", "Layers": "統括別のチーム利用量", "Export": "分析データの書き出し",
}

func analysisJapanese(getenv func(string) string) bool {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if locale := getenv(key); locale != "" {
			return strings.HasPrefix(strings.ToLower(locale), "ja")
		}
	}
	return false
}

func analysisViewName(view string, ja bool) string {
	if name := analysisLabels[view]; ja && name != "" {
		return name
	}
	return view
}

func analysisQuestion(view string, ja bool) string {
	return analysisViewName(view, ja)
}

func (p *analysisPainter) note(s string, st style) {
	p.rows = append(p.rows, wrapLine(textLine(safeDiagnostic(s), st), p.width, false, 2)...)
}

func (p *analysisPainter) focus(n int) int {
	if n <= 0 {
		return 0
	}
	return (p.options.focus%n + n) % n
}

func analysisRows(r analysis.Report, target analysisTarget, theme Theme) []line {
	p := analysisPainter{options: target.options, width: target.width, theme: theme, ja: target.ja}
	d := r.Dashboard
	if d == nil {
		d = &analysis.Dashboard{}
	}
	complete := !r.Partial && (r.Tree == nil || !r.Tree.Partial)
	if !complete {
		p.add(p.tr("Partial history · observed data", "履歴の一部 · 観測済みのデータ"), warningStyle)
	}
	switch target.view {
	case "Overview":
		p.overview(r, d, complete)
	case "Usage":
		p.usageViews(r, d, complete)
	case analysis.SubscriptionUsageView:
		p.subscriptions(r)
	case "Context":
		p.contextView(r, d.Context)
	case "Agents":
		p.assignments(r, d)
	case "Tools":
		if !p.repeatedTools(r, d) || p.options.detail {
			p.tools(d, r.ByTool)
		}
	case "Time":
		if target.raw {
			p.section("Raw events", "イベント記録")
			if len(r.Timeline) == 0 {
				p.add(absentMeasure, meta)
			}
			for _, event := range r.Timeline {
				at := absentMeasure
				if !event.At.IsZero() {
					at = displayTime(event.At, "01/02 15:04:05")
				}
				text := at + "  " + event.Kind + "  " + safeDiagnostic(event.Name)
				if event.Question != "" {
					p.rows = append(p.rows, wrapLine(textLine(text+"  "+safeDiagnostic(event.Question), normal), p.width, false, 2)...)
				} else {
					p.add(text, normal)
				}
			}
		} else {
			p.timeView(r, d, complete)
		}
	case "Errors":
		p.errors(r, d, complete)
	case "Layers":
		p.layers(r, target.layers)
	case "Turns":
		p.turns(r)
	}
	return p.rows
}

func (p *analysisPainter) overview(r analysis.Report, d *analysis.Dashboard, complete bool) {
	state, st := absentMeasure, meta
	switch d.State {
	case "running":
		state, st = p.tr("Running", "稼働中"), successStyle
	case "stopped":
		state = p.tr("Stopped", "停止")
	case "failed":
		state, st = p.tr("Session failed", "セッション失敗"), failureStyle
	}
	switch {
	case d.Approval:
		state, st = p.tr("Waiting for approval", "承認待ち"), warningStyle
	case d.State == "usage_limit_wait" || r.UsageRetryAt.After(r.At):
		state, st = p.tr("Usage-limit wait until ", "利用制限の解除待ち ")+analysisTime(r.UsageRetryAt, r.At), warningStyle
	}
	p.add(state+p.severity(st), st)
	if r.Selection != nil && r.Selection.Provider == "claude-code" && r.ToolBridgeStatus == "blocked_by_policy" {
		p.add(p.tr("Tool Bridge blocked by managed policy", "管理ポリシーにより Tool Bridge が利用不可"), warningStyle)
	}

	if d.Questions > 0 {
		p.note(fmt.Sprintf(p.tr("Awaiting your reply · %d", "回答待ち %d件"), d.Questions), warningStyle)
	}
	for _, slot := range d.Slots {
		if slot.ParentPending {
			p.note(slot.Parent+"  "+p.tr("approval pending", "承認待ち"), warningStyle)
		}
	}
	for _, c := range d.Children {
		if c.Result == "failed" && (c.End.IsZero() || recentHour(c.End, r.At)) {
			p.note(p.tr("Child failed · ", "子の失敗  ")+analysisChildTitle(c), failureStyle)
		}
	}
	p.activeChildren(d, complete)
	var sessionTokens, lastHour analysis.TokenMix
	for _, u := range d.Usage {
		sessionTokens.Add(u.Usage)
		if recentHour(u.At, r.At) {
			lastHour.Add(u.Usage)
		}
	}
	p.section("Tokens excluding cache reads", "読取を除くトークン数")
	p.note(p.tr("Last hour ", "直近1時間 ")+metricText(lastHour.Weighted, tokensText)+p.tr("   Session ", "   全体 ")+metricText(sessionTokens.Weighted, tokensText), normal)
	p.cacheGauge(p.tr("Cache read 1h", "キャッシュ読取 1h"), 20, lastHour.Cache.Percent())
	p.cacheGauge(p.tr("Cache read Session", "キャッシュ読取 全体"), 20, sessionTokens.Cache.Percent())

	tokens, _ := analysis.HourlyTokens(d.Usage, r.CreatedAt, r.At, complete, nil)
	p.tokenGraph(p.tr("Hourly usage", "時間別の消費"), tokens)
}

func (p *analysisPainter) tokenGraph(title string, series analysis.TokenTrend) {
	p.note(title, strong)
	p.chart(graph{height: 4, format: tokensText, series: []chartSeries{{points: series.Hourly, st: youStyle, mark: '#'}}})
}

func (p *analysisPainter) cacheGauge(label string, width int, value analysis.Metric) {
	st := cacheStyle(value)
	p.gauge(label, width, value, metricText(value, percentText)+p.severity(st), st)
}

type usageGroup struct {
	key   analysis.ModelKey
	label string
	mix   analysis.TokenMix
}

func compareUsage(a, b analysis.Metric) int {
	return cmp.Or(cmp.Compare(knownOrder(b.Known), knownOrder(a.Known)), cmp.Compare(b.Value, a.Value))
}

func knownOrder(known bool) int {
	if known {
		return 1
	}
	return 0
}

func usageGroups(d *analysis.Dashboard) (models, roles []usageGroup, children map[session.ID]analysis.TokenMix, total analysis.TokenMix) {
	modelTotals := make(map[analysis.ModelKey]analysis.TokenMix)
	roleTotals := make(map[string]analysis.TokenMix)
	children = make(map[session.ID]analysis.TokenMix)
	for _, u := range d.Usage {
		total.Add(u.Usage)
		model := analysis.ModelKey{Provider: u.Provider, Model: u.Model}
		m := modelTotals[model]
		m.Add(u.Usage)
		modelTotals[model] = m
		roleName := knownLabel(u.Role)
		role := roleTotals[roleName]
		role.Add(u.Usage)
		roleTotals[roleName] = role
		child := children[u.Session]
		child.Add(u.Usage)
		children[u.Session] = child
	}
	names := make(map[string]int)
	for key := range modelTotals {
		names[key.Model]++
	}
	for key, mix := range modelTotals {
		label := knownLabel(key.Model)
		if names[key.Model] > 1 && key.Provider != "" {
			label += " / " + key.Provider
		}
		models = append(models, usageGroup{key, label, mix})
	}
	for role, mix := range roleTotals {
		roles = append(roles, usageGroup{label: role, mix: mix})
	}
	sortGroups := func(groups []usageGroup) {
		slices.SortFunc(groups, func(a, b usageGroup) int {
			return cmp.Or(compareUsage(a.mix.Weighted, b.mix.Weighted), cmp.Compare(a.label, b.label))
		})
	}
	sortGroups(models)
	sortGroups(roles)
	return
}

func tokenParts(m analysis.TokenMix) []barPart {
	return []barPart{
		{m.Read.Value, "█", "#", successStyle}, {m.Write.Value, "▓", "=", warningStyle},
		{m.Uncached.Value, "▒", "+", youStyle}, {m.UnsplitInput.Value, "▰", "~", youStyle}, {m.Output.Value, "░", "-", liveStyle},
	}
}

func partsTotal(parts []barPart) float64 {
	var total float64
	for _, part := range parts {
		total += part.value
	}
	return total
}

func rankedChildren(rows []analysis.ChildSignal, mix map[session.ID]analysis.TokenMix) []analysis.ChildSignal {
	out := slices.Clone(rows)
	slices.SortFunc(out, func(a, b analysis.ChildSignal) int {
		return cmp.Or(compareUsage(mix[a.ID].Weighted, mix[b.ID].Weighted), cmp.Compare(a.Title, b.Title), cmp.Compare(a.ID, b.ID))
	})
	return out
}

func analysisChildTitle(c analysis.ChildSignal) string {
	if c.Title == "" {
		return absentMeasure
	}
	return safeDiagnostic(c.Title)
}

func recentHour(at, now time.Time) bool {
	return !at.IsZero() && !at.Before(now.Add(-time.Hour)) && !at.After(now)
}

func analysisTime(at, now time.Time) string {
	if at.IsZero() {
		return absentMeasure
	}
	if sameDisplayDate(at, now) {
		return displayTime(at, "15:04")
	}
	return displayTime(at, "01/02 15:04")
}

// Use the same parent observations, terminal states, and occupied slots as
// Split. A read-only observation may not know the child process's Runtime.
func liveSlots(s Snapshot, rows []viewer.Row) []analysis.Slot {
	if len(rows) == 0 {
		return nil
	}
	names := map[session.ID]string{}
	for i, r := range rows {
		if r.ParentID == "" {
			names[r.ID] = "main"
		} else {
			names[r.ID] = fmt.Sprintf("#%d %s", i+1, knownLabel(r.Label))
		}
	}
	out := make([]analysis.Slot, 0)
	index := map[analysis.Slot]int{}
	var capacity []cardCapacity
	for _, r := range children(UIState{Viewer: viewer.PanelSnapshot{Rows: rows}}, s) {
		state := childVisualState(r, s)
		if state.ended() {
			continue
		}
		k := analysis.Slot{Parent: names[r.ParentID], Role: r.PurposeID, Max: r.PurposeMaxActive, PerParent: r.PurposeMaxPerParent}
		if k.Parent == "" {
			k.Parent = absentMeasure
		}
		if k.Role == "" {
			k.Role = r.Layer
		}
		if sel := r.Selection; sel != nil {
			k.Provider = sel.Provider
			k.Model = sel.Model
			k.Effort = string(sel.Effort)
		}
		if r.ObservedModel != "" {
			k.Model = r.ObservedModel
		}
		i, ok := index[k]
		if !ok {
			i = len(out)
			index[k] = i
			out = append(out, k)
			capacity = append(capacity, cardCapacity{})
		}
		capacity[i].add(r, workCard{state: state}, false)
		out[i].Active = capacity[i].n
		out[i].ParentPending = out[i].ParentPending || state == stateApproval
		out[i].Unknown = out[i].Unknown || state == stateUnknown
		if state == stateQueued {
			out[i].Queued++
		}
	}
	return out
}
func analysisModel(key analysis.ModelKey) string {
	name := knownLabel(key.Model)
	if key.Provider != "" {
		name = "[" + key.Provider + "] " + name
	}
	if key.Effort != "" {
		name += "/" + key.Effort
	}
	return name
}
func (p *analysisPainter) activeChildren(d *analysis.Dashboard, complete bool) {
	p.section("Assignments by parent", "親ごとの割り当て")
	type roleKey struct {
		parent, role string
		max, local   int
	}
	groups := map[roleKey][]analysis.Slot{}
	var order []roleKey
	shared := map[string]int{}
	uncertain := map[string]bool{}
	for _, x := range d.Slots {
		key := roleKey{x.Parent, x.Role, x.Max, x.PerParent}
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], x)
		shared[x.Role] += x.Active
		uncertain[x.Role] = uncertain[x.Role] || x.Unknown
	}
	for _, key := range order {
		a, w := 0, 0
		unknown := false
		for _, x := range groups[key] {
			unknown = unknown || x.Unknown
			a += x.Active
			w += x.Queued
		}
		label := fmt.Sprintf("%s · %s  %d", key.parent, knownLabel(key.role), a)
		if unknown {
			label += "/" + absentMeasure
		} else if key.local > 0 {
			label += "/" + strconv.Itoa(key.local)
		}
		if uncertain[key.role] {
			label += fmt.Sprintf(p.tr("  shared %d/—", "  全体 %d/—"), shared[key.role])
		} else if key.max > 0 {
			label += fmt.Sprintf(p.tr("  shared %d/%d", "  全体 %d/%d"), shared[key.role], key.max)
		}
		if w > 0 {
			label += fmt.Sprintf(p.tr("  queued %d", "  順番待ち %d"), w)
		}
		p.note(label, strong)
		for _, x := range groups[key] {
			if x.Active+x.Queued > 0 {
				p.note(fmt.Sprintf("  %s ×%d", analysisModel(x.ModelKey), x.Active+x.Queued), normal)
			}
		}
	}
	if len(order) > 0 {
		return
	}
	n := 0
	for _, c := range d.Children {
		if d.Slots == nil && c.State == "running" {
			n++
			p.note(analysisChildTitle(c)+"  "+analysisModel(c.ModelKey), normal)
		}
	}
	if n == 0 {
		if complete {
			p.add(p.tr("No active children", "稼働中の子はいません"), meta)
		} else {
			p.add(absentMeasure, meta)
		}
	}
}
