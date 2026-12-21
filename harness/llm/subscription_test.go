package llm

import (
	"testing"
	"time"
)

func TestClaudeUsagePercentSurvivesStatusMerge(t *testing.T) {
	at := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	reset := at.Add(10 * time.Minute)
	observe := func(latest *SubscriptionObservations, u SubscriptionUsage, at time.Time) {
		u.Window = "five_hour"
		latest.Observe(ActivityRecord{Kind: ActivitySubscriptionUsage, Provider: "claude", Subscription: []SubscriptionUsage{u}}, at)
	}
	for _, tc := range []struct {
		name, status           string
		probeReset, eventReset time.Time
		at                     time.Time
		want                   bool
	}{
		{"matching displayed minute", "allowed", reset, reset.Add(43 * time.Second), reset.Add(time.Second), true},
		{"warning with no reset", "allowed_warning", reset, time.Time{}, at.Add(time.Minute), true},
		{"rejection with no utilization", "rejected", reset, reset.Add(43 * time.Second), at.Add(time.Minute), true},
		{"probe reset unreadable", "allowed", time.Time{}, reset, at.Add(time.Minute), true},
		{"both resets unknown", "allowed", time.Time{}, time.Time{}, at.Add(time.Minute), true},
		{"elapsed period without a reset", "allowed", time.Time{}, time.Time{}, at.Add(5 * time.Hour), false},
		{"expired even at exact second", "allowed", reset, reset.Add(43 * time.Second), reset.Add(43 * time.Second), false},
		{"new cycle", "allowed", reset, reset.Add(5 * time.Hour), reset, false},
		{"new cycle after unreadable reset", "allowed", time.Time{}, reset.Add(5 * time.Hour), reset, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probe, events SubscriptionObservations
			observe(&probe, SubscriptionUsage{UsedPercent: new(18.0), ResetsAt: tc.probeReset, PercentFromClaudeUsage: true}, at)
			observe(&events, SubscriptionUsage{Status: tc.status, ResetsAt: tc.eventReset}, tc.at)
			before, after := probe.Clone(), events.Clone()
			before.Merge(events)
			after.Merge(probe)
			for _, latest := range []SubscriptionObservations{before, after} {
				got := latest[0]
				if got.Status != tc.status || got.ObservedAt != tc.at {
					t.Fatalf("latest status not kept: %+v", got)
				}
				if !tc.want {
					if got.UsedPercent != nil {
						t.Fatalf("old percentage carried into a new cycle: %+v", got)
					}
					continue
				}
				wantReset := tc.eventReset
				if wantReset.IsZero() {
					wantReset = tc.probeReset
				}
				if got.UsedPercent == nil || *got.UsedPercent != 18 || got.PercentTime() != at ||
					!got.PercentFromClaudeUsage || got.ResetsAt != wantReset {
					t.Fatalf("independent usage measurement lost: %+v", got)
				}
			}
		})
	}
}

// A stream rate_limit_event names the reset's exact second; /usage prints only
// the minute. The exact second must survive a later /usage probe (or a probe
// with no reset at all), whichever array is merged into the other.
func TestClaudeUsageProbePreservesStreamResetSecond(t *testing.T) {
	start := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	minuteReset := start.Add(10 * time.Minute)
	exactReset := minuteReset.Add(43 * time.Second)
	for _, tc := range []struct {
		name       string
		probeReset time.Time
		probeAt    time.Time
	}{
		{"minute truncated probe after event", minuteReset, start.Add(time.Second)},
		{"probe without reset after event", time.Time{}, start.Add(time.Second)},
		{"probe before event", time.Time{}, start},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probeAt, eventAt := tc.probeAt, start
			if tc.name == "probe before event" {
				probeAt, eventAt = start, start.Add(time.Second)
			}
			observe := func(latest *SubscriptionObservations, u SubscriptionUsage, at time.Time) {
				u.Window = "five_hour"
				latest.Observe(ActivityRecord{Kind: ActivitySubscriptionUsage, Provider: "claude", Subscription: []SubscriptionUsage{u}}, at)
			}
			var probe, events SubscriptionObservations
			observe(&probe, SubscriptionUsage{UsedPercent: new(18.0), ResetsAt: tc.probeReset, PercentFromClaudeUsage: true}, probeAt)
			observe(&events, SubscriptionUsage{Status: "allowed", ResetsAt: exactReset}, eventAt)
			before, after := probe.Clone(), events.Clone()
			before.Merge(events)
			after.Merge(probe)
			wantStatus, wantAt := "allowed", eventAt
			if probeAt.After(eventAt) {
				wantStatus, wantAt = "", probeAt
			}
			for _, latest := range []SubscriptionObservations{before, after} {
				got := latest[0]
				if got.Status != wantStatus || !got.ObservedAt.Equal(wantAt) || got.UsedPercent == nil || *got.UsedPercent != 18 || !got.PercentFromClaudeUsage {
					t.Fatalf("probe measurement lost: %+v", got)
				}
				if !got.ResetsAt.Equal(exactReset) {
					t.Fatalf("stream reset second not preserved: %+v", got)
				}
			}
		})
	}
	// A second minute-aligned /usage refresh in the same cycle still keeps the
	// exact second inherited from the earlier stream event.
	var repeated SubscriptionObservations
	repeated.Observe(ActivityRecord{Kind: ActivitySubscriptionUsage, Provider: "claude", Subscription: []SubscriptionUsage{
		{Window: "five_hour", Status: "allowed", ResetsAt: exactReset},
	}}, start)
	repeated.Observe(ActivityRecord{Kind: ActivitySubscriptionUsage, Provider: "claude", Subscription: []SubscriptionUsage{
		{Window: "five_hour", UsedPercent: new(18.0), ResetsAt: minuteReset, PercentFromClaudeUsage: true},
	}}, start.Add(time.Second))
	repeated.Observe(ActivityRecord{Kind: ActivitySubscriptionUsage, Provider: "claude", Subscription: []SubscriptionUsage{
		{Window: "five_hour", UsedPercent: new(29.0), ResetsAt: minuteReset, PercentFromClaudeUsage: true},
	}}, start.Add(2*time.Minute))
	if got := repeated[0]; got.UsedPercent == nil || *got.UsedPercent != 29 || !got.ResetsAt.Equal(exactReset) {
		t.Fatalf("second /usage probe dropped exact reset second: %+v", got)
	}
}

func TestClaudeUsageProbesWithoutResetStayWithoutReset(t *testing.T) {
	start := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	observe := func(latest *SubscriptionObservations, used float64, at time.Time) {
		latest.Observe(ActivityRecord{Kind: ActivitySubscriptionUsage, Provider: "claude", Subscription: []SubscriptionUsage{
			{Window: "five_hour", UsedPercent: new(used), PercentFromClaudeUsage: true},
		}}, at)
	}
	var older, newer SubscriptionObservations
	observe(&older, 18.0, start)
	observe(&newer, 20.0, start.Add(time.Minute))
	before, after := older.Clone(), newer.Clone()
	before.Merge(newer)
	after.Merge(older)
	for _, latest := range []SubscriptionObservations{before, after} {
		got := latest[0]
		if !got.ResetsAt.IsZero() || got.UsedPercent == nil || *got.UsedPercent != 20 || !got.ObservedAt.Equal(start.Add(time.Minute)) {
			t.Fatalf("probe without reset acquired one or lost the newer percent: %+v", got)
		}
	}
}

func TestClaudeSameCycleMinuteAndSecondResets(t *testing.T) {
	minute := time.Date(2026, 12, 1, 7, 10, 0, 0, time.UTC)
	claude := func(reset time.Time, window string, fromUsage bool) SubscriptionObservation {
		return SubscriptionObservation{Provider: "claude", ObservedAt: reset.Add(-time.Hour),
			SubscriptionUsage: SubscriptionUsage{Window: window, ResetsAt: reset, PercentFromClaudeUsage: fromUsage}}
	}
	for _, tc := range []struct {
		name  string
		a, b  SubscriptionObservation
		cycle bool
	}{
		{"minute aligned against exact second", claude(minute, "five_hour", false), claude(minute.Add(43*time.Second), "five_hour", false), true},
		{"exact second against minute aligned", claude(minute.Add(43*time.Second), "five_hour", false), claude(minute, "five_hour", false), true},
		{"weekly minute against exact second", claude(minute, "seven_day", false), claude(minute.Add(59*time.Second), "seven_day", false), true},
		{"usage percent matches same minute", claude(minute.Add(43*time.Second), "five_hour", true), claude(minute.Add(50*time.Second), "five_hour", false), true},
		{"stream seconds outside jitter", claude(minute.Add(43*time.Second), "five_hour", false), claude(minute.Add(50*time.Second), "five_hour", false), false},
		{"different minute", claude(minute, "five_hour", false), claude(minute.Add(90*time.Second), "five_hour", false), false},
		{"within jitter", claude(minute.Add(time.Second), "five_hour", false), claude(minute.Add(3*time.Second), "five_hour", false), true},
		{"other provider keeps jitter", SubscriptionObservation{Provider: "openai-codex", ObservedAt: minute, SubscriptionUsage: SubscriptionUsage{Window: "five_hour", WindowMinutes: new(int64(300)), ResetsAt: minute}},
			SubscriptionObservation{Provider: "openai-codex", ObservedAt: minute, SubscriptionUsage: SubscriptionUsage{Window: "five_hour", WindowMinutes: new(int64(300)), ResetsAt: minute.Add(43 * time.Second)}}, false},
		{"different period", claude(minute, "five_hour", false), claude(minute.Add(43*time.Second), "seven_day", false), false},
		{"both resets unknown", claude(time.Time{}, "five_hour", false), claude(time.Time{}, "five_hour", false), true},
		{"one reset unknown", claude(time.Time{}, "five_hour", false), claude(minute, "five_hour", false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.a.SameCycle(tc.b) != tc.cycle || tc.b.SameCycle(tc.a) != tc.cycle {
				t.Fatalf("SameCycle(%+v, %+v) = %v, %v; want %v", tc.a, tc.b, tc.a.SameCycle(tc.b), tc.b.SameCycle(tc.a), tc.cycle)
			}
		})
	}
}

func TestResetDeadlineAndResetPassedUsePeriodWhenResetMissing(t *testing.T) {
	observed := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	period := 5 * time.Hour
	fiveHour := func(o SubscriptionObservation) SubscriptionObservation {
		o.Provider, o.Window = "claude", "five_hour"
		return o
	}
	for _, tc := range []struct {
		name     string
		o        SubscriptionObservation
		deadline time.Time
	}{
		{"explicit reset", fiveHour(SubscriptionObservation{ObservedAt: observed.Add(-period), SubscriptionUsage: SubscriptionUsage{UsedPercent: new(15.0), ResetsAt: observed}}), observed},
		{"period from observation", fiveHour(SubscriptionObservation{ObservedAt: observed, SubscriptionUsage: SubscriptionUsage{UsedPercent: new(15.0)}}), observed.Add(period)},
		{"period from percent time", fiveHour(SubscriptionObservation{ObservedAt: observed.Add(10 * time.Minute), PercentObservedAt: observed, SubscriptionUsage: SubscriptionUsage{UsedPercent: new(15.0)}}), observed.Add(period)},
		{"status only uses observation", fiveHour(SubscriptionObservation{ObservedAt: observed, SubscriptionUsage: SubscriptionUsage{Status: "allowed"}}), observed.Add(period)},
		{"unobserved placeholder", fiveHour(SubscriptionObservation{}), time.Time{}},
		{"unknown period", SubscriptionObservation{Provider: "openai-codex", ObservedAt: observed, SubscriptionUsage: SubscriptionUsage{Window: "primary", UsedPercent: new(15.0)}}, time.Time{}},
		{"window minutes period", SubscriptionObservation{Provider: "openai-codex", ObservedAt: observed, SubscriptionUsage: SubscriptionUsage{Window: "primary", WindowMinutes: new(int64(300)), UsedPercent: new(15.0)}}, observed.Add(period)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.o.ResetDeadline(); !got.Equal(tc.deadline) {
				t.Fatalf("ResetDeadline = %v, want %v", got, tc.deadline)
			}
			if tc.deadline.IsZero() {
				for _, now := range []time.Time{{}, observed, observed.Add(100 * period)} {
					if tc.o.ResetPassed(now) {
						t.Fatalf("ResetPassed(%v) = true without a deadline", now)
					}
				}
				return
			}
			if tc.o.ResetPassed(tc.deadline.Add(-time.Second)) {
				t.Fatal("ResetPassed before the deadline")
			}
			if !tc.o.ResetPassed(tc.deadline) || !tc.o.ResetPassed(tc.deadline.Add(time.Second)) {
				t.Fatal("ResetPassed at or after the deadline")
			}
		})
	}
	// A percentage is current at and after its own observation until the period elapses.
	o := fiveHour(SubscriptionObservation{ObservedAt: observed, SubscriptionUsage: SubscriptionUsage{UsedPercent: new(15.0)}})
	if o.ResetPassed(o.ObservedAt) || o.ResetPassed(o.ObservedAt.Add(period-time.Second)) {
		t.Fatal("window expired before its period elapsed")
	}
}
