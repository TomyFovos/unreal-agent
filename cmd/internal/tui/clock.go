package tui

import (
	"time"

	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// nextRender schedules the next visible clock change. Input, resize and
// canonical updates can always wake the loop independently of this deadline.
func nextRender(s Snapshot, u UIState, view ViewMode) time.Time {
	deadline := u.Notification.Until
	consider := func(next time.Time) {
		if next.After(u.Now) && (deadline.IsZero() || next.Before(deadline)) {
			deadline = next
		}
	}
	considerElapsed := func(row viewer.Row) {
		if !row.Elapsed.Known || row.CreatedAt.IsZero() || row.Runtime != viewer.RuntimeRunning || row.Finish != nil || row.End != nil {
			return
		}
		age := u.Now.Sub(row.CreatedAt)
		step := time.Minute
		if age < time.Minute {
			step = time.Second
		}
		boundary := row.CreatedAt.Add(age.Truncate(step) + step)
		if boundary.Nanosecond() != 0 {
			boundary = boundary.Truncate(time.Second).Add(time.Second)
		}
		consider(boundary)
	}
	if p := u.analysis; p != nil {
		if p.picker == nil && p.view == "Overview" && u.Parent != nil {
			considerElapsed(*u.Parent)
		}
		if p.picker == nil && p.cancelRead == nil {
			if !p.hasSheet() || p.changed(s, u.Viewer) || !p.refreshAt.IsZero() && !u.Now.Before(p.refreshAt) {
				consider(p.nextRead)
			}
			consider(p.refreshAt)
		}
		return deadline
	}
	if u.Sheet != nil && u.Sheet.usage {
		consider(nextSubscriptionReset(s, u))
	}
	if u.cache != nil {
		u.index = u.cache.index
	}
	running := runtime(s) == "running"
	working := running && mainBusy(s)
	usageWait := s.Progress != nil && s.Progress.Mode == "usage_limit_wait"
	if u.Busy || !s.Connected || working && !usageWait {
		interval := time.Second
		if !u.Theme.Still {
			interval = 120 * time.Millisecond
		}
		consider(u.Now.Truncate(interval).Add(interval))
		return deadline
	}

	// Waiting on children is static. Retain second-level updates for elapsed
	// times and stalls; individual generating cards still animate below.
	if running && !working && workingChildren(s, u) != 0 {
		consider(u.Now.Truncate(time.Second).Add(time.Second))
	}
	if view == ViewChat {
		return deadline
	}
	for _, row := range u.Viewer.Rows {
		considerElapsed(row)
		if !u.Theme.Still && row.ModelPhase != "" && childVisualState(row, s) == stateWorking {
			consider(u.Now.Truncate(120 * time.Millisecond).Add(120 * time.Millisecond))
		}
		// Activity moves across the same rolling minute buckets as the cards.
		// Coalesce nearby boundaries at the display's one-second resolution.
		bucket := func(at time.Time) {
			age := u.Now.Sub(at)
			if !at.IsZero() && age >= 0 && age <= 10*time.Minute {
				boundary := at.Add(age.Truncate(time.Minute) + time.Minute)
				consider(boundary.Truncate(time.Second).Add(time.Second))
			}
		}
		bucket(row.CreatedAt)
		for _, at := range row.RecentActivity {
			bucket(at)
		}
	}
	return deadline
}
