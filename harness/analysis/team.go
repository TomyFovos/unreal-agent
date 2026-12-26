package analysis

import (
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"time"
)

// Usage belongs to exactly one origin and one observed interval. The two
// columns are alternative views of the same records and are never summed.
type TeamPeriod struct {
	ID                                                            string
	Own, Descendants, ByOrder, ByTime, CarriedIn, CarriedOut      viewer.Usage
	Records, Timed, Missing, Work, Finished, Returned, Reassigned int
	Elapsed                                                       time.Duration
}
type indexedTeam struct {
	periods []RoleInterval
	valid   map[string]bool
	byChild map[string][]WorkAttempt
}

func indexTeam(a *OrchestrationReport, w *WorkLinks) indexedTeam {
	ix := indexedTeam{valid: map[string]bool{}, byChild: map[string][]WorkAttempt{}}
	if a == nil || len(a.Actors) == 0 {
		return ix
	}
	ix.periods = a.Actors[0].Periods
	for _, p := range ix.periods {
		if !p.Inherited && p.ID != "" {
			ix.valid[p.ID] = true
		}
	}
	if w != nil {
		for _, v := range w.Attempts {
			if v.Child != "" {
				ix.byChild[v.Child] = append(ix.byChild[v.Child], v)
			}
		}
	}
	return ix
}
func (ix indexedTeam) interval(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	id := ""
	for _, p := range ix.periods {
		if !ix.valid[p.ID] || p.Start.IsZero() || p.Start.After(at) || p.Closed && p.End.IsZero() || !p.End.IsZero() && !at.Before(p.End) {
			continue
		}
		if id != "" {
			return ""
		}
		id = p.ID
	}
	return id
}
func (ix indexedTeam) attribute(main bool, id string, v Execution) (origin, when, attempt string) {
	when = ix.interval(v.At)
	if main {
		if ix.valid[v.Period] {
			origin = v.Period
		}
		return
	}
	rows := ix.byChild[id]
	for _, r := range rows {
		if len(rows) > 1 && (v.At.IsZero() || r.Ordered.IsZero() || v.At.Before(r.Ordered) || !r.Finished.IsZero() && v.At.After(r.Finished)) {
			continue
		}
		if attempt != "" {
			return "", when, ""
		}
		attempt = r.Attempt
		if ix.valid[r.OriginInterval] {
			origin = r.OriginInterval
		}
	}
	return
}
func TeamPeriods(a *OrchestrationReport, w *WorkLinks) []TeamPeriod {
	if a == nil || len(a.Actors) == 0 {
		return nil
	}
	ix := indexTeam(a, w)
	out := make([]TeamPeriod, 1, len(ix.periods)+1)
	pos := map[string]int{}
	for _, x := range ix.periods {
		if ix.valid[x.ID] {
			pos[x.ID] = len(out)
			out = append(out, TeamPeriod{ID: x.ID})
		}
	}
	for i, actor := range a.Actors {
		for _, v := range actor.Records {
			if v.Inherited {
				continue
			}
			origin, when, _ := ix.attribute(i == 0, actor.ID, v)
			assigned, timed := &out[pos[origin]], &out[pos[when]]
			assigned.Records++
			timed.Timed++
			if !v.Usage.Known || v.Usage.Partial || len(v.Usage.Unknown) > 0 {
				assigned.Missing++
			}
			mergeUsage(&assigned.ByOrder, v.Usage)
			mergeUsage(&timed.ByTime, v.Usage)
			if i == 0 {
				mergeUsage(&assigned.Own, v.Usage)
			} else {
				mergeUsage(&assigned.Descendants, v.Usage)
			}
			if origin != "" && when != "" && origin != when {
				mergeUsage(&assigned.CarriedOut, v.Usage)
				mergeUsage(&timed.CarriedIn, v.Usage)
			}
		}
	}
	if w == nil {
		return out
	}
	type job struct {
		origin     string
		start, end time.Time
	}
	jobs := map[string]*job{}
	origins := map[string]string{}
	for _, x := range w.Attempts {
		if x.Work == "" {
			continue
		}
		origins[x.Attempt] = x.OriginInterval
		j := jobs[x.Work]
		if j == nil {
			j = &job{x.OriginInterval, x.Ordered, x.Finished}
			jobs[x.Work] = j
		}
		if x.Relation == "reassigned" {
			out[pos[x.OriginInterval]].Reassigned++
		}
		if j.origin != x.OriginInterval {
			j.origin = ""
		}
		if x.Ordered.Before(j.start) {
			j.start = x.Ordered
		}
		if j.end.IsZero() || x.Finished.IsZero() {
			j.end = time.Time{}
		} else if x.Finished.After(j.end) {
			j.end = x.Finished
		}
	}
	for _, j := range jobs {
		v := &out[pos[j.origin]]
		v.Work++
		if !j.start.IsZero() && !j.end.Before(j.start) {
			v.Finished++
			v.Elapsed += j.end.Sub(j.start)
		}
	}
	for _, j := range w.Judgments {
		if j.By != "harness" && j.Decision == "reject" {
			out[pos[origins[j.Attempt]]].Returned++
		}
	}
	return out
}
