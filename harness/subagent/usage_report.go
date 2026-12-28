package subagent

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/usage"
)

// Read projects the caller's Session and its whole subtree, including archived
// children. All windows end at now, in the caller's local zone for Today.
func (r *UsageReader) Read(ctx context.Context, root session.ID, now time.Time, since time.Duration) (UsageReport, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := usage.SpendCutoff(now)
	entries, err := r.readTreeAt(ctx, root, false, usageReport, cutoff)
	if err != nil {
		return UsageReport{}, err
	}
	report := UsageReport{Root: root, At: now, Since: since.String()}
	report.Sessions, report.TopChildren = usageRows(entries, true)
	report.Partial = report.Sessions[0].Partial
	all, err := r.allTime(ctx, root, entries)
	if err != nil {
		return UsageReport{}, err
	}
	var latest llm.SubscriptionObservations
	for _, entry := range entries {
		if entry.node != nil {
			latest.Merge(entry.node.Latest)
		}
	}
	report.Allowances, err = r.readAllowances(ctx, root, entries, latest, now)
	if err != nil {
		return UsageReport{}, err
	}
	var wholeTree, own usageWindowsBuilder
	spend := usage.NewSpendBuilder(now)
	from := now.Add(-max(time.Hour, since))
	for i, entry := range entries {
		if n := entry.node; n != nil {
			projected, err := r.windowProjection(ctx, n, entry.ID, minTime(from, cutoff))
			if err != nil {
				return UsageReport{}, err
			}
			projected.SeedSpend(spend)
			for sample := range projected.Samples {
				wholeTree.add(entry.Role, sample, now, since)
				if i == 0 {
					own.add(entry.Role, sample, now, since)
				}
				spend.Add(sample)
			}
		}
	}
	windows := wholeTree.windows(all)
	report.All, report.Last10m, report.Last60m, report.Recent = windows.All, windows.Last10m, windows.Last60m, windows.Recent
	var ownAll usage.WindowBuilder
	ownAll.Merge(entries[0].Role, entries[0].node.All(), true)
	report.Own = own.windows(ownAll.Window())
	report.CallsPerHour = float64(report.Recent.Totals.Calls) / since.Hours()
	report.Spend = spend.Spend(report.Partial)
	return report, nil
}

// launchUsage is a snapshot for the start receipt, not a ledger request.
// Only refresh the caller (also needed for queue admission). Fold available
// provider subtotals and observed allowances without replaying old charges,
// forecasting against historical windows or building spend and rankings.
func (r *UsageReader) launchUsage(ctx context.Context, root session.ID, now time.Time) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.readTreeAt(ctx, root, false, usageLaunch, usage.SpendCutoff(now))
	if err != nil {
		return []string{"Session tree usage unknown"}
	}
	var totals usage.WindowBuilder
	var latest llm.SubscriptionObservations
	var partial, missingCharges bool
	old, ok := r.all[root]
	reuseCharges := ok && slices.Equal(old.key, allKey(entries))
	for _, entry := range entries {
		partial = partial || entry.Partial
		if n := entry.node; n != nil {
			latest.Merge(n.Latest)
			if !mergeUsage(&totals, entry, reuseCharges) {
				missingCharges = true
			}
		}
	}
	if reuseCharges {
		totals.SetChargeValues(old.totals.Window())
	}
	providers := totals.Window().ByProvider
	if missingCharges {
		for i := range providers {
			providers[i].Charges = nil
		}
	}
	lines := usage.ProviderLines(providers, usage.Allowances(now, latest, nil))
	if partial {
		return append([]string{"Session tree usage partial (cached sessions only)"}, lines...)
	}
	if len(lines) == 0 {
		return []string{"No recorded model calls in this Session tree."}
	}
	return lines
}

// ReadSessionUsage returns the ledger's session rows for the Agents sheet.
// Share the normal cursors, but skip historical charge and allowance replays,
// time windows, spend and the separate ranking of direct children.
func (r *UsageReader) ReadSessionUsage(ctx context.Context, root session.ID, now time.Time) ([]SessionUsage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.readTreeAt(ctx, root, false, usageReport, usage.SpendCutoff(now))
	if err != nil {
		return nil, err
	}
	rows, _ := usageRows(entries, false)
	return rows, nil
}

// ReadSpend returns only the expenditure shown by the regular TUI poll.
// It does not build a report or traverse older samples or allowance history.
func (r *UsageReader) ReadSpend(ctx context.Context, root session.ID, now time.Time) ([]usage.Spend, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := usage.SpendCutoff(now)
	entries, err := r.readTreeAt(ctx, root, false, usageSpend, cutoff)
	if err != nil {
		return nil, err
	}
	spend := usage.NewSpendBuilder(now)
	partial := false
	for _, entry := range entries {
		partial = partial || entry.Partial
		if n := entry.node; n != nil {
			if s := n.spend; s != nil {
				// An archived child whose samples all precede cutoff.
				s.seed.Seed(spend)
				continue
			}
			projected, err := r.windowProjection(ctx, n, entry.ID, cutoff)
			if err != nil {
				return nil, err
			}
			projected.SeedSpend(spend)
			for sample := range projected.Samples {
				spend.Add(sample)
			}
		}
	}
	return spend.Spend(partial), nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func usageRows(entries []usageEntry, rankChildren bool) ([]SessionUsage, []SessionUsage) {
	rows := make([]SessionUsage, len(entries))
	tree := make([]usage.TotalsBuilder, len(entries))
	index := make(map[session.ID]int, len(entries))
	for i, entry := range entries {
		index[entry.ID] = i
		rows[i] = entry.SessionUsage
		if entry.node != nil {
			rows[i].Own = entry.node.Totals()
			tree[i].Merge(rows[i].Own)
		}
	}
	var top []SessionUsage
	for i := len(entries) - 1; i >= 0; i-- {
		row := &rows[i]
		row.Subtree = tree[i].Totals()
		if i > 0 {
			parent := index[row.Parent]
			tree[parent].Merge(row.Subtree)
			rows[parent].Partial = rows[parent].Partial || row.Partial
			if rankChildren && parent == 0 {
				top = append(top, *row)
			}
		}
	}
	slices.SortFunc(top, func(a, b SessionUsage) int {
		return cmp.Or(cmp.Compare(b.Subtree.Calls, a.Subtree.Calls), cmp.Compare(a.ID, b.ID))
	})
	return rows, top
}

func (r *UsageReader) topChildren(ctx context.Context, root session.ID) ([]SessionUsage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.readTree(ctx, root, false, usageChildInspect)
	if err != nil {
		return nil, err
	}
	_, top := usageRows(entries, true)
	return top, nil
}

func (r *UsageReader) replay(ctx context.Context, id session.ID, n *usageNode, visit func(localfile.UsageRecord)) error {
	bytes, err := r.store.ReplayUsage(ctx, id, n.cursor, visit)
	r.observeUsageRead(usageReport, false, 0, bytes)
	return err
}

func (r *UsageReader) windowProjection(ctx context.Context, n *usageNode, id session.ID, from time.Time) (*usage.Projection, error) {
	if !n.NeedsHistory(from) {
		return &n.Projection, nil
	}
	var old usage.Projection
	old.Prune(from)
	err := r.replay(ctx, id, n, func(row localfile.UsageRecord) {
		if row.Kind == sessionstore.ItemTurn {
			old.Turn(row.Turn)
		}
		if row.Host != nil {
			old.ObserveHost(row.At, *row.Host)
		}
		if row.Response != nil {
			old.ObserveResponse(row.At, *row.Response)
		}
	})
	return &old, err
}

type usageAllKey struct {
	id       session.ID
	role     string
	revision uint64
}
type usageAll struct {
	key    []usageAllKey
	totals usage.WindowBuilder
}

func allKey(entries []usageEntry) []usageAllKey {
	var key []usageAllKey
	for _, e := range entries {
		if n := e.node; n != nil && n.HasChargeValues() {
			key = append(key, usageAllKey{e.ID, e.Role, n.chargeRevision})
		}
	}
	return key
}

// mergeUsage preserves the ledger's order of addition at rounding
// boundaries. False means exact charges require replaying the record.
// The full ledger can do that, but the launch receipt must not.
func mergeUsage(totals *usage.WindowBuilder, e usageEntry, reuseCharges bool) bool {
	w := e.node.All()
	shared := !reuseCharges && totals.SharesChargeValues(w.Totals)
	totals.Merge(e.Role, w, !reuseCharges && !shared)
	return !shared || e.node.RetainedCharges(func(s usage.Sample) { totals.AddChargeValues(e.Role, s) })
}

func (r *UsageReader) allTime(ctx context.Context, root session.ID, entries []usageEntry) (usage.Window, error) {
	key := allKey(entries)
	old, ok := r.all[root]
	reuseCharges := ok && slices.Equal(old.key, key)
	var totals usage.WindowBuilder
	var replayed bool
	for _, e := range entries {
		n := e.node
		if n == nil {
			continue
		}
		if mergeUsage(&totals, e, reuseCharges) {
			continue
		}
		// Responses' charges are kept even when a stream supplies their call
		// count. Pending streams themselves never contribute a charge value.
		replayed = true
		var s usage.Session
		err := r.replay(ctx, e.ID, n, func(row localfile.UsageRecord) {
			if row.Host != nil && (row.Host.Kind == "configuration" || row.Host.Kind == sessionstore.HostRuntimeApplied) {
				s.Host(row.At, *row.Host)
			} else if row.Host != nil && row.Host.Kind == sessionstore.HostReply {
				if sample, ok := s.Reply(row.At, row.Host.Reply); ok {
					totals.AddChargeValues(e.Role, sample)
				}
			}
			if row.Response != nil {
				if _, sample, ok := s.Response(row.At, *row.Response); ok {
					totals.AddChargeValues(e.Role, sample)
				}
			}
		})
		if err != nil {
			return usage.Window{}, err
		}
	}
	if reuseCharges {
		totals.SetChargeValues(old.totals.Window())
	}
	window := totals.Window()
	if replayed {
		if r.all == nil {
			r.all = make(map[session.ID]usageAll)
		}
		r.all[root] = usageAll{key: key, totals: totals}
	} else if !reuseCharges {
		delete(r.all, root)
	}
	return window, nil
}

type usageAllowanceKey struct {
	id       session.ID
	revision uint64
}
type usageAllowance struct {
	key     []usageAllowanceKey
	history []llm.SubscriptionObservation
}

func (r *UsageReader) readAllowances(ctx context.Context, root session.ID, entries []usageEntry, latest llm.SubscriptionObservations, now time.Time) ([]usage.Allowance, error) {
	need := false
	for _, e := range entries {
		if e.node != nil && e.node.history.NeedsReplay(latest) {
			need = true
			break
		}
	}
	var key []usageAllowanceKey
	if need {
		for _, e := range entries {
			if e.node != nil {
				key = append(key, usageAllowanceKey{e.ID, e.node.allowanceRevision})
			}
		}
		if old, ok := r.allowance[root]; ok && slices.Equal(old.key, key) {
			return usage.Allowances(now, latest, old.history), nil
		}
	}
	var history []llm.SubscriptionObservation
	for _, e := range entries {
		if n := e.node; n != nil {
			if !n.history.NeedsReplay(latest) {
				history = n.history.Append(history, latest)
				continue
			}
			err := r.replay(ctx, e.ID, n, func(row localfile.UsageRecord) {
				if row.Host != nil {
					usage.AllowanceObservations(row.At, *row.Host, func(o llm.SubscriptionObservation) {
						for _, w := range latest {
							if usage.AllowanceEvidence(w, o) {
								history = append(history, o)
								break
							}
						}
					})
				}
			})
			if err != nil {
				return nil, err
			}
		}
	}
	if need {
		if r.allowance == nil {
			r.allowance = make(map[session.ID]usageAllowance)
		}
		r.allowance[root] = usageAllowance{key: key, history: history}
	} else {
		delete(r.allowance, root)
	}
	return usage.Allowances(now, latest, history), nil
}
