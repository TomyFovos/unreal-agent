package viewer

import (
	"encoding/json/v2"
	"fmt"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

// subscriptionSummaryVersion identifies both the layout of an archived
// child's subscription summary and the derivation of every value in it.
// Change it whenever a stored value would be derived differently from the
// same record, or a type that the projection or the summary uses changes.
// TestSubscriptionSummaryVersion records a fingerprint of those types and a
// digest of a fixed tree's summaries for each version, and fails until both
// are updated together.
const subscriptionSummaryVersion = 3

// subscriptionSummary is the JSON form of an archived child's node in the
// descendant subscription projection: what merge reads from it. The provider
// that the projection follows is not stored. A sealed node reads nothing more
// from its record; a change resets it and reads the record again.
type subscriptionSummary struct {
	Version int
	Session session.ID
	End     localfile.ArchivedAnalysisEnd
	Parent  session.ID
	Handle  operation.ID
	Latest  llm.SubscriptionObservations
	Starts  []subagent.SubscriptionChildStart // in the order of their Operations
}

// The options keep nil and empty values apart, so that a decoded summary
// projects exactly what the replayed record projected. A member that this
// version does not store means another layout: the summary is rebuilt.
var subscriptionSummaryOptions = json.JoinOptions(json.Deterministic(true), json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true),
	json.RejectUnknownMembers(true))

func encodeSubscriptionSummary(s subscriptionSummary) ([]byte, error) {
	return json.Marshal(s, subscriptionSummaryOptions)
}

func decodeSubscriptionSummary(data []byte, id session.ID) (subscriptionSummary, error) {
	var s subscriptionSummary
	if err := json.Unmarshal(data, &s, subscriptionSummaryOptions); err != nil {
		return subscriptionSummary{}, err
	}
	if s.Version != subscriptionSummaryVersion || s.Session != id {
		return subscriptionSummary{}, fmt.Errorf("subscription summary of %q has version %d for %q", id, s.Version, s.Session)
	}
	return s, nil
}

// thaw projects a child that this tree has never read from the summary
// beside its archived record, without opening the record, if the summary
// still describes that record. merge checks its lineage as for any node.
func (r *subscriptionTree) thaw(n *subscriptionNode) bool {
	e, err := r.store.ArchiveIndex(n.id)
	if err != nil || e.Pending {
		return false
	}
	data, err := r.store.ReadArchivedSubscription(e)
	if err != nil {
		return false
	}
	s, err := decodeSubscriptionSummary(data, n.id)
	if err != nil {
		return false
	}
	if ok, err := r.store.ResumeArchivedSubscription(e, &n.cursor, s.End); err != nil || !ok {
		return false
	}
	n.lineage, n.latest = subscriptionLineage{s.Parent, s.Handle}, s.Latest
	n.sealed, n.order, n.summarized = true, s.Starts, true
	return true
}

// summarize keeps a summary beside the archived record that n has read
// through its end, unless a summary of that record is already there. It
// reports whether it wrote one. After a failed write the next Host reads the
// record, as before.
func (r *subscriptionTree) summarize(n *subscriptionNode) bool {
	e, err := r.store.ArchiveIndex(n.id)
	if err != nil || e.Pending {
		return false // a later refresh checks a pending index again
	}
	end, ok, err := r.store.ArchivedSubscriptionEnd(e, &n.cursor)
	if err != nil {
		return false
	}
	n.summarized = true // until bytes of the record are read again
	if !ok {
		return false
	}
	if data, err := r.store.ReadArchivedSubscription(e); err == nil {
		if s, err := decodeSubscriptionSummary(data, n.id); err == nil && s.End.Equal(end) {
			return false
		}
	}
	data, err := encodeSubscriptionSummary(subscriptionSummary{Version: subscriptionSummaryVersion, Session: n.id, End: end,
		Parent: n.lineage.parent, Handle: n.lineage.handle, Latest: n.latest, Starts: n.childStarts()})
	return err == nil && r.store.WriteArchivedSubscription(e, data) == nil
}
