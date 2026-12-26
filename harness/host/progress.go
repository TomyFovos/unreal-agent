package host

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// Progress is an ephemeral snapshot. Generation is carried by View/Event;
// Epoch disambiguates multiple model calls and retries within the same turn.
type Progress struct {
	TurnID          session.TurnID
	Epoch, Attempt  uint64
	Mode, Text      string
	RunningTools    []string `json:",omitzero"`
	Done, Truncated bool
	Statistics      *llm.GenerationStatistics `json:",omitzero"`
	RetryAt         time.Time                 `json:",omitzero"`
}

// UsageRetryAt is the provider's latest reset for the active usage-limit wait.
func (p *Progress) UsageRetryAt() time.Time {
	if p != nil && p.Mode == "usage_limit_wait" {
		return p.RetryAt
	}
	return time.Time{}
}

func (s *Session) modelWaiting(ctx context.Context, until time.Time) error {
	return s.recordActivity(ctx, llm.ActivityRecord{Kind: "usage_limit_wait", StartedAt: time.Now().UTC(), RetryAt: until})
}

// A rejected retry updates the live reset while the original wait stays open.
func (s *Session) updateModelWait(until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usageWait != nil {
		s.usageWait.RetryAt = until
		s.broadcast(Event{Kind: "progress"})
	}
}

func (s *Session) requestUsageRetry() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running || s.ctx.Err() != nil || s.usageWait == nil {
		return false
	}
	select {
	case s.resumeUsageWait <- struct{}{}:
	default:
	}
	return true
}

// Keep the wait visible until the coordinator sees a response or an exit.
// Caller holds s.mu.
func (s *Session) visibleProgress() *Progress {
	if s.usageWait != nil {
		return s.usageWait
	}
	return s.progress
}

type progressAdapter struct {
	session *Session
	next    llm.Adapter
	now     func() time.Time
}

func (a *progressAdapter) RequiresFullToolBatch() bool { return llm.RequiresToolBatch(a.next) }

// Reply passes the forked call through with the Session's current
// conversation state filled in. A separately identified draft is ephemeral
// and never replaces the working turn, its statistics or tool state.
func (a *progressAdapter) Reply(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
	s := a.session
	s.mu.Lock()
	if !s.running || ctx.Err() != nil {
		s.mu.Unlock()
		return llm.ReplyResult{}, errors.ErrUnsupported
	}
	req.Options.ConversationTokens, req.Options.ConversationBindings = s.conversationStateLocked()
	s.mu.Unlock()
	if replier, ok := a.next.(llm.Replier); ok {
		if req.InputID == "" {
			return replier.Reply(ctx, req)
		}
		stream := &replyStream{session: s, inputID: req.InputID}
		req.Progress = func(p llm.Progress) { stream.update(ctx, p) }
		result, err := replier.Reply(ctx, req)
		// Keep a completed answer on screen until its record takes over.
		// A failure, retry or a different classification must leave no draft.
		if err != nil || ctx.Err() != nil || replyBody(result.Text) == "" {
			stream.clear()
		}
		return result, err
	}
	return llm.ReplyResult{}, errors.ErrUnsupported
}

// ModelBusy reports whether a model call of this Session is in flight, and
// a channel that closes when that changes.
func (s *Session) ModelBusy() (bool, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.respondingChanged == nil {
		s.respondingChanged = make(chan struct{})
	}
	return s.responding > 0, s.respondingChanged
}

// respondingLocked records a model call starting or ending.
func (s *Session) respondingLocked(delta int) {
	s.responding += delta
	if s.respondingChanged != nil {
		close(s.respondingChanged)
	}
	s.respondingChanged = make(chan struct{})
}

func (s *Session) withProgress(next llm.Adapter) llm.Adapter {
	return &progressAdapter{session: s, next: next}
}
func (s *Session) currentTurn() session.TurnID {
	return s.historyState.TurnID
}
func (a *progressAdapter) Respond(ctx context.Context, r llm.Request, o llm.RequestOptions) (llm.Response, error) {
	s := a.session
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return llm.Response{}, err
	}
	if !s.running {
		s.mu.Unlock()
		return llm.Response{}, ErrStopped
	}
	s.progressEpoch++
	epoch := s.progressEpoch
	turn := s.currentTurn()
	origin := turn
	s.respondingLocked(1)
	defer func() { s.mu.Lock(); s.respondingLocked(-1); s.mu.Unlock() }()
	s.progress = &Progress{TurnID: turn, Epoch: epoch, Mode: "completed_response"}
	o.ConversationTokens, o.ConversationBindings = s.conversationStateLocked()
	s.broadcast(Event{Kind: "progress"})
	s.mu.Unlock()
	o.RecordConversation = s.recordConversation
	o.RecordConversationBinding = s.recordConversationBinding
	o.RecordActivity = s.recordActivity
	if s.background != nil {
		o.StartBackground = s.background.start
	}
	lastBroadcast := time.Time{}
	now := a.now
	if now == nil {
		now = time.Now
	}
	started := now()
	statistics := func(response llm.Response) *llm.GenerationStatistics {
		if response.Generation != nil && response.Generation.Valid() {
			copy := *response.Generation
			copy.Model = r.Model.ID
			return &copy
		}
		stats := &llm.GenerationStatistics{Model: r.Model.ID, Tokens: llm.ReportedTokens(response.Usage), DurationMicros: now().Sub(started).Microseconds(), Source: "client_clock"}
		if g := response.Generation; g != nil && g.ContextWindow > 0 {
			// No stream timing was available, but the model reported its window.
			stats.ContextWindow = g.ContextWindow
		}
		if !stats.Valid() {
			return nil // zero/unmeasurable duration is unknown, not invented timing
		}
		return stats
	}
	// Append only under s.mu. String publishes an immutable prefix immediately,
	// and Reset drops the buffer so earlier snapshots survive retries and turns.
	var draft strings.Builder
	pendingUTF8 := ""        // an incomplete rune belongs to the next delta, not to invalid text
	done := false            // accessed only with s.mu
	waitingForTools := false // freeze statistics throughout approval/execution waits
	// Tools and steering can both commit a continuation within one invocation.
	// Its progress follows that new canonical turn. Caller holds s.mu.
	resumeProgress := func() {
		if !done && ctx.Err() == nil && s.running && s.progressEpoch == epoch {
			if next := s.currentTurn(); s.turnContinuation == origin && next != "" && next != turn {
				s.progressEpoch++
				epoch, turn = s.progressEpoch, next
				draft.Reset()
				pendingUTF8 = ""
				s.progress = &Progress{TurnID: turn, Epoch: epoch, Mode: "completed_response"}
				s.broadcast(Event{Kind: "progress"})
			}
		}
	}
	prior := o.Progress
	steeringDelivered := func(inputs []llm.BatchInput, err error) {
		if err == nil && len(inputs) > 0 {
			s.mu.Lock()
			resumeProgress()
			s.mu.Unlock()
		}
	}
	if steering := o.Steering; steering != nil {
		o.Steering = func(callCtx context.Context) ([]llm.BatchInput, error) {
			inputs, err := steering(callCtx)
			steeringDelivered(inputs, err)
			return inputs, err
		}
	}
	if afterBatch := o.AfterToolBatch; afterBatch != nil {
		o.AfterToolBatch = func(callCtx context.Context, inputTokens int64) (llm.ToolBatchContinuation, error) {
			batch, err := afterBatch(callCtx, inputTokens)
			steeringDelivered(batch.Inputs, err)
			return batch, err
		}
	}
	if tools := o.Tools; tools != nil {
		o.Tools = func(callCtx context.Context, public llm.Response) ([]llm.ToolOutcome, error) {
			s.mu.Lock()
			waitingForTools = true
			public.Generation = statistics(public)
			if !done && s.progress != nil && s.progress.Epoch == epoch {
				s.progress.Statistics = public.Generation
				s.progress.Done = true
				s.broadcast(Event{Kind: "progress"})
			}
			s.mu.Unlock()
			outcomes, err := tools(callCtx, public)
			s.mu.Lock()
			waitingForTools = false
			started = now() // approval/Operation/receipt wait is never TPS time
			s.mu.Unlock()
			if err != nil {
				return outcomes, err
			}
			s.mu.Lock()
			resumeProgress()
			s.mu.Unlock()
			return outcomes, nil
		}
	}
	o.Progress = func(p llm.Progress) {
		s.mu.Lock()
		if !done && !waitingForTools && ctx.Err() == nil && s.running && s.currentTurn() == turn && s.progress != nil && s.progress.Epoch == epoch {
			current := s.progress
			if p.Attempt >= current.Attempt {
				modelPhase := current.modelPhase()
				if p.Reset || p.Attempt > current.Attempt {
					draft.Reset()
					current.Text = ""
					pendingUTF8 = ""
					current.Truncated = false
					current.Statistics = nil
					started = now()
				}
				phaseChanged := current.Mode != p.Phase && (current.Mode == "compacting" || current.Mode == llm.PhaseRunningTools || p.Phase != "")
				current.Mode = "streaming"
				if p.Phase != "" {
					current.Mode = p.Phase
				}
				runningChanged := !slices.Equal(current.RunningTools, p.RunningTools)
				current.RunningTools = slices.Clone(p.RunningTools)
				current.Attempt = p.Attempt
				if p.Tokens != nil {
					tokens := p.Tokens.Safe()
					if current.Statistics != nil {
						old := current.Statistics.Tokens
						if !tokens.InputKnown {
							tokens.Input, tokens.InputKnown = old.Input, old.InputKnown
						}
						if !tokens.OutputKnown {
							tokens.Output, tokens.OutputKnown = old.Output, old.OutputKnown
						}
					}
					current.Statistics = &llm.GenerationStatistics{Model: r.Model.ID, Tokens: tokens, DurationMicros: now().Sub(started).Microseconds(), Source: "client_clock"}
				}
				pendingUTF8 += p.Delta
				end := 0
				for end < len(pendingUTF8) && utf8.FullRuneInString(pendingUTF8[end:]) {
					_, size := utf8.DecodeRuneInString(pendingUTF8[end:])
					end += size
				}
				draft.WriteString(strings.ToValidUTF8(pendingUTF8[:end], ""))
				current.Text = draft.String()
				pendingUTF8 = pendingUTF8[end:]
				if p.Reset || phaseChanged || runningChanged || current.modelPhase() != modelPhase || lastBroadcast.IsZero() || now().Sub(lastBroadcast) >= 30*time.Millisecond {
					s.broadcast(Event{Kind: "progress"})
					lastBroadcast = now()
				}
			}
		}
		s.mu.Unlock()
		if prior != nil {
			prior(p)
		}
	}
	response, err := a.next.Respond(ctx, r, o)
	s.mu.Lock()
	done = true
	if err == nil && response.Failure == nil && response.Stop != llm.StopWindowBoundary {
		response.Generation = statistics(response)
	}
	if s.progress != nil && s.progress.Epoch == epoch {
		s.progress.Done = true
		if response.Generation != nil {
			s.progress.Statistics = response.Generation
		}
		s.broadcast(Event{Kind: "progress"})
	}
	s.mu.Unlock()
	return response, err
}
