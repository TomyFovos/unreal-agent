package tui

import (
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"time"
)

type bundleSelector struct {
	options   []analysis.BundleScope
	selected  analysis.BundleScope
	confirmed analysis.BundleScope
	current   string
	at        time.Time
}

// Keep comparison selectors when going back to the list, never the full
// report. The export reader revalidates the IDs against the selected scope.
func (p *analysisScreen) rememberSelection() {
	r := p.report
	if r == nil {
		return
	}
	s := &p.bundle
	switch p.view {
	case "Layers":
		rows := mainPeriods(r)
		i := p.layers.index(rows)
		if i < 0 || rows[i].Inherited {
			return
		}
		s.selected = analysis.BundleScope{Kind: "order", ID: rows[i].ID}
		if p.layers.group == "g" {
			s.selected.Kind = "configuration"
		}
		s.current = fmt.Sprintf("#%d  %s", i+1, periodLabel(rows[i]))
	case "Agents":
		if r.Tree == nil || r.Tree.Work == nil {
			return
		}
		seen := map[string]bool{}
		var works []string
		for _, x := range r.Tree.Work.Attempts {
			if x.Work != "" && !seen[x.Work] {
				seen[x.Work] = true
				works = append(works, x.Work)
			}
		}
		if len(works) == 0 {
			return
		}
		i := ((p.options.focus % len(works)) + len(works)) % len(works)
		s.selected = analysis.BundleScope{Kind: "work", ID: works[i]}
		s.current = fmt.Sprintf("#%d", i+1)
	case "Time":
		if r.Dashboard == nil || p.raw {
			return
		}
		start, end, _ := analysisRange(*r, r.Dashboard, p.options.focus)
		if start.IsZero() || !end.After(start) {
			return
		}
		s.selected = analysis.BundleScope{Kind: "time", Start: start, End: end}
		s.current = analysisTime(start, end) + " – " + analysisTime(end, end)
	default:
		return
	}
	s.at = r.At
}
func (p *analysisScreen) chooseBundle() {
	labels := analysisPainter{ja: p.ja}
	s := &p.bundle
	picker := &Picker{Kind: "bundle-scope", keys: advanceKeys, back: p.picker, Title: labels.tr("Comparison scope", "書き出す範囲")}
	s.options = nil
	add := func(title string, v analysis.BundleScope) {
		picker.Options = append(picker.Options, title)
		s.options = append(s.options, v)
	}
	switch s.selected.Kind {
	case "time":
		add(labels.tr("Selected interval ", "選択した期間 ")+s.current, s.selected)
	case "order", "configuration":
		for _, kind := range []string{"order", "observed", "configuration"} {
			label := map[string]string{"order": labels.tr("Main assignment", "統括の発注分"), "observed": labels.tr("Main interval", "統括の担当期間"), "configuration": labels.tr("Same main configuration", "同じ統括構成")}[kind]
			if kind == s.selected.Kind {
				picker.Selection = len(picker.Options)
			}
			add(label+"  "+s.current, analysis.BundleScope{Kind: kind, ID: s.selected.ID})
		}
	case "work":
		add(labels.tr("Selected job and descendants ", "選択した仕事と配下 ")+s.current, s.selected)
	}
	add(labels.tr("Entire session", "会話全体"), analysis.BundleScope{Kind: "all"})
	end := p.asOf
	if end.IsZero() {
		end = time.Now()
	}
	for _, h := range []int{1, 24, 168} {
		add(fmt.Sprintf(labels.tr("Last %d hours", "直近%d時間"), h), analysis.BundleScope{Kind: "time", Start: end.Add(-time.Duration(h) * time.Hour), End: end})
	}
	picker.Footer = []string{labels.tr("Select a job, time or main in its analysis page to include it here.", "子エージェント別実績、経過時間、統括別の選択を引き継ぎます。")}
	p.picker = picker
}
func (p *analysisScreen) confirmBundle() {
	labels := analysisPainter{ja: p.ja}
	i := p.picker.Selection
	p.bundle.confirmed = p.bundle.options[i]
	p.picker = &Picker{Kind: "bundle-confirm", keys: confirmKeys, back: p.picker, Title: labels.tr("Review local export", "書き出す内容を確認"), Instructions: []string{
		p.picker.Options[i],
		labels.tr("Summary, executions, attempts, intervals and missing counters", "要約・実行明細・試行・担当期間・集計条件・欠測"),
		labels.tr("Aliases replace names and destinations. No messages, code or paths.", "接続先と名前は置換します。会話本文・コード・パスは含みません。"),
	}, Options: []string{labels.tr("Save ZIP locally", "ZIPをローカルに保存")}}
}
