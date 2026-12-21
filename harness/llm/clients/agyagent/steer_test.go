package agyagent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func agyTestRequest(text string) llm.Request {
	return llm.Request{Input: []llm.Item{agyTestUser(text)}}
}

func startRespond(ctx context.Context, h *harness, opt llm.RequestOptions) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := h.client.Respond(ctx, agyTestRequest("hello"), opt)
		done <- err
	}()
	return done
}

func waitRespond(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatalf("%s did not return", what)
		return nil
	}
}

func TestRespondBeginsToolsBeforeStartingAgy(t *testing.T) {
	h := newHarness(t, "basic")
	var waiting []bool
	opt := llm.RequestOptions{BeginTools: func(_ context.Context, flag bool) error {
		waiting = append(waiting, flag)
		if got := h.launches(); got != 0 {
			t.Errorf("BeginTools ran after %d agy launch(es)", got)
		}
		return nil
	}}
	if _, err := h.client.Respond(context.Background(), agyTestRequest("hello"), opt); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(waiting, []bool{false}) {
		t.Fatalf("BeginTools waiting flags = %v, want [false]", waiting)
	}
	if got := h.launches(); got != 1 {
		t.Fatalf("launches = %d, want 1", got)
	}
}

func TestRespondBeginToolsErrorStartsNoProcess(t *testing.T) {
	h := newHarness(t, "basic")
	sentinel := errors.New("inactive tool rendezvous")
	opt := llm.RequestOptions{BeginTools: func(context.Context, bool) error { return sentinel }}
	_, err := h.client.Respond(context.Background(), agyTestRequest("hello"), opt)
	if err != sentinel {
		t.Fatalf("err = %v, want the BeginTools error as is", err)
	}
	if got := h.launches(); got != 0 {
		t.Fatalf("launches = %d, want no agy process", got)
	}
}

func TestRespondSerializesSameSessionProcesses(t *testing.T) {
	h := newHarness(t, "hold")
	opt := llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1"}}
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := startRespond(ctx1, h, opt)
	pid1 := h.waitPID(1)

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := startRespond(ctx2, h, opt)
	select {
	case err := <-done2:
		t.Fatalf("second Respond returned while the first still ran: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if got := h.launches(); got != 1 {
		t.Fatalf("launches = %d while the first process runs, want 1", got)
	}

	cancel1()
	if err := waitRespond(t, done1, "first Respond"); !errors.Is(err, context.Canceled) {
		t.Fatalf("first err = %v, want context.Canceled", err)
	}
	waitGone(t, pid1, "first agy process")

	pid2 := h.waitPID(2)
	if pid2 == pid1 {
		t.Fatalf("second launch reused pid %d", pid2)
	}
	cancel2()
	if err := waitRespond(t, done2, "second Respond"); !errors.Is(err, context.Canceled) {
		t.Fatalf("second err = %v, want context.Canceled", err)
	}
	waitGone(t, pid2, "second agy process")
}

func TestRespondDoesNotSerializeDifferentSessions(t *testing.T) {
	h := newHarness(t, "hold")
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := startRespond(ctx1, h, llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-a"}})
	pid1 := h.waitPID(1)

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := startRespond(ctx2, h, llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-b"}})
	pid2 := h.waitPID(2)
	if pid1 == pid2 {
		t.Fatalf("both sessions share pid %d", pid1)
	}

	cancel1()
	cancel2()
	if err := waitRespond(t, done1, "first Respond"); !errors.Is(err, context.Canceled) {
		t.Fatalf("first err = %v, want context.Canceled", err)
	}
	if err := waitRespond(t, done2, "second Respond"); !errors.Is(err, context.Canceled) {
		t.Fatalf("second err = %v, want context.Canceled", err)
	}
	waitGone(t, pid1, "first agy process")
	waitGone(t, pid2, "second agy process")
}

func TestRespondLockWaitStopsOnCanceledContext(t *testing.T) {
	h := newHarness(t, "hold")
	opt := llm.RequestOptions{Identity: llm.RequestIdentity{SessionID: "session-1"}}
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := startRespond(ctx1, h, opt)
	pid1 := h.waitPID(1)

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := startRespond(ctx2, h, opt)
	time.Sleep(100 * time.Millisecond)
	cancel2()
	if err := waitRespond(t, done2, "canceled lock waiter"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := h.launches(); got != 1 {
		t.Fatalf("launches = %d after the lock waiter was canceled, want 1", got)
	}

	cancel1()
	if err := waitRespond(t, done1, "first Respond"); !errors.Is(err, context.Canceled) {
		t.Fatalf("first err = %v, want context.Canceled", err)
	}
	waitGone(t, pid1, "first agy process")
}

func TestSubagentWaitBeginsToolsAroundCall(t *testing.T) {
	h := newHarness(t, "wait")
	var mu sync.Mutex
	var events []string
	opt := h.progressOption()
	opt.Tools = func(ctx context.Context, response llm.Response) ([]llm.ToolOutcome, error) {
		var id string
		for _, item := range response.Output {
			if call, ok := item.Data.(llm.ToolCall); ok {
				id = call.CallID
			}
		}
		mu.Lock()
		events = append(events, "tools:"+id)
		mu.Unlock()
		return h.tools(ctx, response)
	}
	opt.BeginTools = func(_ context.Context, waiting bool) error {
		mu.Lock()
		events = append(events, fmt.Sprintf("begin:%t", waiting))
		mu.Unlock()
		return nil
	}
	if _, err := h.client.Respond(context.Background(), agyTestRequest("do it"), opt); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := slices.Clone(events)
	mu.Unlock()
	want := []string{"begin:false", "tools:tc-plain", "begin:true", "tools:tc-wait", "begin:false"}
	if !slices.Equal(got, want) {
		t.Fatalf("rendezvous events = %v, want %v", got, want)
	}
}

func TestOrdinaryCommandDoesNotBeginChildWait(t *testing.T) {
	h := newHarness(t, "tools")
	var mu sync.Mutex
	var waiting []bool
	opt := h.progressOption()
	opt.Tools = h.tools
	opt.BeginTools = func(_ context.Context, flag bool) error {
		mu.Lock()
		waiting = append(waiting, flag)
		mu.Unlock()
		return nil
	}
	if _, err := h.client.Respond(context.Background(), agyTestRequest("do it"), opt); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := slices.Clone(waiting)
	mu.Unlock()
	if !slices.Equal(got, []bool{false}) {
		t.Fatalf("BeginTools waiting flags = %v, want the initial [false] only", got)
	}
}

func TestSubagentWaitCanceledEndsTurnCanceled(t *testing.T) {
	h := newHarness(t, "wait")
	opt := llm.RequestOptions{BeginTools: func(_ context.Context, waiting bool) error {
		if waiting {
			return context.Canceled
		}
		return nil
	}}
	_, err := h.client.Respond(context.Background(), agyTestRequest("do it"), opt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	var agyErr *Error
	if errors.As(err, &agyErr) {
		t.Fatalf("err = %v, want a canceled turn, not %s", err, agyErr.Code)
	}
	waitGone(t, h.waitPID(1), "agy process")
}

func TestSubagentWaitBeginErrorFailsTurn(t *testing.T) {
	h := newHarness(t, "wait")
	opt := llm.RequestOptions{BeginTools: func(_ context.Context, waiting bool) error {
		if waiting {
			return errors.New("inactive tool rendezvous")
		}
		return nil
	}}
	_, err := h.client.Respond(context.Background(), agyTestRequest("do it"), opt)
	var agyErr *Error
	if !errors.As(err, &agyErr) || agyErr.Code != "turn_failed" || !strings.Contains(agyErr.Message, "inactive tool rendezvous") {
		t.Fatalf("err = %v, want turn_failed carrying the rendezvous error", err)
	}
	waitGone(t, h.waitPID(1), "agy process")
}

func TestSubagentWaitPattern(t *testing.T) {
	for _, command := range []string{
		"unreal-agent subagent wait child-1",
		"/usr/local/bin/unreal-agent subagent wait --timeout 30s child-1",
		"unreal-agent subagent 'wait' child-1",
	} {
		if !subagentWait(command) {
			t.Errorf("subagentWait(%q) = false, want true", command)
		}
	}
	for _, command := range []string{
		"unreal-agent subagent start --template lead",
		"unreal-agent subagent waitlist",
		"echo wait",
	} {
		if subagentWait(command) {
			t.Errorf("subagentWait(%q) = true, want false", command)
		}
	}
}
