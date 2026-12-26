package usage

import (
	"cmp"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// Projection folds finalized responses and uncharged pending Claude requests
// into all-time totals. Only the samples needed for time windows are retained.
// A pending invocation's grouped counters allow a late response to replace
// every request, including those that have already left the time windows.
type Projection struct {
	Session
	all                                                       WindowBuilder
	pending                                                   map[session.TurnID]*pendingUsage
	replyCalls                                                map[string]int
	recent                                                    []Sample
	recentFirst, cutoff, dropped, firstResponse, firstPending time.Time
	knownSpend                                                map[spendKey]time.Time
	oldCharges                                                bool
}

type pendingUsage struct {
	calls  int
	first  time.Time
	models groupBuilders
	recent []Sample
}

// SpendCutoff covers Today in now's zone, including long civil days, and
// the elapsed-time rate window. Future observations are retained as well.
func SpendCutoff(now time.Time) time.Time {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if rate := now.Add(-BurnLookback); rate.Before(day) {
		return rate
	}
	return day
}

func (p *Projection) Prune(cutoff time.Time) {
	if !cutoff.After(p.cutoff) {
		return
	}
	p.cutoff = cutoff
	if !p.recentFirst.IsZero() && p.recentFirst.Before(cutoff) {
		p.recent, p.recentFirst = p.pruneSamples(p.recent)
	}
	for _, pending := range p.pending {
		if len(pending.recent) > 0 {
			pending.recent, _ = p.pruneSamples(pending.recent)
		}
	}
}

func (p *Projection) pruneSamples(samples []Sample) ([]Sample, time.Time) {
	out := samples[:0]
	var first time.Time
	for _, s := range samples {
		if !s.At.Before(p.cutoff) {
			out = append(out, s)
			first = earlier(first, s.At)
		} else {
			p.noteDropped(s.At)
			p.oldCharges = p.oldCharges || HasChargeValue(s.Charge)
		}
	}
	clear(samples[len(out):])
	if len(out) < cap(out)/2 {
		out = append([]Sample(nil), out...)
	}
	return out, first
}

func (p *Projection) noteDropped(at time.Time) {
	if at.After(p.dropped) {
		p.dropped = at
	}
}

func (p *Projection) keep(s Sample) bool {
	if s.At.IsZero() {
		p.oldCharges = p.oldCharges || HasChargeValue(s.Charge)
		return false
	}
	if s.At.Before(p.cutoff) {
		p.noteDropped(s.At)
		p.oldCharges = p.oldCharges || HasChargeValue(s.Charge)
		return false
	}
	return true
}

func earlier(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

func (p *Projection) ObserveHost(at time.Time, h sessionstore.HostRecord) bool {
	if h.Kind == sessionstore.HostReply {
		s, ok := p.Reply(at, h.Reply)
		if ok {
			if p.replyCalls == nil {
				p.replyCalls = make(map[string]int)
			}
			p.replyCalls[s.Provider] += s.Calls
			p.addFinal(s)
		}
		return ok
	}
	turn, s, ok := p.Host(at, h)
	if !ok {
		return false
	}
	if p.pending == nil {
		p.pending = make(map[session.TurnID]*pendingUsage)
	}
	pending := p.pending[turn]
	if pending == nil {
		pending = &pendingUsage{models: make(groupBuilders)}
		p.pending[turn] = pending
	}
	pending.calls++
	pending.first = earlier(pending.first, s.At)
	p.firstPending = earlier(p.firstPending, s.At)
	pending.models.builder(groupKey{provider: s.Provider, model: s.Model}).Add(s)
	p.all.addSessionSample(s)
	if p.keep(s) {
		pending.recent = append(pending.recent, s)
	}
	return true
}

func (p *Projection) ObserveResponse(at time.Time, r sessionstore.ModelResponse) (Sample, bool) {
	turn, s, ok := p.Response(at, r)
	if !ok {
		return Sample{}, false
	}
	if pending := p.pending[turn]; pending != nil {
		s.Calls = pending.calls
		for key, group := range pending.models {
			p.all.removePending(key, group.totals)
		}
		delete(p.pending, turn)
		if pending.first.Equal(p.firstPending) {
			p.firstPending = time.Time{}
			for _, pending := range p.pending {
				p.firstPending = earlier(p.firstPending, pending.first)
			}
		}
	}
	p.addFinal(s)
	return s, true
}

func (p *Projection) addFinal(s Sample) {
	p.firstResponse = earlier(p.firstResponse, s.At)
	if s.Charge != nil && s.Charge.Charged != nil && s.Charge.Currency != "" && !s.At.IsZero() {
		if p.knownSpend == nil {
			p.knownSpend = make(map[spendKey]time.Time)
		}
		key := spendKey{s.Provider, s.Charge.Currency}
		p.knownSpend[key] = earlier(p.knownSpend[key], s.At)
	}
	p.all.addSessionSample(s)
	if p.keep(s) {
		p.recent = append(p.recent, s)
		p.recentFirst = earlier(p.recentFirst, s.At)
	}
}

func (p *Projection) HasChargeValues() bool {
	for _, a := range p.all.total.charges {
		if a.Charged.Value != nil || a.List.Value != nil {
			return true
		}
	}
	return false
}

func (p *Projection) SampleCount() int {
	count := len(p.recent)
	for _, pending := range p.pending {
		count += len(pending.recent)
	}
	return count
}
func (p *Projection) Totals() Totals { return p.all.total.Totals() }
func (p *Projection) All() Window    { return p.all.Window() }
func (p *Projection) Calls(yield func(provider string, calls int) bool) {
	for key, b := range p.all.providers {
		if !yield(key.provider, b.totals.Calls) {
			return
		}
	}
}

// WorkingCalls keeps a separate answer to a person outside the budget for
// the delegated task. The usage ledger still includes both kinds of call.
func (p *Projection) WorkingCalls(yield func(provider string, calls int) bool) {
	for provider, calls := range p.Calls {
		if work := calls - p.replyCalls[provider]; work > 0 && !yield(provider, work) {
			return
		}
	}
}

func (p *Projection) NeedsHistory(cutoff time.Time) bool {
	return !p.dropped.IsZero() && !p.dropped.Before(cutoff)
}

// RetainedCharges replays numeric charges without opening the record if all
// the evidence is still in the current windows.
func (p *Projection) RetainedCharges(yield func(Sample)) bool {
	if p.oldCharges {
		return false
	}
	for _, s := range p.recent {
		if HasChargeValue(s.Charge) {
			yield(s)
		}
	}
	return true
}

// Samples visits response samples in canonical order, then unmatched streams.
// Streams have no charges and their integer additions are order independent.
func (p *Projection) Samples(yield func(Sample) bool) {
	for _, s := range p.recent {
		if !yield(s) {
			return
		}
	}
	for _, pending := range p.pending {
		for _, s := range pending.recent {
			if !yield(s) {
				return
			}
		}
	}
}

// SeedSpend supplies the presence of old charges and the beginning of the
// observation period; the time-window samples still determine current sums.
func (p *Projection) SeedSpend(b *SpendBuilder) { p.SpendSeed().Seed(b) }

// SpendSeed is what a projection contributes to a SpendBuilder besides its
// samples: the first response or pending request, and the first charge of
// each provider and currency.
type SpendSeed struct {
	First time.Time
	Known []KnownSpend // ordered by provider and currency
}

type KnownSpend struct {
	Provider, Currency string
	First              time.Time
}

func (p *Projection) SpendSeed() SpendSeed {
	s := SpendSeed{First: earlier(p.firstResponse, p.firstPending)}
	for key, first := range p.knownSpend {
		s.Known = append(s.Known, KnownSpend{key.provider, key.currency, first})
	}
	slices.SortFunc(s.Known, func(a, b KnownSpend) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Currency, b.Currency))
	})
	return s
}

func (s SpendSeed) Seed(b *SpendBuilder) {
	b.observeTime(s.First)
	for _, known := range s.Known {
		if !known.First.After(b.now) {
			b.buckets(spendKey{known.Provider, known.Currency})
		}
	}
}

// LastSampleAt bounds the times of the samples that Samples can visit after
// any later Prune, including samples already dropped from the windows. It
// is zero if there is no sample with a time.
func (p *Projection) LastSampleAt() time.Time {
	last := p.dropped
	for s := range p.Samples {
		if s.At.After(last) {
			last = s.At
		}
	}
	return last
}

// AllowanceObservations is the evidence used by ledger forecasts, not the
// distinct subscription footer projection.
func AllowanceObservations(at time.Time, h sessionstore.HostRecord, yield func(llm.SubscriptionObservation)) {
	if a := h.Activity; h.Kind == sessionstore.HostActivity && a != nil && a.Kind == llm.ActivitySubscriptionUsage {
		for _, w := range a.Subscription {
			if w.Window != "" && validPercent(w.UsedPercent) {
				yield(llm.SubscriptionObservation{Provider: a.Provider, ObservedAt: at, SubscriptionUsage: w})
			}
		}
	}
}
