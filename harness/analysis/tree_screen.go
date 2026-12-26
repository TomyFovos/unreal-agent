package analysis

import (
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// Screen keeps only the inputs to the selected sheet. The current subscription
// observations also feed the terminal footer and schedule refresh at a reset.
func (d TreeData) Screen(view viewer.AnalysisView) TreeData {
	r := d.Report
	screen := Report{Session: r.Session, At: r.At, Partial: r.Partial}
	if r.Tree != nil {
		screen.Tree = &TreeReport{Partial: r.Tree.Partial}
	}
	var dash Dashboard
	if r.Dashboard != nil {
		dash = *r.Dashboard
	}
	var projection Dashboard
	if r.Tree != nil && r.Tree.Work != nil && !view.Raw {
		w := r.Tree.Work
		switch view.View {
		case "Agents", "Errors":
			screen.Tree.Work = &WorkLinks{Attempts: w.Attempts, Judgments: w.Judgments, Decisions: w.Decisions}
		case "Time":
			screen.Tree.Work = &WorkLinks{Attempts: w.Attempts, Requests: w.Requests, Delays: w.Delays}
		case "Tools":
			screen.Tree.Work = &WorkLinks{Attempts: w.Attempts}
		}
	}
	switch view.View {
	case "Usage", "Agents", "Errors":
		projection.Actors = dash.Actors
	case "Tools", "Time":
		if !view.Raw {
			projection.Actors = slices.Clone(dash.Actors)
			for i := range projection.Actors {
				projection.Actors[i].Calls = nil
			}
		}
	}
	switch view.View {
	case "Overview":
		screen.CreatedAt, screen.UsageRetryAt = r.CreatedAt, r.UsageRetryAt
		screen.SubscriptionUsage, screen.ToolBridgeStatus = r.SubscriptionUsage, r.ToolBridgeStatus
		if r.Selection != nil {
			screen.Selection = &Selection{Provider: r.Selection.Provider}
		}
		projection.State, projection.Approval = dash.State, dash.Approval
		projection.Usage = screenUsage(dash.Usage, view.View)
		for _, c := range dash.Children {
			if c.State == "running" || c.Result == "failed" && (c.End.IsZero() || !c.End.Before(r.At.Add(-time.Hour))) {
				projection.Children = append(projection.Children, ChildSignal{Title: c.Title, State: c.State, Result: c.Result, End: c.End, ModelKey: c.ModelKey})
			}
		}
	case "Usage":
		screen.CreatedAt, screen.RoleUsage = r.CreatedAt, r.RoleUsage
		projection.Usage = screenUsage(dash.Usage, view.View)
	case SubscriptionUsageView, "Context":
		measurements := screenContext(contextMeasurements(r), view.View == SubscriptionUsageView)
		if screen.Tree != nil {
			screen.Tree.ContextMeasurements = measurements
		} else {
			screen.ContextMeasurements = measurements
		}
		if view.View == SubscriptionUsageView {
			screen.SubscriptionUsage = r.SubscriptionUsage
		} else {
			projection.Context = dash.Context
			projection.Contexts = dash.Contexts
			projection.BoundaryWrites, projection.OtherWrites = dash.BoundaryWrites, dash.OtherWrites
			for _, c := range dash.Children {
				projection.Children = append(projection.Children, ChildSignal{ID: c.ID, Title: c.Title})
			}
			screen.ContextPackage = r.ContextPackage
		}
	case "Agents":
		projection.Usage = screenUsage(dash.Usage, view.View)
		projection.Children = dash.Children
	case "Tools":
		projection.Tools = dash.Tools
		if len(dash.Tools) == 0 {
			for _, t := range r.ByTool {
				screen.ByTool = append(screen.ByTool, Tool{Name: t.Name, Counts: Counts{Elapsed: t.Elapsed,
					ElapsedPartial: t.ElapsedPartial, Calls: t.Calls, Canceled: t.Canceled, Completed: t.Completed, Failed: t.Failed, Unresolved: t.Unresolved}})
			}
		}
	case "Time":
		if view.Raw {
			screen.Timeline = r.Timeline
		} else {
			screen.UsageRetryAt = r.UsageRetryAt
			projection.Wall, projection.State = dash.Wall, dash.State
			projection.ChildSpans = dash.ChildSpans
		}
	case "Errors":
		screenFailures(&projection, dash, r.At)
		projection.Children = dash.Children
	case "Layers":
		r.Tree = r.orchestrationTree()
		if r.Tree != nil && screen.Tree == nil {
			screen.Tree = &TreeReport{Partial: r.Tree.Partial}
		}
		if r.Tree != nil && r.Tree.Orchestration != nil {
			projection.Team = TeamPeriods(r.Tree.Orchestration, r.Tree.Work)
			a := *r.Tree.Orchestration
			a.Actors = slices.Clone(a.Actors)
			for i := range a.Actors {
				a.Actors[i].Records = nil
				if i != 0 {
					a.Actors[i].Periods = nil
				}
			}
			screen.Tree.Orchestration = &a
			screen.Tree.Work = r.Tree.Work
		}
	case "Turns":
		projection.TurnInfo = dash.TurnInfo
		for _, t := range r.Turns {
			model := t.ObservedModel
			if model == "" && t.Selection != nil {
				model = t.Selection.Name
			}
			screen.Turns = append(screen.Turns, Turn{Number: t.Number, ObservedModel: model, Usage: screenTokens(t.Usage, false)})
		}
	}
	if r.Dashboard != nil {
		screen.Dashboard = &projection
	}
	return TreeData{Report: screen, Subscription: d.Subscription, screen: true}
}

func screenUsage(samples []UsageSample, view string) []UsageSample {
	out := make([]UsageSample, 0, len(samples))
	for _, u := range samples {
		key := ModelKey{Provider: u.Provider, Model: u.Model}
		sample := UsageSample{Session: u.Session, Role: u.Role, ModelKey: key, At: u.At,
			Usage: screenTokens(u.Usage, view == "Usage")}
		switch view {
		case "Overview":
			sample.ModelKey, sample.Session, sample.Role = ModelKey{}, "", ""
		case "Agents":
			sample.ModelKey, sample.At, sample.Role = ModelKey{}, time.Time{}, ""
		}
		out = append(out, sample)
	}
	return out
}

func screenFailures(out *Dashboard, dash Dashboard, now time.Time) {
	recent := func(at time.Time) bool { return !at.IsZero() && !at.Before(now.Add(-time.Hour)) && !at.After(now) }
	resolved := func(result string, at time.Time) bool {
		return recent(at) && (result == "failed" || result == "completed")
	}
	for _, t := range dash.Tools {
		if resolved(t.Result, t.End) {
			out.Tools = append(out.Tools, ToolSample{End: t.End, Result: t.Result})
		}
	}
	for _, at := range dash.ProviderOK {
		if recent(at) {
			out.ProviderOK = append(out.ProviderOK, at)
		}
	}
	out.Failures = slices.Clone(dash.Failures)
}

func screenTokens(u viewer.Usage, writes bool) viewer.Usage {
	out := viewer.Usage{Known: u.Known, Input: u.Input, CachedInput: u.CachedInput, Output: u.Output}
	if writes {
		out.CacheWriteInput = u.CacheWriteInput
	}
	for _, field := range u.Unknown {
		switch field {
		case llm.UsageInput, llm.UsageOutput, llm.UsageCachedInput:
			out.Unknown = append(out.Unknown, field)
		case llm.UsageCacheWriteInput:
			if writes {
				out.Unknown = append(out.Unknown, field)
			}
		}
	}
	return out
}

func screenContext(c *ContextMeasurements, subscription bool) *ContextMeasurements {
	if c == nil {
		return nil
	}
	out := &ContextMeasurements{}
	if subscription {
		for _, o := range c.Totals.Subscription {
			out.Totals.Subscription = append(out.Totals.Subscription, ContextSubscription{At: o.At, ContextDimensions: ContextDimensions{Provider: o.Provider},
				Window: o.Window, ResetsAt: o.ResetsAt, UsedPercent: ContextNumber{Value: o.UsedPercent.Value},
				WindowMinutes: ContextNumber{Value: o.WindowMinutes.Value}})
		}
		return out
	}
	out.ActivePolicies = c.ActivePolicies
	for _, s := range c.Sessions {
		if len(s.PolicyPeriods) == 0 {
			continue
		}
		periods := make([]ContextPolicyPeriod, 0, len(s.PolicyPeriods))
		for _, period := range s.PolicyPeriods {
			numbers := make(ContextNumbers)
			for _, field := range []string{"rebuilds", "boundary_after_tokens", "first_cache_read_share", "record_show_calls", "record_find_calls"} {
				if number, ok := period.Numbers[field]; ok {
					number.Source = ""
					numbers[field] = number
				}
			}
			period.Numbers = numbers
			periods = append(periods, period)
		}
		out.Sessions = append(out.Sessions, ContextSession{Session: s.Session, PolicyPeriods: periods})
	}
	return out
}

// Export keeps the existing export Report and the subscription evidence used
// when enriching it. The dashboard and question headings are UI-only.
func (d TreeData) Export() TreeData {
	d.screen = false
	d.Report.Dashboard = nil
	d.Report.Timeline = slices.Clone(d.Report.Timeline)
	for i := range d.Report.Timeline {
		d.Report.Timeline[i].Question = ""
	}
	return d
}
