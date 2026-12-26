package host

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func progressSession() *Session {
	s := &Session{running: true, Generation: "g", subscribers: map[uint64]chan Event{}}
	rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemTurn, Data: session.Turn{ID: "turn1"}})
	return s
}

// These in-memory fixtures can omit fields required by the wire format.
func rememberProgressItem(s *Session, item sessionstore.Item) {
	item.Sequence = s.lastItem + 1
	s.rememberOwnedItem(item, false)
}

func TestModelProgressNotifiesOnFirstDeltaAndCompletion(t *testing.T) {
	s := progressSession()
	check := func(want ModelPhase, prev <-chan struct{}) <-chan struct{} {
		t.Helper()
		select {
		case <-prev:
		default:
			t.Fatalf("no notification for phase %q", want)
		}
		info, changed := s.WatchModelProgress()
		if info.Phase != want {
			t.Fatalf("phase = %q, want %q", info.Phase, want)
		}
		return changed
	}
	_, changed := s.WatchModelProgress()
	a := &progressAdapter{session: s, now: func() time.Time { return time.Unix(1, 0) },
		next: modelFunc(func(_ context.Context, _ llm.Request, o llm.RequestOptions) (llm.Response, error) {
			changed = check(ModelRequesting, changed)
			o.Progress(llm.Progress{Attempt: 1, Reset: true})
			o.Progress(llm.Progress{Attempt: 1, Delta: "first text"})
			changed = check(ModelStreaming, changed)
			return llm.Response{}, nil
		})}
	if _, err := a.Respond(t.Context(), llm.Request{}, llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}
	check("", changed)
}

func TestProgressBoundResetLateAndFallback(t *testing.T) {
	s := progressSession()
	var late func(llm.Progress)
	a := s.withProgress(modelFunc(func(ctx context.Context, r llm.Request, o llm.RequestOptions) (llm.Response, error) {
		late = o.Progress
		o.Progress(llm.Progress{Attempt: 1, Delta: strings.Repeat("猫", 30000)})
		v, _ := s.Inspect(0, 1)
		if v.Progress == nil || v.Progress.Text != strings.Repeat("猫", 30000) || v.Progress.Truncated {
			t.Fatal("unbounded progress")
		}
		o.Progress(llm.Progress{Attempt: 2, Reset: true})
		o.Progress(llm.Progress{Attempt: 1, Delta: "stale attempt"})
		o.Progress(llm.Progress{Attempt: 2, Delta: "current"})
		return llm.Response{}, nil
	}))
	if _, err := a.Respond(t.Context(), llm.Request{}, llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}
	late(llm.Progress{Attempt: 3, Delta: "late"})
	v, _ := s.Inspect(0, 1)
	if v.Progress.Text != "current" || !v.Progress.Done {
		t.Fatalf("late progress: %+v", v.Progress)
	}
	s.mu.Lock()
	rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemTurn, Data: session.Turn{ID: "turn2"}})
	s.mu.Unlock()
	fallback := s.withProgress(modelFunc(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		late(llm.Progress{Attempt: 99, Delta: "old turn"})
		return llm.Response{}, nil
	}))
	fallback.Respond(t.Context(), llm.Request{}, llm.RequestOptions{})
	v, _ = s.Inspect(0, 1)
	if v.Progress.Mode != "completed_response" || v.Progress.Text != "" || v.Progress.TurnID != "turn2" {
		t.Fatalf("fallback: %+v", v.Progress)
	}
	s.mu.Lock()
	rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{TurnID: "turn2"}})
	s.mu.Unlock()
	v, _ = s.Inspect(0, 1)
	if v.Progress != nil {
		t.Fatal("completed response did not replace temporary progress")
	}
}
func TestProgressCanceledAndSlowSubscriber(t *testing.T) {
	s := progressSession()
	sub, err := s.Subscribe(0, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	ctx, cancel := context.WithCancel(t.Context())
	a := s.withProgress(modelFunc(func(_ context.Context, _ llm.Request, o llm.RequestOptions) (llm.Response, error) {
		o.Progress(llm.Progress{Attempt: 1, Delta: "before"})
		cancel()
		for range 10000 {
			o.Progress(llm.Progress{Attempt: 1, Delta: "after"})
		}
		return llm.Response{}, ctx.Err()
	}))
	a.Respond(ctx, llm.Request{}, llm.RequestOptions{})
	v, _ := s.Inspect(0, 1)
	if v.Progress.Text != "before" {
		t.Fatal("canceled deltas visible")
	}
	if e := <-sub.Events; e.Kind != "gap" {
		t.Fatalf("slow subscriber: %s", e.Kind)
	}
}

func TestCanceledOldInvocationCannotReplaceNewProgress(t *testing.T) {
	s := progressSession()
	s.progressEpoch = 2
	s.progress = &Progress{TurnID: "turn2", Epoch: 2, Text: "new"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	called := false
	old := s.withProgress(modelFunc(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		called = true
		return llm.Response{}, nil
	}))
	if _, err := old.Respond(ctx, llm.Request{}, llm.RequestOptions{}); err == nil || called {
		t.Fatal("canceled invocation ran")
	}
	v, _ := s.Inspect(0, 1)
	if v.Progress.Text != "new" || v.Progress.Epoch != 2 {
		t.Fatal("late scheduling overwrote current progress")
	}
}

func TestProgressToolContinuationGetsItsOwnEphemeralEpoch(t *testing.T) {
	s := progressSession()
	a := s.withProgress(modelFunc(func(ctx context.Context, _ llm.Request, o llm.RequestOptions) (llm.Response, error) {
		o.Progress(llm.Progress{Attempt: 1, Delta: "old draft"})
		first, _ := s.Inspect(0, 1)
		if _, err := o.Tools(ctx, llm.Response{}); err != nil {
			t.Fatal(err)
		}
		o.Progress(llm.Progress{Attempt: 1, Delta: "new draft"})
		v, _ := s.Inspect(0, 10)
		if v.Progress == nil || v.Progress.TurnID != "turn2" || v.Progress.Epoch <= first.Progress.Epoch || v.Progress.Text != "new draft" {
			t.Fatal("continuation dropped streaming or retained a canonicalized draft", v.Progress)
		}
		return llm.Response{}, nil
	}))
	_, err := a.Respond(t.Context(), llm.Request{}, llm.RequestOptions{Tools: func(context.Context, llm.Response) ([]llm.ToolOutcome, error) {
		s.mu.Lock()
		rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{TurnID: "turn1"}})
		rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemTurn, Data: session.Turn{ID: "turn2", PreviousTurnID: "turn1", ToolContinuation: "turn1"}})
		s.mu.Unlock()
		return nil, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestProgressSteeringContinuationKeepsStreaming(t *testing.T) {
	s := progressSession()
	a := s.withProgress(modelFunc(func(ctx context.Context, _ llm.Request, o llm.RequestOptions) (llm.Response, error) {
		o.Progress(llm.Progress{Attempt: 1, Delta: "before steering"})
		before, _ := s.Inspect(0, 10)
		if inputs, err := o.Steering(ctx); err != nil || len(inputs) != 1 {
			t.Fatal("steering callback", inputs, err)
		}
		o.Progress(llm.Progress{Attempt: 1, Delta: "answering the user"})
		after, _ := s.Inspect(0, 10)
		if after.Progress == nil || after.Progress.TurnID != "steered" || after.Progress.Epoch <= before.Progress.Epoch || after.Progress.Text != "answering the user" {
			t.Fatal("steering lost streaming", after.Progress)
		}
		return llm.Response{}, nil
	}))
	_, err := a.Respond(t.Context(), llm.Request{}, llm.RequestOptions{Steering: func(context.Context) ([]llm.BatchInput, error) {
		s.mu.Lock()
		rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemTurn, Data: session.Turn{ID: "steered", PreviousTurnID: "turn1", ToolContinuation: "turn1"}})
		s.mu.Unlock()
		return []llm.BatchInput{{Text: "answer me"}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPublishedProgressSurvivesAppendAndRetry(t *testing.T) {
	s := progressSession()
	a := s.withProgress(modelFunc(func(_ context.Context, _ llm.Request, o llm.RequestOptions) (llm.Response, error) {
		o.Progress(llm.Progress{Attempt: 1, Delta: "first"})
		first, _ := s.Inspect(0, 1)
		o.Progress(llm.Progress{Attempt: 1, Delta: "-second"})
		both, _ := s.Inspect(0, 1)
		o.Progress(llm.Progress{Attempt: 1, Reset: true, Delta: "reset"})
		reset, _ := s.Inspect(0, 1)
		o.Progress(llm.Progress{Attempt: 2, Delta: "next"})
		o.Progress(llm.Progress{Attempt: 1, Delta: "stale"})
		last, _ := s.Inspect(0, 1)
		if first.Progress.Text != "first" || both.Progress.Text != "first-second" || reset.Progress.Text != "reset" || last.Progress.Text != "next" {
			t.Fatalf("published drafts changed: %q %q %q %q", first.Progress.Text, both.Progress.Text, reset.Progress.Text, last.Progress.Text)
		}
		return llm.Response{}, nil
	}))
	if _, err := a.Respond(t.Context(), llm.Request{}, llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestProgressPreservesUTF8AcrossEveryByteBoundary(t *testing.T) {
	const text = "こんにちは。猫👩🏽‍💻é"
	s := progressSession()
	a := s.withProgress(modelFunc(func(_ context.Context, _ llm.Request, o llm.RequestOptions) (llm.Response, error) {
		for i := range len(text) {
			o.Progress(llm.Progress{Attempt: 1, Delta: text[i : i+1]})
			v, _ := s.Inspect(0, 1)
			if !utf8.ValidString(v.Progress.Text) || !strings.HasPrefix(text, v.Progress.Text) {
				t.Fatalf("split byte %d: %q", i, v.Progress.Text)
			}
		}
		v, _ := s.Inspect(0, 1)
		if v.Progress.Text != text {
			t.Fatalf("lost UTF-8: %q", v.Progress.Text)
		}
		o.Progress(llm.Progress{Attempt: 1, Delta: "\xe3"})
		o.Progress(llm.Progress{Attempt: 2, Reset: true, Delta: "再試行"})
		v, _ = s.Inspect(0, 1)
		if v.Progress.Text != "再試行" {
			t.Fatal("retry retained incomplete UTF-8", v.Progress.Text)
		}
		return llm.Response{}, nil
	}))
	if _, err := a.Respond(t.Context(), llm.Request{}, llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestProgressPreservesReportedWindowWithClockFallback(t *testing.T) {
	now := time.Unix(10, 0)
	adapter := &progressAdapter{session: progressSession(), now: func() time.Time { now = now.Add(time.Second); return now },
		next: modelFunc(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
			return llm.Response{Model: "resolved", Generation: &llm.GenerationStatistics{Model: "resolved", ContextWindow: 500000}, Usage: llm.Usage{InputTokens: 315, OutputTokens: 10}}, nil
		})}
	r, err := adapter.Respond(t.Context(), llm.Request{Model: llm.Model{ID: "alias"}}, llm.RequestOptions{})
	if err != nil || r.Generation == nil || r.Generation.Model != "alias" || r.Generation.ContextWindow != 500000 || !r.Generation.Valid() {
		t.Fatalf("fallback: %+v, %v", r.Generation, err)
	}
}
