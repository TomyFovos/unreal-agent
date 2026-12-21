package llm

import (
	"slices"
	"strings"
	"time"
)

// Allowance window statuses a provider records beside a window. They are
// closed values, so a screen names them instead of showing the provider's own
// word, and an older record without one reads as observed.
const (
	// SubscriptionUnlimited marks a seat with no cap on the window.
	SubscriptionUnlimited = "unlimited"
	// SubscriptionUnknown marks a window the provider could not be read for.
	SubscriptionUnknown = "unknown"
	// SubscriptionOverageAllowed marks a seat that may go past an exhausted
	// allowance. It is recorded only once nothing is left of the window.
	SubscriptionOverageAllowed = "overage_allowed"
)

// SubscriptionObservation pairs a provider's allowance window with the time
// its activity was recorded in canonical history.
type SubscriptionObservation struct {
	// LoginBoundary is a local, provider-wide cutoff. No CLI identity or
	// credential is stored. An empty window keeps it out of usage reports.
	LoginBoundary        bool `json:",omitzero"`
	Provider             string
	ObservedAt           time.Time `json:",omitzero"`
	PercentObservedAt    time.Time `json:",omitzero"` // when a later status carries an older percentage
	PercentInvalidatedAt time.Time `json:",omitzero"` // percentages through this observation are stale
	SubscriptionUsage
}

func (o SubscriptionObservation) PercentTime() time.Time {
	if !o.PercentObservedAt.IsZero() {
		return o.PercentObservedAt
	}
	return o.ObservedAt
}

// ClaudeWeeklyModel returns the model name from a per-model weekly window.
func ClaudeWeeklyModel(window string) string {
	model, ok := strings.CutPrefix(window, "seven_day_")
	if !ok {
		return ""
	}
	return model
}

func (o SubscriptionObservation) PeriodMinutes() int64 {
	if o.WindowMinutes != nil && *o.WindowMinutes > 0 {
		return *o.WindowMinutes
	}
	if o.Provider == "claude" {
		switch {
		case o.Window == "five_hour":
			return 5 * 60
		case o.Window == "seven_day" || ClaudeWeeklyModel(o.Window) != "":
			return 7 * 24 * 60
		}
	}
	return 0
}

func (o SubscriptionObservation) HasWindow() bool {
	return o.PeriodMinutes() > 0 || !o.ResetsAt.IsZero()
}

// SameCycle permits the provider to round a reset's Unix timestamp by a
// second between requests. Claude's /usage prints the reset minute while the
// event stream can name the exact second in that minute, so a minute-aligned
// or /usage observation also matches a reset within the same minute. The
// period is part of the window's identity.
func (o SubscriptionObservation) SameCycle(other SubscriptionObservation) bool {
	const resetJitter = 2 * time.Second
	if o.Provider != other.Provider || o.Window != other.Window || o.PeriodMinutes() != other.PeriodMinutes() || !o.HasWindow() {
		return false
	}
	if o.ResetsAt.IsZero() || other.ResetsAt.IsZero() {
		return o.ResetsAt.IsZero() && other.ResetsAt.IsZero()
	}
	diff := o.ResetsAt.Sub(other.ResetsAt).Abs()
	if o.Provider == "claude" &&
		(o.ResetsAt.Second() == 0 && o.ResetsAt.Nanosecond() == 0 ||
			other.ResetsAt.Second() == 0 && other.ResetsAt.Nanosecond() == 0 ||
			o.PercentFromClaudeUsage || other.PercentFromClaudeUsage) &&
		(diff <= time.Minute || o.ResetsAt.Truncate(time.Minute).Equal(other.ResetsAt.Truncate(time.Minute))) {
		return true
	}
	return diff <= resetJitter
}

// ResetDeadline is when the current window ends. A window whose reset was not
// reported still ends one period after its percentage was recorded.
func (o SubscriptionObservation) ResetDeadline() time.Time {
	if !o.ResetsAt.IsZero() {
		return o.ResetsAt
	}
	period := o.PeriodMinutes()
	if period <= 0 {
		return time.Time{}
	}
	at := o.ObservedAt
	if o.UsedPercent != nil && !o.PercentTime().IsZero() {
		at = o.PercentTime()
	}
	if at.IsZero() {
		return time.Time{}
	}
	return at.Add(time.Duration(period) * time.Minute)
}

func (o SubscriptionObservation) ResetPassed(now time.Time) bool {
	deadline := o.ResetDeadline()
	return !deadline.IsZero() && !now.Before(deadline)
}

// SubscriptionObservations retains one observation per provider and window.
// Claude's latest successful response has an empty window so it can also
// supersede a rejection observed by another Session.
type SubscriptionObservations []SubscriptionObservation

func (latest *SubscriptionObservations) Observe(activity ActivityRecord, at time.Time) {
	if activity.Kind != ActivitySubscriptionUsage || activity.Provider == "" {
		return
	}
	for _, usage := range activity.Subscription {
		if usage.Window != "" {
			latest.add(SubscriptionObservation{Provider: activity.Provider, ObservedAt: at, SubscriptionUsage: usage})
		}
	}
}

func (latest *SubscriptionObservations) ObserveClaudeSuccess(at time.Time) {
	if !at.IsZero() {
		latest.add(SubscriptionObservation{Provider: "claude", ObservedAt: at})
	}
}

func (latest *SubscriptionObservations) Merge(observations SubscriptionObservations) {
	for _, o := range observations {
		latest.add(o)
	}
}

func (o SubscriptionObservation) hasClaudeUsagePercent() bool {
	return o.Provider == "claude" && o.PercentFromClaudeUsage && o.UsedPercent != nil
}

func (o *SubscriptionObservation) invalidatePercent(through time.Time) {
	if through.After(o.PercentInvalidatedAt) {
		o.PercentInvalidatedAt = through
	}
	// Claude's status events only invalidate percentages from the event stream.
	if o.UsedPercent != nil && !o.hasClaudeUsagePercent() && !o.PercentTime().After(o.PercentInvalidatedAt) {
		o.UsedPercent, o.PercentObservedAt = nil, time.Time{}
	}
}

func (o *SubscriptionObservation) recoverAfterSuccess(at time.Time) {
	if o.Provider == "claude" && o.Status == "rejected" && at.After(o.ObservedAt) {
		o.invalidatePercent(o.ObservedAt)
	}
}

// carryClaudeUsagePercent keeps the independent /usage measurement through a
// later status update. The CLI prints the reset minute, but the stream can
// identify the exact second in that minute. Do not carry a sample into a new cycle.
func (o *SubscriptionObservation) carryClaudeUsagePercent(prior SubscriptionObservation) {
	period := o.PeriodMinutes()
	if period <= 0 || period != prior.PeriodMinutes() ||
		o.UsedPercent != nil && !o.PercentTime().Before(prior.PercentTime()) {
		return
	}
	reset := o.ResetsAt
	switch {
	case reset.IsZero():
		reset = prior.ResetsAt
	case prior.ResetsAt.IsZero():
		if prior.PercentTime().Before(reset.Add(-time.Duration(period) * time.Minute)) {
			return
		}
	case !o.SameCycle(prior) && !reset.Truncate(time.Minute).Equal(prior.ResetsAt.Truncate(time.Minute)):
		return
	}
	if !reset.IsZero() && !o.ObservedAt.Before(reset) ||
		reset.IsZero() && o.ObservedAt.Sub(prior.PercentTime()) >= time.Duration(period)*time.Minute {
		return
	}
	o.ResetsAt = reset
	o.UsedPercent, o.PercentObservedAt = prior.UsedPercent, prior.PercentTime()
	o.PercentFromClaudeUsage = true
}

// An older Host can flush after another terminal logged in, and the
// viewer can merge history in either order. Keep one cutoff per provider.
// A status recorded after login can still carry a pre-login percentage.
func (o *SubscriptionObservation) beforeLogin(at time.Time) bool {
	if o.ObservedAt.IsZero() {
		return false
	} // unobserved report placeholder
	if !o.ObservedAt.After(at) {
		return true
	}
	if o.UsedPercent != nil && !o.PercentTime().After(at) {
		o.UsedPercent, o.PercentObservedAt, o.PercentFromClaudeUsage = nil, time.Time{}, false
	}
	return false
}

func (latest *SubscriptionObservations) add(o SubscriptionObservation) {
	for _, prior := range *latest {
		if prior.LoginBoundary && prior.Provider == o.Provider && o.beforeLogin(prior.ObservedAt) {
			return
		}
	}
	if o.LoginBoundary {
		if o.ObservedAt.IsZero() {
			return
		}
		kept := (*latest)[:0]
		for _, prior := range *latest {
			if prior.Provider == o.Provider && prior.beforeLogin(o.ObservedAt) {
				continue
			}
			kept = append(kept, prior)
		}
		*latest = append(kept, o)
		return
	}
	if o.Provider == "claude" {
		if o.Window == "" {
			for i := range *latest {
				(*latest)[i].recoverAfterSuccess(o.ObservedAt)
			}
		} else if o.Status == "rejected" {
			for _, prior := range *latest {
				if prior.Provider == "claude" && prior.Window == "" && !prior.LoginBoundary {
					o.recoverAfterSuccess(prior.ObservedAt)
					break
				}
			}
		}
	}
	if o.Status == "allowed" && o.UsedPercent == nil {
		o.invalidatePercent(o.ObservedAt)
	}
	i := slices.IndexFunc(*latest, func(prior SubscriptionObservation) bool {
		return !prior.LoginBoundary && prior.Provider == o.Provider && prior.Window == o.Window
	})
	if i < 0 {
		*latest = append(*latest, o)
		return
	}
	older, newer := (*latest)[i], o
	if newer.ObservedAt.Before(older.ObservedAt) {
		older, newer = newer, older
	}
	if older.PercentInvalidatedAt.After(newer.PercentInvalidatedAt) {
		newer.invalidatePercent(older.PercentInvalidatedAt)
	}
	// The stream names the reset's exact second while /usage prints only its
	// minute. A later observation without a reset, or a /usage sample merged
	// through an exact-second event (including subsequent /usage refreshes in
	// the same cycle), keeps that exact second.
	if newer.hasClaudeUsagePercent() && !older.ResetsAt.IsZero() && older.ResetsAt.After(newer.ObservedAt) {
		if newer.ResetsAt.IsZero() {
			newer.ResetsAt = older.ResetsAt
		} else if newer.SameCycle(older) && (!older.PercentFromClaudeUsage ||
			(older.ResetsAt.Second() != 0 || older.ResetsAt.Nanosecond() != 0) &&
				newer.ResetsAt.Second() == 0 && newer.ResetsAt.Nanosecond() == 0) {
			newer.ResetsAt = older.ResetsAt
		}
	}
	if older.hasClaudeUsagePercent() {
		newer.carryClaudeUsagePercent(older)
	} else if (newer.Status == "rejected" || newer.Status == "allowed_warning") && older.UsedPercent != nil &&
		(newer.PercentInvalidatedAt.IsZero() || older.PercentTime().After(newer.PercentInvalidatedAt)) &&
		(newer.UsedPercent == nil || newer.PercentTime().Before(older.PercentTime())) {
		candidate := newer
		// A status-only update can omit metadata. Borrow it while the last
		// identified cycle is still open, or when a supplied reset matches.
		if newer.UsedPercent == nil {
			if candidate.ResetsAt.IsZero() && older.ResetsAt.After(newer.ObservedAt) {
				candidate.ResetsAt = older.ResetsAt
			}
			if candidate.PeriodMinutes() == 0 && !candidate.ResetsAt.IsZero() {
				candidate.WindowMinutes = older.WindowMinutes
			}
		}
		if candidate.SameCycle(older) && !older.ResetPassed(newer.ObservedAt) &&
			(!older.ResetsAt.IsZero() || candidate.PeriodMinutes() > 0 &&
				newer.ObservedAt.Sub(older.PercentTime()).Minutes() < float64(candidate.PeriodMinutes())) {
			newer = candidate
			newer.UsedPercent, newer.PercentObservedAt = older.UsedPercent, older.PercentTime()
		}
	}
	(*latest)[i] = newer
}

func (observations SubscriptionObservations) Clone() SubscriptionObservations {
	out := slices.Clone(observations)
	for i := range out {
		if out[i].UsedPercent != nil {
			out[i].UsedPercent = new(*out[i].UsedPercent)
		}
		if out[i].WindowMinutes != nil {
			out[i].WindowMinutes = new(*out[i].WindowMinutes)
		}
	}
	return out
}
