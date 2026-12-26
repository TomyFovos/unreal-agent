package analysis

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// Screen-only data. Never expose task labels, provider command arguments or
// user content in the existing public report or research file.
type ActorInfo struct {
	ID                         session.ID
	Ref, Parent, Role, Purpose string
	Revision                   uint64
	Calls                      []CallGroup
}
type CallGroup struct {
	ModelKey
	Total, Missing, Inputs, Pairs int
	Input, NonRead                int64
}

func (g *CallGroup) Add(other CallGroup) {
	g.Total += other.Total
	g.Missing += other.Missing
	g.Inputs += other.Inputs
	g.Pairs += other.Pairs
	g.Input += other.Input
	g.NonRead += other.NonRead
}
func (g *CallGroup) observe(known bool, input, read *int64) {
	if !known {
		g.Missing++
		return
	}
	g.Total++
	if !validTokens(input) {
		return
	}
	g.Inputs++
	g.Input += *input
	if validTokens(read) && *input >= *read {
		g.Pairs++
		g.NonRead += *input - *read
	}
}
func actorDetails(m *sessionMetrics, layer string, a *Accumulator, f *frozenNode) ActorInfo {
	info := ActorInfo{ID: m.id, Ref: reportID("session", string(m.id)), Parent: reportID("session", string(m.parent)), Role: layer, Purpose: m.roles.Label, Revision: m.roles.PurposeRevision}
	if info.Purpose == "" {
		info.Purpose = layer
	}
	groups := map[ModelKey]*CallGroup{}
	observe := func(k ModelKey, known bool, in, read *int64) {
		k.Effort = ""
		if groups[k] == nil {
			groups[k] = &CallGroup{ModelKey: k}
		}
		groups[k].observe(known, in, read)
	}
	if f != nil {
		for _, c := range f.calls {
			observe(c.key, c.known, c.input, c.read)
		}
		for range f.missingInvocations {
			observe(ModelKey{}, false, nil, nil)
		}
	} else if a != nil {
		for _, c := range a.context.requests {
			observe(c.key.ModelKey, c.countKnown, c.usage.Input, c.usage.Read)
		}
		for _, v := range a.context.invocations {
			if v.single == nil && v.latest == nil {
				observe(ModelKey{}, false, nil, nil)
			}
		}
	}
	for _, v := range groups {
		info.Calls = append(info.Calls, *v)
	}
	slices.SortFunc(info.Calls, func(a, b CallGroup) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model))
	})
	return info
}

type CacheTotals struct {
	Input, Read    int64
	Count, Missing int
}

func (c *CacheTotals) observe(input, read *int64) {
	if validTokens(input) && validTokens(read) && *read <= *input {
		c.Count++
		c.Input += *input
		c.Read += *read
	} else {
		c.Missing++
	}
}
func (c *CacheTotals) Add(b CacheTotals) {
	c.Input += b.Input
	c.Read += b.Read
	c.Count += b.Count
	c.Missing += b.Missing
}
func (c CacheTotals) Rate() Metric {
	return Metric{Known: c.Input > 0, Value: percent(float64(c.Read), float64(c.Input)), Unknown: c.Missing}
}

type ActorContext struct {
	ID     session.ID
	Signal ContextSignal
}
type TurnInfo struct {
	Number                int
	FirstInput, FirstRead *int64
	Calls                 int
	Rebuilt               bool
	Provider              string
}

// Group CLI continuations by the request they extend. Counters come from
// actual requests; an invocation total never stands in for its first call.
func (a *Accumulator) turnMeasurements() []TurnInfo {
	byTurn := make(map[*contextTurnLog]int)
	out := make([]TurnInfo, 0, len(a.turns))
	for _, t := range a.turns {
		x := a.context.turns[t.ID]
		if x == nil {
			continue
		}
		if _, ok := byTurn[x]; ok {
			continue
		}
		byTurn[x] = len(out)
		out = append(out, TurnInfo{Number: t.Number, Provider: x.key.Provider})
	}
	prior := map[*contextWindowLog]bool{}
	for _, r := range a.context.requests {
		i, ok := byTurn[r.turn]
		if !ok || !r.countKnown {
			continue
		}
		row := &out[i]
		if row.Calls == 0 {
			row.FirstInput, row.FirstRead = r.usage.Input, r.usage.Read
		}
		row.Calls++
		if r.window != nil && !prior[r.window] && r.window.open == "rebuild" {
			row.Rebuilt = true
		}
		prior[r.window] = true
	}
	return out
}

type Cycle struct {
	Reset   time.Time
	Samples []Sample
}

// AllowanceCycles keeps every observed point in each reported reset period.
// A missing percentage is a gap, not a zero. Never borrow a previous reset.
func (r Report) AllowanceCycles(w SubscriptionWindow) []Cycle {
	periods := map[time.Time][]Sample{}
	add := func(t, reset time.Time, p *float64) {
		if t.IsZero() || !r.At.IsZero() && t.After(r.At) || reset.IsZero() || !t.Before(reset) {
			return
		}
		reset = reset.UTC()
		point := Sample{At: t}
		if p != nil && validPercent(*p) {
			point.Value, point.Known = *p, true
		}
		periods[reset] = append(periods[reset], point)
	}
	if m := contextMeasurements(r); m != nil {
		for _, s := range m.Totals.Subscription {
			if s.Provider != w.Provider || s.Window != w.Window || s.ResetsAt == nil {
				continue
			}
			if w.WindowMinutes != nil && s.WindowMinutes.Value != nil && float64(*w.WindowMinutes) != *s.WindowMinutes.Value {
				continue
			}
			add(s.At, *s.ResetsAt, s.UsedPercent.Value)
		}
	}
	at := w.PercentObservedAt
	if at.IsZero() {
		at = w.ObservedAt
	}
	if w.UsedPercent != nil {
		add(at, w.ResetsAt, w.UsedPercent)
	}
	var result []Cycle
	for _, reset := range slices.SortedFunc(maps.Keys(periods), func(a, b time.Time) int { return b.Compare(a) }) {
		points := periods[reset]
		slices.SortStableFunc(points, func(a, b Sample) int { return a.At.Compare(b.At) })
		unique := points[:0]
		for _, point := range points {
			if n := len(unique); n > 0 && unique[n-1].At.Equal(point.At) {
				if point.Known {
					unique[n-1] = point
				}
				continue
			}
			unique = append(unique, point)
		}
		result = append(result, Cycle{reset, unique})
	}
	return result
}

func targetKey(call llm.ToolCall) string {
	if call.Name == "" || strings.TrimSpace(call.Arguments) == "" || strings.TrimSpace(call.Arguments) == "{}" {
		return ""
	}
	return reportID("target", call.Name+"\x00"+call.Arguments)
}
func (d *Dashboard) addProcessing(m *sessionMetrics, samples []ToolSample) {
	for _, v := range m.requests {
		if v.Duration.Known && v.Duration.Value > 0 && !v.At.IsZero() {
			d.ChildSpans = append(d.ChildSpans, TimeSpan{Start: v.At.Add(-time.Duration(v.Duration.Value * float64(time.Second))), End: v.At, Kind: TimeModel})
		}
	}
	for _, v := range samples {
		if !v.ChildWait && !v.Start.IsZero() && v.End.After(v.Start) {
			d.ChildSpans = append(d.ChildSpans, TimeSpan{Start: v.Start, End: v.End, Kind: TimeTools})
		}
	}
}

// ConcurrentWork returns the union of observed descendant execution during
// explicit waits. Time without a receipt remains unknown.
func ConcurrentWork(parent, children []TimeSpan, start, end time.Time) (wait, busy time.Duration) {
	var spans []TimeSpan
	for _, s := range children {
		if s.Kind == TimeModel || s.Kind == TimeTools {
			spans = append(spans, s)
		}
	}
	slices.SortFunc(spans, func(a, b TimeSpan) int { return a.Start.Compare(b.Start) })
	merged := spans[:0]
	for _, s := range spans {
		n := len(merged)
		if n > 0 && !s.Start.After(merged[n-1].End) {
			if s.End.After(merged[n-1].End) {
				merged[n-1].End = s.End
			}
			continue
		}
		merged = append(merged, s)
	}
	j := 0
	for _, p := range parent {
		if p.Kind != TimeChildren && p.Kind != TimeApproval && p.Kind != TimeLimit {
			continue
		}
		l, h := p.Start, p.End
		if l.Before(start) {
			l = start
		}
		if h.After(end) {
			h = end
		}
		if !h.After(l) {
			continue
		}
		wait += h.Sub(l)
		for j < len(merged) && !merged[j].End.After(l) {
			j++
		}
		for k := j; k < len(merged) && merged[k].Start.Before(h); k++ {
			a, b := merged[k].Start, merged[k].End
			if a.Before(l) {
				a = l
			}
			if b.After(h) {
				b = h
			}
			if b.After(a) {
				busy += b.Sub(a)
			}
		}
	}
	return
}
