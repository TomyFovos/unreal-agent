package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type layerSelection struct {
	pinned string // empty follows the currently applied main
	group  string
}

func mainPeriods(r *analysis.Report) []analysis.RoleInterval {
	if r == nil || r.Tree == nil || r.Tree.Orchestration == nil || len(r.Tree.Orchestration.Actors) == 0 {
		return nil
	}
	return r.Tree.Orchestration.Actors[0].Periods
}

func (s layerSelection) index(rows []analysis.RoleInterval) int {
	if s.pinned != "" {
		return slices.IndexFunc(rows, func(x analysis.RoleInterval) bool { return x.ID == s.pinned })
	}
	return len(rows) - 1
}

func (p *analysisScreen) layerKey(k Key) bool {
	switch strings.ToLower(k.Text) {
	case "g", "w":
		next := strings.ToLower(k.Text)
		if p.layers.group == next {
			next = ""
		}
		p.layers.group = next
	case "0":
		p.layers = layerSelection{}
	case "[", "]":
		rows := mainPeriods(p.report)
		if len(rows) == 0 {
			return true
		}
		i := p.layers.index(rows)
		if k.Text == "[" {
			i--
		} else {
			i++
		}
		p.layers = layerSelection{}
		if i < len(rows)-1 {
			p.layers.pinned = rows[max(i, 0)].ID
		}
	default:
		return false
	}
	p.offset = 0
	return true
}

func (p *analysisPainter) layerUsage(label string, u viewer.Usage) {
	counter := func(v int64, f llm.UsageField) string {
		if !u.Known || slices.Contains(u.Unknown, f) && v == 0 {
			return absentMeasure
		}
		return fmt.Sprint(v)
	}
	if u.Partial || len(u.Unknown) > 0 {
		label += " ~"
	}
	p.add(fmt.Sprintf(p.tr("%s   in %s   read %s   out %s", "%s   入力 %s   読取 %s   出力 %s"), label, counter(u.Input, llm.UsageInput), counter(u.CachedInput, llm.UsageCachedInput), counter(u.Output, llm.UsageOutput)), normal)
}

func periodLabel(x analysis.RoleInterval) string {
	name := strings.TrimSpace(x.Provider + " / " + x.Model + " " + x.Effort)
	if x.Fast {
		name += " fast"
	}
	return name
}

func (p *analysisPainter) layers(r analysis.Report, s layerSelection) {
	rows := mainPeriods(&r)
	if r.Tree == nil || r.Tree.Orchestration == nil || len(r.Tree.Orchestration.Actors) == 0 {
		p.add(p.tr("No applied model history", "適用履歴なし"), meta)
		return
	}
	a := r.Tree.Orchestration
	var team []analysis.TeamPeriod
	if r.Dashboard != nil {
		team = r.Dashboard.Team
	}
	if len(team) == 0 {
		team = analysis.TeamPeriods(a, r.Tree.Work)
	}
	if len(team) > 0 {
		if team[0].Records > 0 {
			p.layerUsage(p.tr("Order unknown", "発注元不明"), team[0].ByOrder)
		}
		if team[0].Timed > 0 {
			p.layerUsage(p.tr("Time unknown", "発生期間不明"), team[0].ByTime)
		}
	}
	p.layerUsage(p.tr("Team", "全体"), a.Total)
	p.layerUsage(p.tr("Main", "メイン"), a.Actors[0].Usage)
	p.layerUsage(p.tr("Descendants", "配下"), a.Delegated)
	if u := a.Actors[0].Unassigned; u.Known || u.Partial {
		p.layerUsage(p.tr("Main, interval unknown", "メイン・区間不明"), u)
	}
	p.add(p.tr("~ partial or missing counters   /   inherited history excluded", "~ は一部欠測   /   分岐元の履歴を除く"), meta)
	p.blank()
	switch s.group {
	case "w":
		p.layerWork(r.Tree.Work)
	case "g":
		p.section("Applied configurations", "適用構成別")
		for _, x := range a.GroupMain() {
			p.add(periodLabel(x), strong)
			p.layerUsage(fmt.Sprintf(p.tr("%d records", "%d 記録"), x.Samples), x.Usage)
		}
	default:
		i := s.index(rows)
		if i < 0 {
			p.add(p.tr("No matching interval", "該当する区間なし"), meta)
			return
		}
		x := rows[i]
		mode := p.tr("Live", "現在")
		if x.Closed || s.pinned != "" {
			mode = p.tr("History", "履歴")
		}
		p.add(fmt.Sprintf("%s #%d   %s", mode, i+1, periodLabel(x)), strong)
		for _, v := range team {
			if v.ID == "" || v.ID != x.ID {
				continue
			}
			if v.Records > 0 {
				p.layerUsage(p.tr("By order", "発注元で集計"), v.ByOrder)
				p.layerUsage(p.tr("  Main", "  本人"), v.Own)
				p.layerUsage(p.tr("  Descendants", "  配下"), v.Descendants)
				if v.CarriedOut.Known {
					p.layerUsage(p.tr("  Used outside interval", "  うち期間外の消費"), v.CarriedOut)
				}
			}
			if v.Timed > 0 {
				p.layerUsage(p.tr("By time", "発生時刻で集計"), v.ByTime)
			}
			if v.CarriedIn.Known {
				p.layerUsage(p.tr("  From other intervals", "  うち他期間の発注"), v.CarriedIn)
			}
			avg := absentMeasure
			if v.Finished > 0 {
				avg = secondsText(v.Elapsed.Seconds() / float64(v.Finished))
			}
			p.note(fmt.Sprintf(p.tr("Work %d · mean %s (%d timed) · returned %d · reassigned %d", "仕事 %d件 · 平均 %s（計測%d件）· 差し戻し %d · 再委譲 %d"), v.Work, avg, v.Finished, v.Returned, v.Reassigned), normal)
		}
		if x.Samples > 0 {
			p.layerUsage(fmt.Sprintf(p.tr("%d records", "%d 記録"), x.Samples), x.Usage)
			p.add(fmt.Sprintf(p.tr("Missing fields %d   Different response model %d", "一部欠測 %d   応答モデル相違 %d"), x.Missing, x.DifferentModel), meta)
		} else {
			p.add(p.tr("No observations yet", "実績なし"), meta)
		}
		if x.Inherited {
			p.add(p.tr("Inherited from parent branch", "分岐元から継承"), meta)
		}
		var ordered, accepted, rejected int
		if w := r.Tree.Work; w != nil {
			for _, job := range w.Attempts {
				if job.OrderedInterval == x.ID {
					ordered++
				}
			}
			for _, j := range w.Judgments {
				if j.Interval == x.ID && j.By != "harness" {
					switch j.Decision {
					case "accept":
						accepted++
					case "reject":
						rejected++
					}
				}
			}
		}
		p.add(fmt.Sprintf(p.tr("Direct orders %d   Accept %d   Reject %d", "直接委譲 %d   受入 %d   差し戻し %d"), ordered, accepted, rejected), normal)
		p.blank()
		p.section("Applied history", "適用履歴")
		for j := len(rows) - 1; j >= 0; j-- {
			item := rows[j]
			mark := " "
			if j == i {
				mark = ">"
			}
			at := absentMeasure
			if !item.Start.IsZero() {
				at = displayTime(item.Start, "01/02 15:04:05")
			}
			p.add(fmt.Sprintf("%s #%d   %s   %s", mark, j+1, at, periodLabel(item)), normal)
		}
	}
}

func (p *analysisPainter) layerWork(w *analysis.WorkLinks) {
	p.section("Delegated work", "委譲した仕事")
	if w == nil || len(w.Attempts) == 0 {
		p.add(p.tr("No recorded attempts", "試行記録なし"), meta)
		return
	}
	type job struct {
		attempts int
		state    string
		owners   map[string]bool
	}
	jobs := map[string]*job{}
	var order []string
	for _, x := range w.Attempts {
		z := jobs[x.Work]
		if z == nil {
			z = &job{owners: map[string]bool{}}
			jobs[x.Work] = z
			order = append(order, x.Work)
		}
		z.attempts++
		z.state = x.Outcome
		if x.OriginInterval != "" {
			z.owners[x.OriginInterval] = true
		}
	}
	pending, mixed := 0, 0
	for _, x := range jobs {
		if x.state == "" {
			pending++
		}
		if len(x.owners) > 1 {
			mixed++
		}
	}
	p.add(fmt.Sprintf(p.tr("Jobs %d   No final outcome %d   Multiple main periods %d", "仕事 %d   終了記録なし %d   複数区間 %d"), len(order), pending, mixed), normal)
	for i, id := range order {
		z := jobs[id]
		state := z.state
		if state == "" {
			state = absentMeasure
		}
		p.add(fmt.Sprintf(p.tr("#%d   Attempts %d   Last outcome %s", "#%d   試行 %d   最終結果 %s"), i+1, z.attempts, state), normal)
	}
}
