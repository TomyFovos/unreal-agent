// Package usage projects measured calls, tokens and charges from Session
// records. It does not estimate prices or drive execution policy.
package usage

import (
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/opencodego"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

type Sample struct {
	At                                                        time.Time
	Provider, Model                                           string
	Calls                                                     int
	Input, Uncached, CacheRead, CacheWrite, Output, Reasoning *int64
	Charge                                                    *llm.Charge
}

// Session resolves usage identities and matches Claude requests to responses.
// It keeps IDs for replay/deduplication, not finalized usage samples.
type Session struct {
	Selection   *sessionstore.RuntimeSelection
	Latest      llm.SubscriptionObservations
	turns       map[session.TurnID]session.TurnID
	seenStreams map[string]struct{}
	seenReplies map[inbox.ID]struct{}
}

func (s *Session) Turn(t session.Turn) {
	if t.ToolContinuation == "" {
		delete(s.turns, t.ID)
		return
	}
	invocation := s.invocation(t.ToolContinuation)
	if invocation == t.ID {
		delete(s.turns, t.ID)
		return
	}
	if s.turns == nil {
		s.turns = make(map[session.TurnID]session.TurnID)
	}
	s.turns[t.ID] = invocation
}

func (s *Session) invocation(turn session.TurnID) session.TurnID {
	if id := s.turns[turn]; id != "" {
		return id
	}
	return turn
}

// Host returns a request only for a distinct top-level Claude message_start.
func (s *Session) Host(at time.Time, h sessionstore.HostRecord) (session.TurnID, Sample, bool) {
	switch h.Kind {
	case "configuration":
		s.Selection = sessionstore.SelectionFromConfiguration(h.Configuration)
	case sessionstore.HostRuntimeApplied:
		s.Selection = h.Selection
	case sessionstore.HostActivity:
		if h.Activity != nil {
			return s.activity(at, *h.Activity)
		}
	}
	return "", Sample{}, false
}

func (s *Session) activity(at time.Time, a llm.ActivityRecord) (session.TurnID, Sample, bool) {
	s.Latest.Observe(a, at)
	turn, ok := claudeagent.StreamCall(a)
	if !ok {
		return "", Sample{}, false
	}
	if _, seen := s.seenStreams[a.ID]; seen {
		return "", Sample{}, false
	}
	if s.seenStreams == nil {
		s.seenStreams = make(map[string]struct{})
	}
	s.seenStreams[a.ID] = struct{}{}
	provider, model := s.identity(a.Provider, a.Model)
	call := Sample{At: at, Provider: provider, Model: model, Calls: 1}
	if !a.StartedAt.IsZero() {
		call.At = a.StartedAt
	}
	if u := a.RequestUsage; u != nil {
		call.Input, call.CacheRead, call.CacheWrite, call.Uncached = u.Input, u.Read, u.Write, u.Uncached
	}
	return s.invocation(turn), call, true
}

func (s *Session) identity(provider, model string) (string, string) {
	if s.Selection != nil {
		if provider == "" {
			provider = s.Selection.Provider
		}
		if model == "" {
			model = s.Selection.Model
		}
	}
	return provider, model
}

// ClaudeSuccessAt is the current canonical success mark. Observing an
// older successful response does not move the mark or alter a window.
func (s *Session) ClaudeSuccessAt() time.Time {
	for _, o := range s.Latest {
		if o.Provider == claudeagent.ProviderID && o.Window == "" {
			return o.ObservedAt
		}
	}
	return time.Time{}
}

func (s *Session) Response(at time.Time, record sessionstore.ModelResponse) (session.TurnID, Sample, bool) {
	record.ObserveSubscriptionSuccess(&s.Latest, s.Selection, at)
	r := record.Response
	u := r.Usage
	if u.Charge == nil {
		u.Charge = opencodego.ReportedCharge(u.Raw)
	}
	tokens := llm.ReportedTokens(u)
	if r.ID == "" && r.Provider == "" && r.Model == "" && u.Charge == nil &&
		!tokens.InputKnown && !tokens.OutputKnown {
		return "", Sample{}, false // synthetic receipt or an error without evidence of a response
	}
	provider := r.Provider
	if provider == "" {
		provider = u.Provider
	}
	if provider == "" && u.Charge != nil && r.Usage.Charge == nil {
		provider = opencodego.ProviderID
	}
	provider, model := s.identity(provider, r.Model)
	return s.invocation(record.TurnID), measuredSample(at, provider, model, u, tokens), true
}

// Reply is a separate completed inference. It cannot settle an outstanding
// Claude stream or change the working model's subscription observations.
// An earlier reply without a recorded connection stays unattributed.
func (s *Session) Reply(at time.Time, r *sessionstore.Reply) (Sample, bool) {
	if r == nil || r.Usage == nil || r.InputID == "" {
		return Sample{}, false
	}
	if _, duplicate := s.seenReplies[r.InputID]; duplicate {
		return Sample{}, false
	}
	if s.seenReplies == nil {
		s.seenReplies = make(map[inbox.ID]struct{})
	}
	s.seenReplies[r.InputID] = struct{}{}
	u := *r.Usage
	return measuredSample(at, u.Provider, r.Model, u, llm.ReportedTokens(u)), true
}

func measuredSample(at time.Time, provider, model string, u llm.Usage, tokens llm.TokenCounts) Sample {
	call := Sample{At: at, Provider: provider, Model: model, Calls: 1, Charge: u.Charge}
	known := func(value int64, field llm.UsageField) *int64 {
		if value < 0 || slices.Contains(u.Unknown, field) {
			return nil
		}
		if !tokens.InputKnown && !tokens.OutputKnown && value == 0 {
			return nil
		}
		return new(value)
	}
	call.Input = known(u.InputTokens, llm.UsageInput)
	call.CacheRead = known(u.CachedInputTokens, llm.UsageCachedInput)
	call.CacheWrite = known(u.CacheWriteInputTokens, llm.UsageCacheWriteInput)
	if call.Input != nil && call.CacheRead != nil && call.CacheWrite != nil &&
		*call.Input >= *call.CacheRead && *call.Input-*call.CacheRead >= *call.CacheWrite {
		call.Uncached = new(*call.Input - *call.CacheRead - *call.CacheWrite)
	}
	call.Output = known(u.OutputTokens, llm.UsageOutput)
	call.Reasoning = known(u.ReasoningTokens, llm.UsageReasoning)
	return call
}
