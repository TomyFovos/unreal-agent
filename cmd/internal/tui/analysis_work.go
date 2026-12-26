package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

type workFacts struct {
	references      map[string]int
	attemptsByChild map[string]int
	works           []string
	attempts        map[string][]analysis.WorkAttempt
	decisions       map[string][]analysis.WorkJudgment
	actors          map[string]analysis.ActorInfo
	children        map[session.ID]analysis.ChildSignal
	names           map[session.ID]string
}

func factsFor(r analysis.Report, d *analysis.Dashboard) workFacts {
	f := workFacts{references: map[string]int{}, attemptsByChild: map[string]int{}, attempts: map[string][]analysis.WorkAttempt{}, decisions: map[string][]analysis.WorkJudgment{}, actors: map[string]analysis.ActorInfo{}, children: map[session.ID]analysis.ChildSignal{}, names: map[session.ID]string{}}
	for i, a := range d.Actors {
		f.actors[a.Ref] = a
		f.names[a.ID] = fmt.Sprintf("#%d %s", i+1, knownLabel(a.Purpose))
	}
	for _, c := range d.Children {
		f.children[c.ID] = c
	}
	if r.Tree == nil || r.Tree.Work == nil {
		return f
	}
	for _, decision := range r.Tree.Work.Decisions {
		for _, handle := range decision.Handles {
			if handle != "" {
				f.references[handle]++
			}
		}
	}
	for _, a := range r.Tree.Work.Attempts {
		f.attemptsByChild[a.Child]++
		if a.Work == "" {
			continue
		}
		if len(f.attempts[a.Work]) == 0 {
			f.works = append(f.works, a.Work)
		}
		f.attempts[a.Work] = append(f.attempts[a.Work], a)
	}
	for _, v := range r.Tree.Work.Judgments {
		if v.Attempt != "" {
			f.decisions[v.Attempt] = append(f.decisions[v.Attempt], v)
		}
	}
	return f
}

// A session-level route is evidence for a specific attempt only when
// exactly one attempt and exactly one measured route are present.
func (f workFacts) actual(a analysis.WorkAttempt) (analysis.ModelKey, bool) {
	actor, ok := f.actors[a.Child]
	if !ok || f.attemptsByChild[a.Child] != 1 || len(actor.Calls) != 1 {
		return analysis.ModelKey{}, false
	}
	g := actor.Calls[0]
	return g.ModelKey, g.Total > 0 && g.Missing == 0 && g.Model != "" && g.Provider != ""
}
func (f workFacts) actor(ref string) string {
	a := f.actors[ref]
	title := knownLabel(f.names[a.ID])
	if c, ok := f.children[a.ID]; ok && c.Title != "" {
		title += " " + analysisChildTitle(c)
	}
	return title
}
func (p *analysisPainter) checkName(c string) string {
	switch c {
	case "passed":
		return p.tr("passed", "合格")
	case "failed":
		return p.tr("failed", "不合格")
	case "not_run":
		return p.tr("not run", "未実行")
	}
	return p.tr("no record", "記録なし")
}
func (p *analysisPainter) disposition(f workFacts, a analysis.WorkAttempt) string {
	var values []string
	for _, j := range f.decisions[a.Attempt] {
		if j.By == "harness" || j.Work != "" && j.Work != a.Work || j.Version != "" && a.Version != "" && a.Version != j.Version {
			continue
		}
		switch j.Decision {
		case "accept":
			values = append(values, p.tr("accepted", "受入"))
		case "reject":
			values = append(values, p.tr("returned", "差し戻し"))
		}
	}
	if len(values) == 0 {
		return p.tr("no recorded decision", "判断の記録なし")
	}
	return strings.Join(values, " → ")
}
func (p *analysisPainter) attempt(f workFacts, a analysis.WorkAttempt, n int, now time.Time) {
	line := fmt.Sprintf("%d. %s → %s", n, f.actor(a.Parent), f.actor(a.Child))
	p.note(line, strong)
	if key, ok := f.actual(a); ok && p.options.detail {
		p.note("  "+analysisModel(key), meta)
	}
	if n := f.references[a.Handle]; n > 0 {
		p.note(fmt.Sprintf(p.tr("Parent referenced this report %d times", "親が判断時に参照 %d回（受入とは別）"), n), meta)
	}
	p.note(fmt.Sprintf(p.tr("  %s  %s · check: %s · %s", "  %s  %s · 検証：%s · %s"), analysisTime(a.Finished, now), p.resultName(a.Outcome), p.checkName(a.Check), p.disposition(f, a)), normal)
	if p.options.detail {
		p.note(fmt.Sprintf(p.tr("  Ordered %s  started %s  scope %s", "  発注 %s  着手 %s  検証範囲 %s"), analysisTime(a.Ordered, now), analysisTime(a.Started, now), knownLabel(a.Scope)), meta)
		if len(a.ChangedPaths) > 0 {
			p.note(fmt.Sprintf(p.tr("  Changed files %d", "  変更ファイル %d件"), len(a.ChangedPaths)), meta)
		}
	}
}
func (p *analysisPainter) assignments(r analysis.Report, d *analysis.Dashboard) {
	f := factsFor(r, d)
	if len(f.works) > 0 {
		accepted, review := 0, 0
		for n, id := range f.works {
			list := f.attempts[id]
			last := list[len(list)-1]
			if review == 0 && (len(list) > 1 || last.Check == "failed" || last.Outcome == "failed") {
				review = n + 1
			}
			if len(list) != 1 || last.Outcome != "completed" || last.Check == "failed" {
				continue
			}
			for _, j := range f.decisions[last.Attempt] {
				if j.By != "harness" && j.Decision == "accept" && accepted == 0 && (j.Version == "" || j.Version == last.Version) {
					accepted = n + 1
				}
			}
		}
		if accepted > 0 {
			p.note(fmt.Sprintf(p.tr("Accepted on first attempt · #%d", "初回で受入 · 仕事 #%d"), accepted), normal)
		}
		if review > 0 {
			p.note(fmt.Sprintf(p.tr("Retry or issue · #%d", "再試行・失敗あり · 仕事 #%d"), review), normal)
		}
		i := p.focus(len(f.works))
		rows := f.attempts[f.works[i]]
		p.note(fmt.Sprintf(p.tr("Work %d/%d · %d attempts", "仕事 %d/%d · 試行%d回"), i+1, len(f.works), len(rows)), strong)
		for j, a := range rows {
			p.attempt(f, a, j+1, r.At)
		}
		p.blank()
		p.section("Assignments and outcomes", "分担と成果")
		for n, id := range f.works {
			list := f.attempts[id]
			last := list[len(list)-1]
			p.note(fmt.Sprintf("#%d %s  ×%d  %s · %s", n+1, f.actor(last.Child), len(list), p.resultName(last.Outcome), p.disposition(f, last)), normal)
		}
	}
	// Historic sessions without work links still have the per-child report.
	if len(f.works) > 0 && !p.options.detail {
		return
	}
	p.section("Consumption by child · excluding cache reads", "子ごとの消費（読取を除く）")
	if p.options.detail {
		_, _, tokens, _ := usageGroups(d)
		type stats struct {
			own, tree             float64
			calls, total, missing int
		}
		data := map[string]*stats{}
		for _, a := range d.Actors {
			m := tokens[a.ID]
			v := &stats{own: m.Weighted.Value, tree: m.Weighted.Value}
			if !m.Weighted.Known || m.Weighted.Unknown > 0 {
				v.missing++
			}
			for _, g := range a.Calls {
				v.calls += g.Total
				v.missing += g.Missing
			}
			v.total = v.calls
			data[a.Ref] = v
		}
		for i := len(d.Actors) - 1; i >= 0; i-- {
			a := d.Actors[i]
			if par := data[a.Parent]; par != nil {
				v := data[a.Ref]
				par.tree += v.tree
				par.total += v.total
				par.missing += v.missing
			}
		}
		for _, a := range d.Actors {
			if a.Parent == "" {
				continue
			}
			v := data[a.Ref]
			p.note(f.actor(a.Ref), strong)
			own, all := tokensText(v.own), tokensText(v.tree)
			if !tokens[a.ID].Weighted.Known {
				own = absentMeasure
			}
			if v.missing > 0 {
				if v.tree == 0 {
					all = absentMeasure
				} else {
					all = "~" + all
				}
			}
			count := func(n int) string {
				if n == 0 {
					return absentMeasure
				}
				return fmt.Sprint(n)
			}
			p.note(fmt.Sprintf(p.tr("Own %s / subtree %s · calls %s / %s", "本人 %s / 配下込み %s · 呼出 %s / %s"), own, all, count(v.calls), count(v.total)), normal)
			for _, g := range a.Calls {
				if g.Total > 0 {
					p.note(fmt.Sprintf("  %s ×%d", analysisModel(g.ModelKey), g.Total), meta)
				}
			}
		}
	}
	p.agents(r.At, d, r.Ledger)
}
func (p *analysisPainter) repeatedTools(r analysis.Report, d *analysis.Dashboard) bool {
	f := factsFor(r, d)
	groups := map[string][]analysis.ToolSample{}
	var order []string
	for _, t := range d.Tools {
		if t.ChildWait || t.Target == "" {
			continue
		}
		if len(groups[t.Target]) == 0 {
			order = append(order, t.Target)
		}
		groups[t.Target] = append(groups[t.Target], t)
	}
	repeated := false
	for _, id := range order {
		rows := groups[id]
		if len(rows) < 2 {
			continue
		}
		failed := 0
		actors := map[session.ID]bool{}
		for _, x := range rows {
			if x.Result == "failed" {
				failed++
			}
			if x.Session != "" {
				actors[x.Session] = true
			}
		}
		if failed == 0 && !p.options.detail {
			continue
		}
		if !repeated {
			p.section("Repeated calls with identical arguments", "同じ引数で繰り返した操作")
			repeated = true
		}
		p.note(fmt.Sprintf(p.tr("%s ×%d · %d actors · %d failed", "%s ×%d · 担当%d人 · 失敗%d回"), knownLabel(rows[0].Name), len(rows), len(actors), failed), strong)
		slices.SortStableFunc(rows, func(a, b analysis.ToolSample) int {
			return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.Sequence, b.Sequence))
		})
		for _, x := range rows {
			p.note(fmt.Sprintf("  %s  %s  #%d  %s", analysisTime(x.Start, r.At), knownLabel(f.names[x.Session]), x.Sequence, p.resultName(x.Result)), normal)
		}
	}
	if p.options.detail && r.Tree != nil && r.Tree.Work != nil {
		p.section("Verification by attempt", "試行ごとの検証結果")
		for _, a := range r.Tree.Work.Attempts {
			p.note(f.actor(a.Child)+"  "+p.checkName(a.Check)+"  "+analysisTime(a.Finished, r.At), normal)
		}
	}
	return repeated
}
func (p *analysisPainter) incidents(r analysis.Report, d *analysis.Dashboard) {
	f := factsFor(r, d)
	p.section("Work with failures or unresolved checks", "失敗と未解消の検証結果")
	count := 0
	for i, id := range f.works {
		rows := f.attempts[id]
		last := rows[len(rows)-1]
		first := slices.IndexFunc(rows, func(a analysis.WorkAttempt) bool { return a.Outcome == "failed" || a.Outcome == "error" })
		if first < 0 && last.Check != "failed" && last.Check != "not_run" {
			continue
		}
		count++
		label, st := p.tr("Outcome unknown", "結果不明"), meta
		switch {
		case last.Check == "failed":
			label, st = p.tr("Review required: failing check", "要確認・検証不合格"), failureStyle
		case last.Check == "not_run":
			label, st = p.tr("Check not run", "検証未実行"), warningStyle
		case last.Outcome == "failed" || last.Outcome == "error":
			label, st = p.tr("Unresolved", "未解消"), failureStyle
		case first >= 0 && last.Outcome == "completed":
			earlier := rows[first]
			label = p.tr("Later attempt completed", "再試行で完了")
			if earlier.Child != last.Child {
				label = p.tr("Completed after reassignment", "再委譲後に完了")
			}
			from, knownFirst := f.actual(earlier)
			to, knownLast := f.actual(last)
			if knownFirst && knownLast {
				if from != to {
					label = p.tr("Continued after route change", "接続先・モデルの切替で継続")
				} else if earlier.Version != "" && earlier.Version == last.Version && last.Check == "passed" && earlier.RequestedCandidate != "" && earlier.RequestedCandidate == last.RequestedCandidate {
					label = p.tr("Verified recovery under the same conditions", "同じ条件で復旧確認")
				}
			}
		}
		p.note(fmt.Sprintf("#%d  %s", i+1, label), st)
		for j, a := range rows {
			p.attempt(f, a, j+1, r.At)
		}
	}
	if count == 0 {
		p.add(absentMeasure, meta)
	}
}
func (p *analysisPainter) timeBreakdown(r analysis.Report, d *analysis.Dashboard, start, end time.Time, spans []analysis.TimeSpan) {
	wait, busy := analysis.ConcurrentWork(spans, d.ChildSpans, start, end)
	if wait > 0 {
		p.note(fmt.Sprintf(p.tr("Main waiting %s  · observed parallel work %s", "メインの待機 %s  うち配下の処理を確認 %s"), secondsText(wait.Seconds()), secondsText(busy.Seconds())), normal)
	}
	if r.Tree == nil || r.Tree.Work == nil {
		return
	}
	w := r.Tree.Work
	f := factsFor(r, d)
	milestones := map[string][]time.Time{}
	for _, a := range w.Attempts {
		if !a.Started.IsZero() {
			milestones[a.Parent] = append(milestones[a.Parent], a.Started)
		}
	}
	for _, v := range milestones {
		slices.SortFunc(v, func(a, b time.Time) int { return a.Compare(b) })
	}
	for _, a := range w.Attempts {
		if a.Ordered.After(end) || (!a.Finished.IsZero() && a.Finished.Before(start)) {
			continue
		}
		label := f.actor(a.Child)
		if a.Parent != "" && f.actor(a.Parent) != absentMeasure {
			label = f.actor(a.Parent) + " → " + label
		}
		if a.QueueSeconds != nil {
			label += p.tr("  queued ", "  順番待ち ") + secondsText(*a.QueueSeconds)
		}
		if a.FirstResponseSeconds != nil {
			label += p.tr("  first reply ", "  初回応答 ") + secondsText(*a.FirstResponseSeconds)
		}
		p.note(label, strong)
		line := fmt.Sprintf(p.tr("Ordered %s  started %s  finished %s", "発注 %s  着手 %s  終了 %s"), analysisTime(a.Ordered, r.At), analysisTime(a.Started, r.At), analysisTime(a.Finished, r.At))
		if !a.Finished.IsZero() {
			starts := milestones[a.Parent]
			i, _ := slices.BinarySearchFunc(starts, a.Finished, func(x, y time.Time) int { return x.Compare(y) })
			if i < len(starts) && !starts[i].After(end) {
				line += p.tr("  next sibling started after ", "  同じ親の次の子の着手まで ") + secondsText(starts[i].Sub(a.Finished).Seconds())
			}
		}
		p.note(line, normal)
	}
	if p.options.detail {
		for _, v := range w.Delays {
			if v.From.After(end) || (!v.Until.IsZero() && v.Until.Before(start)) {
				continue
			}
			p.note(fmt.Sprintf("%s  %s  %s – %s", f.actor(v.Session), knownLabel(v.Kind), analysisTime(v.From, r.At), analysisTime(v.Until, r.At)), meta)
		}
	}
}

func (p *analysisPainter) turns(r analysis.Report) {
	info := map[int]analysis.TurnInfo{}
	if r.Dashboard != nil {
		for _, x := range r.Dashboard.TurnInfo {
			info[x.Number] = x
		}
	}
	type measuredTurn struct {
		number        int
		model, change string
		mix           analysis.TokenMix
		other, rank   analysis.Metric
	}
	sortBy := p.options.sort
	labels := []string{p.tr("Turn order", "ターン順"), p.tr("Non-read input", "読取以外の入力順"), p.tr("Total input", "入力合計順"), p.tr("Output", "出力順")}
	p.note(labels[sortBy]+p.tr(" · R: cache read  U: other input (including writes)  O: output", " · R：キャッシュから読み出した入力  U：その他の入力（書き込みを含む）  O：出力"), meta)
	var rows []measuredTurn
	scale := 0.0
	prevModel, prevProvider := "", ""
	for _, t := range r.Turns {
		m := analysis.TokenMix{}
		m.Add(t.Usage)
		var diff analysis.Metric
		if m.Input.Known && m.Read.Known && m.Input.Value >= m.Read.Value && m.Input.Unknown == 0 && m.Read.Unknown == 0 {
			diff = analysis.Metric{Known: true, Value: m.Input.Value - m.Read.Value}
		}
		model := t.ObservedModel
		if model == "" && t.Selection != nil {
			model = t.Selection.Name
		}
		x := info[t.Number]
		change := ""
		if prevModel != "" && model != "" && prevModel != model {
			change += p.tr("  model changed", "  モデル変更")
		}
		if prevProvider != "" && x.Provider != "" && prevProvider != x.Provider {
			change += p.tr("  provider changed", "  接続先変更")
		}
		if x.Rebuilt {
			change += p.tr("  rebuilt", "  再構築")
		}
		prevModel, prevProvider = model, x.Provider
		rank := []analysis.Metric{m.Input, diff, m.Input, m.Output}[sortBy]
		if rank.Known {
			scale = max(scale, rank.Value)
		}
		rows = append(rows, measuredTurn{t.Number, model, change, m, diff, rank})
	}
	if len(rows) == 0 {
		p.add(absentMeasure, meta)
		return
	}
	if sortBy != 0 {
		slices.SortStableFunc(rows, func(a, b measuredTurn) int { return compareUsage(a.rank, b.rank) })
	}
	for _, row := range rows {
		x, m := info[row.number], row.mix
		label := fmt.Sprintf("#%d %s%s", row.number, row.model, row.change)
		if x.Provider != "" {
			label += "  [" + x.Provider + "]"
		}
		p.note(label, strong)
		if x.FirstInput != nil && *x.FirstInput >= 0 {
			first := tokensText(float64(*x.FirstInput))
			read, other := absentMeasure, absentMeasure
			if x.FirstRead != nil && *x.FirstRead >= 0 && *x.FirstRead <= *x.FirstInput {
				read = tokensText(float64(*x.FirstRead))
				other = tokensText(float64(*x.FirstInput - *x.FirstRead))
			}
			p.note(fmt.Sprintf(p.tr("First input %s  R %s  U %s", "初回入力 %s  R %s  U %s"), first, read, other), normal)
		}
		count := absentMeasure
		if x.Calls > 0 {
			count = fmt.Sprint(x.Calls)
		}
		caption := fmt.Sprintf(p.tr("Turn total · input %s  R %s  U %s  O %s  calls %s", "ターン合計 · 入力 %s  R %s  U %s  O %s  呼出 %s"), metricText(m.Input, tokensText), metricText(m.Read, tokensText), metricText(row.other, tokensText), metricText(m.Output, tokensText), count)
		p.note(caption, normal)
		if row.rank.Known {
			parts := []barPart{{row.rank.Value, "█", "#", liveStyle}}
			if (sortBy == 0 || sortBy == 2) && row.other.Known {
				parts = []barPart{{m.Read.Value, "█", "#", successStyle}, {row.other.Value, "▒", "=", youStyle}}
			}
			p.barRow("", 0, "", normal, scale, parts...)
		}
		if p.options.detail {
			p.note(p.tr("Cache read share ", "キャッシュ読取率 ")+metricText(m.Cache.Percent(), percentText), meta)
		}
	}
}
