package analysis

import (
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// reportID joins rows across snapshots without exposing user-controlled names.
func reportID(kind, id string) string {
	if id == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(kind + "\x00" + id))
	return fmt.Sprintf("%s-%x", kind, digest[:12])
}

// A period starts at an applied runtime, never at a preference or pending
// selection. Its sequence is stable across resume, replay and clock skew.
type RoleInterval struct {
	ID string
	ModelKey
	Fast                             bool
	Branch, Sequence                 sessionstore.Sequence
	Revision                         uint64
	Source                           string
	Start, End                       time.Time
	Closed, Inherited                bool
	Samples, Missing, DifferentModel int
	Usage                            viewer.Usage
}
type roleSummary struct {
	Label           string `json:",omitzero"`
	Periods         []RoleInterval
	Purpose         string
	PurposeRevision uint64
	Branch          sessionstore.Sequence
}
type roleHistory struct {
	roleSummary
	turns map[session.TurnID]turnPeriod
}
type turnPeriod struct {
	period   int // 1-based, 0 means unknown
	sequence sessionstore.Sequence
}

// Position links the existing reconciled usage stream to the executor's
// runtime. It is kept out of the historical dashboard and public report.
type UsagePosition struct {
	Period             int
	Sequence, Turn     sessionstore.Sequence
	Kind, Source, Fast string
}

func (r *roleHistory) active() int {
	if n := len(r.Periods); n > 0 && !r.Periods[n-1].Closed {
		return n
	}
	return 0
}
func (r *roleHistory) close(at time.Time) {
	if i := r.active(); i != 0 {
		r.Periods[i-1].End = at
		r.Periods[i-1].Closed = true
	}
}
func (r *roleHistory) observe(id session.ID, item host.HistoryItem, active *sessionstore.RuntimeSelection) {
	source := ""
	switch v := item.Data.(type) {
	case sessionstore.Fork:
		r.close(item.RecordedAt)
		for i := range r.Periods {
			r.Periods[i].Inherited = true
		}
		r.Branch = item.Sequence
		r.Purpose, r.PurposeRevision, r.Label = "", 0, ""
		r.turns = nil
		return
	case sessionstore.HostRecord:
		switch v.Kind {
		case "configuration":
			var meta struct {
				PurposeID       string
				PurposeRevision uint64
			}
			if json.Unmarshal(v.Configuration, &meta) == nil {
				r.Label = viewer.SafeText(meta.PurposeID)
				r.Purpose, r.PurposeRevision = reportID("purpose", meta.PurposeID), meta.PurposeRevision
			}
			source = "configuration"
		case sessionstore.HostRuntimeApplied:
			source = "applied"
			if v.Selection != nil && strings.HasPrefix(v.Selection.RequestID, "model-version-rewrite:") {
				source = "version-rewrite"
			}
		default:
			return
		}
	case inbox.Input:
		if v.Kind != inbox.InputControl {
			return
		}
		if c, err := v.DecodeControlMessage(); err != nil || c.Mode != inbox.UpdateSettings {
			return
		}
		source = "settings"
	case session.Turn:
		if r.turns == nil {
			r.turns = make(map[session.TurnID]turnPeriod)
		}
		pos := turnPeriod{sequence: item.Sequence}
		if active != nil && active.Revision == v.RuntimeRevision {
			pos.period = r.active()
		}
		r.turns[v.ID] = pos
		return
	default:
		return
	}
	if active == nil {
		r.close(item.RecordedAt)
		return
	}
	key := modelKey(active)
	if i := r.active(); i != 0 {
		prev := r.Periods[i-1]
		if prev.ModelKey == key && prev.Fast == active.Fast {
			return
		}
		r.close(item.RecordedAt)
	}
	r.Periods = append(r.Periods, RoleInterval{ID: reportID("period", fmt.Sprintf("%s/%d/%d/%d", id, r.Branch, item.Sequence, len(r.Periods))), ModelKey: key, Fast: active.Fast, Branch: r.Branch, Sequence: item.Sequence, Revision: active.Revision, Source: source, Start: item.RecordedAt})
}
func (r *roleHistory) selection(turn session.TurnID, fallback *sessionstore.RuntimeSelection) *sessionstore.RuntimeSelection {
	p, ok := r.turns[turn]
	if !ok {
		return fallback
	}
	if p.period == 0 {
		return nil
	}
	if p.period == r.active() {
		return fallback
	}
	a := r.Periods[p.period-1]
	return &sessionstore.RuntimeSelection{Provider: a.Provider, Model: a.Model, Effort: llm.ReasoningEffort(a.Effort), Fast: a.Fast, Revision: a.Revision}
}
func (r *roleHistory) requestPosition(req RequestMetric, seq sessionstore.Sequence) UsagePosition {
	loc := UsagePosition{Period: r.active(), Sequence: seq, Kind: req.Kind, Source: "configured", Fast: req.Fast}
	if req.Kind == "response" {
		entry := r.turns[req.turn]
		loc.Period, loc.Turn = entry.period, entry.sequence
		if req.SelectionSource == "derived-from-responses" {
			loc.Source = "response"
		}
	}
	if req.Model == "" {
		loc.Source = "unknown"
	}
	return loc
}
func (r *roleHistory) activityPosition(a llm.ActivityRecord) UsagePosition {
	entry := r.turns[session.TurnID(a.ID)]
	loc := UsagePosition{Period: entry.period, Turn: entry.sequence, Kind: a.Kind, Source: "activity"}
	if a.Model == "" {
		loc.Source = "unknown"
	}
	if a.Usage != nil && a.Usage.Fast != nil {
		if *a.Usage.Fast {
			loc.Fast = "on"
		} else {
			loc.Fast = "off"
		}
	}
	return loc
}
func (n *TreeNode) intervalAt(seq sessionstore.Sequence) string {
	r := n.metrics().roles
	i := sort.Search(len(r.Periods), func(i int) bool { return r.Periods[i].Sequence > seq })
	if i == 0 || r.Periods[i-1].Branch != r.Branch && seq >= r.Branch {
		return ""
	}
	return r.Periods[i-1].ID
}

// Execution is a reconciled usage observation. A CLI total may be the finest
// available unit. It is not a count of calls, billed requests or credits.
type Execution struct {
	ModelKey
	Period             string
	Kind, Source, Fast string
	Sequence, Turn     sessionstore.Sequence
	At                 time.Time
	Usage              viewer.Usage
	Inherited          bool
}

type Executor struct {
	ID, Parent, Layer, Purpose   string
	PurposeRevision              uint64
	Observed                     bool
	Periods                      []RoleInterval
	Records                      []Execution
	Usage, Unassigned, Inherited viewer.Usage
}

type OrchestrationReport struct {
	Actors           []Executor
	Total, Delegated viewer.Usage
	MissingActors    int
}

func (t *Tree) accounting(report *TreeReport, root *Accumulator) *OrchestrationReport {
	if len(t.nodes) == 0 {
		return nil
	}
	out := &OrchestrationReport{Actors: make([]Executor, 0, len(t.nodes))}
	for i, n := range t.nodes {
		row := report.Sessions[i]
		var a Executor
		if root != nil && root.id == row.ID {
			a = buildExecutor(root.metrics, root.usageSamples(row.Layer))
		} else {
			if n.memo.actor == nil {
				x := buildExecutor(n.metrics(), n.usageSamples(row.Layer))
				n.memo.actor = &x
			}
			a = *n.memo.actor
		}
		a.Layer, a.Parent, a.Observed = row.Layer, reportID("session", string(row.ParentID)), row.Observed
		if !a.Observed {
			out.MissingActors++
			out.Total.Partial = true
			if i > 0 {
				out.Delegated.Partial = true
			}
		}
		if a.Usage.Known || a.Usage.Partial {
			mergeUsage(&out.Total, a.Usage)
			if i > 0 {
				mergeUsage(&out.Delegated, a.Usage)
			}
		}
		out.Actors = append(out.Actors, a)
	}
	return out
}

func buildExecutor(m *sessionMetrics, samples []UsageSample) Executor {
	r := m.roles
	a := Executor{ID: reportID("session", string(m.id)), Purpose: r.Purpose, PurposeRevision: r.PurposeRevision, Periods: slices.Clone(r.Periods), Records: make([]Execution, 0, len(samples))}
	for _, sample := range samples {
		pos := sample.Position
		x := Execution{ModelKey: sample.ModelKey, Sequence: pos.Sequence, Turn: pos.Turn, Kind: pos.Kind, Source: pos.Source, Fast: pos.Fast, At: sample.At, Usage: sample.Usage}
		if pos.Period > 0 && pos.Period <= len(a.Periods) {
			p := &a.Periods[pos.Period-1]
			x.Period, x.Inherited = p.ID, p.Inherited
			p.Samples++
			if !x.Usage.Known || x.Usage.Partial || len(x.Usage.Unknown) > 0 {
				p.Missing++
			}
			if x.Model != "" && x.Model != p.Model {
				p.DifferentModel++
			}
			mergeUsage(&p.Usage, x.Usage)
		} else {
			x.Inherited = r.Branch != 0 && (pos.Sequence > 0 && pos.Sequence < r.Branch || pos.Turn > 0 && pos.Turn < r.Branch)
			if !x.Inherited {
				mergeUsage(&a.Unassigned, x.Usage)
			}
		}
		if x.Inherited {
			mergeUsage(&a.Inherited, x.Usage)
		} else {
			mergeUsage(&a.Usage, x.Usage)
		}
		a.Records = append(a.Records, x)
	}
	return a
}

// GroupMain combines separate periods only on explicit request. The live
// period is never silently combined with a previous A in A -> B -> A.
func (a *OrchestrationReport) GroupMain() []RoleInterval {
	if a == nil || len(a.Actors) == 0 {
		return nil
	}
	type preset struct {
		ModelKey
		fast bool
	}
	index := map[preset]int{}
	var groups []RoleInterval
	for _, p := range a.Actors[0].Periods {
		if p.Inherited {
			continue
		}
		key := preset{p.ModelKey, p.Fast}
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, RoleInterval{ModelKey: p.ModelKey, Fast: p.Fast})
		}
		g := &groups[i]
		g.Samples += p.Samples
		g.Missing += p.Missing
		g.DifferentModel += p.DifferentModel
		if p.Samples > 0 {
			mergeUsage(&g.Usage, p.Usage)
		}
	}
	return groups
}
