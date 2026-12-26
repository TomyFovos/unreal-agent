package subagent

import (
	"encoding/json/v2"
	"fmt"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/usage"
)

// spendSummaryVersion identifies both the layout of an archived child's spend
// summary and the derivation of every value in it. Change it whenever a
// stored value would be derived differently from the same record, or a type
// that the projection or the summary uses changes. TestSpendSummaryVersion
// records a fingerprint of those types and a digest of a fixed tree's
// summaries for each version, and fails until both are updated together.
const spendSummaryVersion = 5

// spendNode is the spend input of an archived child, decoded from the summary
// beside its record instead of replayed from that record.
type spendNode struct {
	seed usage.SpendSeed
	last time.Time
}

// spendSummary is the JSON form of the spend input of an archived child and
// of the usage tree below it. It holds no samples or tool data, and of each
// child's task only the title that the usage tree shows.
type spendSummary struct {
	Version int
	Session session.ID
	End     localfile.ArchivedAnalysisEnd

	// The tree that usage traverses below the child.
	Parent          session.ID
	Layer, Template string
	Starts          []spendStart // ordered by Operation ID
	Queued          map[operation.ID]uint64
	Started         map[operation.ID]bool

	// The child's own spend: its seed, and a bound of its sample times.
	Seed usage.SpendSeed
	Last time.Time
}

type spendStart struct {
	Purpose                string       `json:",omitzero"`
	MaxActive              int          `json:",omitzero"`
	MaxPerParent           int          `json:",omitzero"`
	Attempt                operation.ID `json:",omitzero"`
	ID                     session.ID
	Handle                 operation.ID
	Status                 operation.Status
	Template, Layer, Title string
	BudgetSteps            int
	UsageReceipt           bool
}

// The options keep nil and empty values apart, so that a decoded summary
// projects exactly what the replayed record projected. A member that this
// version does not store means another layout: the summary is rebuilt.
var spendSummaryOptions = json.JoinOptions(json.Deterministic(true), json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true),
	json.RejectUnknownMembers(true))

func encodeSpendSummary(s spendSummary) ([]byte, error) {
	return json.Marshal(s, spendSummaryOptions)
}

func decodeSpendSummary(data []byte, id session.ID) (spendSummary, error) {
	var s spendSummary
	if err := json.Unmarshal(data, &s, spendSummaryOptions); err != nil {
		return spendSummary{}, err
	}
	if s.Version != spendSummaryVersion || s.Session != id {
		return spendSummary{}, fmt.Errorf("spend summary of %q has version %d for %q", id, s.Version, s.Session)
	}
	return s, nil
}

// spendSummary records a node that has read its archived record through the
// end, identified by end.
func (n *usageNode) spendSummary(id session.ID, end localfile.ArchivedAnalysisEnd) spendSummary {
	s := spendSummary{Version: spendSummaryVersion, Session: id, End: end, Parent: n.Parent, Layer: n.layer, Template: n.template,
		Queued: n.queued, Started: n.started, Seed: n.SpendSeed(), Last: n.LastSampleAt()}
	if n.children.starts != nil {
		s.Starts = make([]spendStart, 0, len(n.children.starts))
	}
	for _, c := range n.children.Ordered() {
		s.Starts = append(s.Starts, spendStart{
			Purpose: c.limits.purpose, MaxActive: c.limits.total, MaxPerParent: c.limits.perParent,
			Attempt: c.attempt, ID: c.ID, Handle: c.Handle, Status: c.Status, Template: c.Template, Layer: c.Layer,
			Title: c.usageTitle, BudgetSteps: c.budgetSteps, UsageReceipt: c.usageReceipt})
	}
	return s
}

// node rebuilds a spend-only node from s, reading on from cursor.
func (s spendSummary) node(cursor localfile.UsageCursor) usageNode {
	n := usageNode{cursor: cursor, Parent: s.Parent, layer: s.Layer, template: s.Template, queued: s.Queued, started: s.Started,
		spend: &spendNode{seed: s.Seed, last: s.Last}, summarized: true}
	if s.Starts != nil {
		n.children.starts = make(map[operation.ID]usageStart, len(s.Starts))
	}
	for _, c := range s.Starts {
		n.children.starts[c.Handle] = usageStart{
			limits:  admissionLimits{purpose: c.Purpose, total: c.MaxActive, perParent: c.MaxPerParent},
			attempt: c.Attempt, ID: c.ID, Handle: c.Handle, Status: c.Status, Template: c.Template, Layer: c.Layer,
			usageTitle: c.Title, budgetSteps: c.BudgetSteps, usageReceipt: c.UsageReceipt}
	}
	return n
}

// thawSpend projects an archived child, for spend, from the summary beside
// its record without opening the record, if the summary still describes that
// record and every sample of the record precedes cutoff. A replay would then
// visit no sample of the child either: spend gets only its seed.
func (r *UsageReader) thawSpend(id session.ID, n *usageNode, cutoff time.Time) bool {
	e, err := r.store.ArchiveIndex(id)
	if err != nil || e.Pending {
		return false
	}
	data, err := r.store.ReadArchivedSpend(e)
	if err != nil {
		return false
	}
	s, err := decodeSpendSummary(data, id)
	if err != nil || !s.Last.Before(cutoff) {
		return false
	}
	cursor, ok, err := r.store.ResumeArchivedUsage(e, s.End)
	if err != nil || !ok {
		return false
	}
	*n = s.node(cursor)
	return true
}

// keepSpendSummary keeps a summary beside the archived record that n has
// read through its end, unless a summary of that record is already there.
// It reports whether it wrote one. After a failed write the next Host reads
// the record, as before.
func (r *UsageReader) keepSpendSummary(id session.ID, n *usageNode) bool {
	e, err := r.store.ArchiveIndex(id)
	if err != nil || e.Pending {
		return false // a later read checks a pending index again
	}
	end, ok, err := r.store.ArchivedUsageEnd(e, n.cursor)
	if err != nil {
		return false
	}
	n.summarized = true // until bytes of the record are read again
	if !ok {
		return false
	}
	if data, err := r.store.ReadArchivedSpend(e); err == nil {
		if s, err := decodeSpendSummary(data, id); err == nil && s.End.Equal(end) {
			return false
		}
	}
	data, err := encodeSpendSummary(n.spendSummary(id, end))
	return err == nil && r.store.WriteArchivedSpend(e, data) == nil
}
