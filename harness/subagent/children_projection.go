package subagent

import (
	"maps"
	"slices"
	"strings"
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// ChildStarts extracts the latest canonical start edges without retaining the
// execution state or the child configuration. Usage and analysis traverse the
// same start records, with different rules about missing child observations.
type ChildStarts struct {
	starts         map[operation.ID]ChildStart
	invalidPlans   map[operation.ID]bool
	invalidLineage map[operation.ID]bool
}

type ChildStart struct {
	ID                     session.ID
	Handle                 operation.ID
	Status                 operation.Status
	Template, Layer, Title string
	usageTitle             string
	budgetSteps            int
	usageReceipt           bool
	Selection              *sessionstore.RuntimeSelection
}

func (s *ChildStarts) Apply(parent session.ID, op operation.Operation) {
	if op.Type != operation.TypeRemoteJob {
		return
	}
	delete(s.starts, op.ID)
	delete(s.invalidPlans, op.ID)
	delete(s.invalidLineage, op.ID)
	plan, invalidPlan, invalidLineage := childStartPlan(parent, op)
	if invalidPlan {
		if s.invalidPlans == nil {
			s.invalidPlans = make(map[operation.ID]bool)
		}
		s.invalidPlans[op.ID] = true
	}
	if invalidLineage {
		s.invalidateLineage(op.ID)
	}
	if plan.ChildID == "" {
		return
	}
	if plan.Action == "continue" {
		if edge, ok := s.starts[plan.Handle]; ok {
			edge.Status = op.Status
			s.starts[plan.Handle] = edge
		}
		return
	}
	if s.starts == nil {
		s.starts = make(map[operation.ID]ChildStart)
	}
	s.starts[op.ID] = ChildStart{ID: plan.ChildID, Handle: op.ID, Status: op.Status,
		Template: plan.Template, Layer: plan.Configuration.Layer, Title: ChildTaskTitle(plan.Title()),
		usageTitle: childUsageTitle(plan), budgetSteps: plan.Brief.BudgetSteps, usageReceipt: plan.UsageReceipt,
		Selection: sessionstore.SelectionFromConfiguration(plan.Configuration.Runtime)}
}

// childStartPlan reads and verifies the canonical plan for both projections.
// A zero plan means the Operation does not prove a start edge for this parent.
func childStartPlan(parent session.ID, op operation.Operation) (start Plan, invalidPlan, invalidLineage bool) {
	if op.Type != operation.TypeRemoteJob {
		return Plan{}, false, false
	}
	job, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return Plan{}, false, true
	}
	if job.Plan.Type != PlanType {
		return Plan{}, false, false
	}
	plan, err := decodePlan(op.ID, job.Plan)
	if err != nil {
		return Plan{}, true, true
	}
	if plan.ParentID != parent {
		return Plan{}, false, true
	}
	if plan.Action != "start" && plan.Action != "continue" {
		return Plan{}, false, false
	}
	return plan, false, false
}

func (s *ChildStarts) invalidateLineage(id operation.ID) {
	if s.invalidLineage == nil {
		s.invalidLineage = make(map[operation.ID]bool)
	}
	s.invalidLineage[id] = true
}

// ValidLineage follows the old scoped descendant reader: any undecodable
// remote state or invalid subagent plan prevents that parent proving an edge.
func (s *ChildStarts) ValidLineage() bool { return len(s.invalidLineage) == 0 }
func (s *ChildStarts) Partial() bool      { return len(s.invalidPlans) != 0 }

// EstimatedRetainedBytes counts the occupied immediate map key/value
// slots, excluding buckets, strings and pointed-to selections.
func (s *ChildStarts) EstimatedRetainedBytes() int64 {
	return int64(len(s.starts))*int64(unsafe.Sizeof(operation.ID(""))+unsafe.Sizeof(ChildStart{})) +
		int64(len(s.invalidPlans)+len(s.invalidLineage))*int64(unsafe.Sizeof(operation.ID(""))+unsafe.Sizeof(false))
}

func (s *ChildStarts) Ordered() []ChildStart {
	out := make([]ChildStart, 0, len(s.starts))
	for _, id := range slices.Sorted(maps.Keys(s.starts)) {
		out = append(out, s.starts[id])
	}
	return out
}

// SubscriptionChildStarts retains only the canonical start edge identities.
type SubscriptionChildStarts struct {
	starts map[operation.ID]session.ID
}

type SubscriptionChildStart struct {
	ID     session.ID
	Handle operation.ID
}

// Apply updates the edge and reports whether it changed.
func (s *SubscriptionChildStarts) Apply(parent session.ID, op operation.Operation) bool {
	changed, _ := s.ApplyWithContinuation(parent, op)
	return changed
}

// ApplyWithContinuation also identifies a resumed child. A continuation can
// append to an archived record, but must never create a second start edge.
func (s *SubscriptionChildStarts) ApplyWithContinuation(parent session.ID, op operation.Operation) (changed bool, resumed session.ID) {
	old := s.starts[op.ID]
	plan, _, _ := childStartPlan(parent, op)
	if plan.Action == "continue" {
		return false, plan.ChildID
	}
	if plan.ChildID == "" {
		delete(s.starts, op.ID)
	} else {
		if s.starts == nil {
			s.starts = make(map[operation.ID]session.ID)
		}
		s.starts[op.ID] = plan.ChildID
	}
	return old != plan.ChildID, ""
}

// EstimatedRetainedBytes counts the occupied immediate map key/value slots.
func (s *SubscriptionChildStarts) EstimatedRetainedBytes() int64 {
	return int64(len(s.starts)) * int64(unsafe.Sizeof(operation.ID(""))+unsafe.Sizeof(session.ID("")))
}

func (s *SubscriptionChildStarts) Ordered() []SubscriptionChildStart {
	out := make([]SubscriptionChildStart, 0, len(s.starts))
	for _, id := range slices.Sorted(maps.Keys(s.starts)) {
		out = append(out, SubscriptionChildStart{ID: s.starts[id], Handle: id})
	}
	return out
}

func ChildTaskTitle(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#")); line != "" {
			return strings.Clone(strings.Join(strings.Fields(line), " "))
		}
	}
	return ""
}
