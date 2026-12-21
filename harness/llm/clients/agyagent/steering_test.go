package agyagent

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

type fakeHookCall struct {
	Tag       string   `json:"tag"`
	Messages  []string `json:"messages"`
	Terminate bool     `json:"terminate"`
}

func readHookCalls(t *testing.T, path string) []fakeHookCall {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	var calls []fakeHookCall
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var call fakeHookCall
		if err := json.Unmarshal(line, &call); err != nil {
			t.Fatalf("hook log line %q: %v", line, err)
		}
		calls = append(calls, call)
	}
	return calls
}

func TestAgySteeringHookDeliversFramedMessages(t *testing.T) {
	base := filepath.Join(t.TempDir(), "hooks")
	h := newHarness(t, "steering",
		"AGYAGENT_HOOK_LOG="+base,
		HookBinaryEnv+"=/stale/hook",
		SteeringSocketEnv+"=/stale/socket",
	)
	h.client.config.Subagents = testAgySubagents(nil, nil)
	var mu sync.Mutex
	steeringCalls := 0
	steer := func(context.Context) ([]llm.BatchInput, error) {
		mu.Lock()
		defer mu.Unlock()
		steeringCalls++
		if steeringCalls == 1 {
			return nil, nil
		}
		return []llm.BatchInput{{Text: "answer first"}, {Text: "peer notice", Peer: true}}, nil
	}
	opt := h.progressOption()
	opt.Steering = steer
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model: llm.Model{ID: "gemini-current"},
		Input: []llm.Item{agyTestUser("hello")},
	}, opt)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	calls := steeringCalls
	mu.Unlock()
	if calls != 2 {
		t.Fatalf("Steering calls = %d, want 2", calls)
	}
	if len(response.Output) != 1 || response.Output[0].Type != llm.ItemMessage {
		t.Fatalf("response Output = %+v", response.Output)
	}
	if text := response.Output[0].Data.(llm.Message).Text; text != "after hook" {
		t.Fatalf("response text = %q, want after hook", text)
	}
	if deltas := h.progressDeltas(); len(deltas) != 1 || deltas[0] != "after hook" {
		t.Fatalf("progress = %q, want only the model answer; user_message_chunk echo must stay ignored", deltas)
	}
	hooks := readHookCalls(t, base+".1")
	if len(hooks) != 2 || hooks[0].Tag != "first" || hooks[1].Tag != "second" {
		t.Fatalf("hook calls = %+v, want first and second", hooks)
	}
	if len(hooks[0].Messages) != 0 {
		t.Fatalf("first hook messages = %q, want none", hooks[0].Messages)
	}
	want := fmt.Sprintf("The user wrote while you were working: %q. Answer the user first, then continue if still appropriate.", "answer first")
	if len(hooks[1].Messages) != 2 || hooks[1].Messages[0] != want || hooks[1].Messages[1] != "peer notice" {
		t.Fatalf("second hook messages = %q, want [%q %q]", hooks[1].Messages, want, "peer notice")
	}
	record := h.launch(1)
	if record.Hook != "/usr/local/bin/unreal-agent" {
		t.Fatalf("hook env = %q, want configured binary", record.Hook)
	}
	if record.Steering == "" || record.Steering == "/stale/socket" {
		t.Fatalf("steering env = %q, want this turn's socket", record.Steering)
	}
	if record.Socket != "" || record.Session != "" {
		t.Fatalf("subagent env = socket %q session %q, want none without a Host session id", record.Socket, record.Session)
	}
	if _, err := os.Stat(record.Steering); !os.IsNotExist(err) {
		t.Fatalf("socket survived the turn: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(record.Steering)); !os.IsNotExist(err) {
		t.Fatalf("socket folder survived the turn: %v", err)
	}
}

func TestAgySteeringHookWrongConversationConsumesNothing(t *testing.T) {
	base := filepath.Join(t.TempDir(), "hooks")
	h := newHarness(t, "steering",
		"AGYAGENT_HOOK_LOG="+base,
		"AGYAGENT_HOOK_CONV=child-session",
	)
	h.client.config.Subagents = testAgySubagents(nil, nil)
	var mu sync.Mutex
	steeringCalls := 0
	steer := func(context.Context) ([]llm.BatchInput, error) {
		mu.Lock()
		steeringCalls++
		mu.Unlock()
		return []llm.BatchInput{{Text: "wrong"}}, nil
	}
	response, err := h.client.Respond(context.Background(), llm.Request{
		Input: []llm.Item{agyTestUser("hello")},
	}, llm.RequestOptions{Steering: steer})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	calls := steeringCalls
	mu.Unlock()
	if calls != 0 {
		t.Fatalf("Steering calls = %d, want 0 for another conversation", calls)
	}
	hooks := readHookCalls(t, base+".1")
	if len(hooks) != 2 {
		t.Fatalf("hook calls = %+v, want two", hooks)
	}
	for _, hook := range hooks {
		if len(hook.Messages) != 0 {
			t.Fatalf("%s hook messages = %q, want none", hook.Tag, hook.Messages)
		}
	}
	if text := response.Output[0].Data.(llm.Message).Text; text != "after hook" {
		t.Fatalf("response text = %q, want after hook", text)
	}
	record := h.launch(1)
	if record.Steering == "" {
		t.Fatal("steering env was not set")
	}
	if _, err := os.Stat(filepath.Dir(record.Steering)); !os.IsNotExist(err) {
		t.Fatalf("socket folder survived the turn: %v", err)
	}
}

func TestAgySteeringEnvOnlyWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		name      string
		subagents bool
		steering  bool
	}{
		{"steering nil", true, false},
		{"binary empty", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "basic",
				HookBinaryEnv+"=/stale/hook",
				SteeringSocketEnv+"=/stale/socket",
			)
			if tc.subagents {
				h.client.config.Subagents = testAgySubagents(nil, nil)
			}
			var mu sync.Mutex
			steeringCalls := 0
			opt := llm.RequestOptions{}
			if tc.steering {
				opt.Steering = func(context.Context) ([]llm.BatchInput, error) {
					mu.Lock()
					steeringCalls++
					mu.Unlock()
					return nil, nil
				}
			}
			if _, err := h.client.Respond(context.Background(), llm.Request{
				Input: []llm.Item{agyTestUser("hello")},
			}, opt); err != nil {
				t.Fatal(err)
			}
			record := h.launch(1)
			if record.Hook != "" || record.Steering != "" {
				t.Fatalf("launch env = hook %q steering %q, want neither (stale inherited values must be dropped)", record.Hook, record.Steering)
			}
			mu.Lock()
			calls := steeringCalls
			mu.Unlock()
			if calls != 0 {
				t.Fatalf("Steering calls = %d, want 0", calls)
			}
		})
	}
}

func TestAgySteeringHookStartFailureRunsTurnWithoutHook(t *testing.T) {
	h := newHarness(t, "steering")
	h.client.config.Subagents = testAgySubagents(nil, nil)
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", missing)
	response, err := h.client.Respond(context.Background(), llm.Request{
		Input: []llm.Item{agyTestUser("hello")},
	}, llm.RequestOptions{Steering: func(context.Context) ([]llm.BatchInput, error) { return []llm.BatchInput{{Text: "late"}}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if text := response.Output[0].Data.(llm.Message).Text; text != "after hook" {
		t.Fatalf("response text = %q, want after hook", text)
	}
	record := h.launch(1)
	if record.Hook != "" || record.Steering != "" {
		t.Fatalf("launch env = hook %q steering %q, want neither when the hook cannot start", record.Hook, record.Steering)
	}
}

func TestAgySteeringSocketRemovedAfterTurn(t *testing.T) {
	h := newHarness(t, "basic")
	h.client.config.Subagents = testAgySubagents(nil, nil)
	if _, err := h.client.Respond(context.Background(), llm.Request{
		Input: []llm.Item{agyTestUser("hello")},
	}, llm.RequestOptions{Steering: func(context.Context) ([]llm.BatchInput, error) { return nil, nil }}); err != nil {
		t.Fatal(err)
	}
	record := h.launch(1)
	if record.Steering == "" {
		t.Fatal("steering env was not set")
	}
	if _, err := os.Stat(record.Steering); !os.IsNotExist(err) {
		t.Fatalf("socket file survived: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(record.Steering)); !os.IsNotExist(err) {
		t.Fatalf("socket folder survived: %v", err)
	}
}

func TestAgySteeringErrorFailsTurn(t *testing.T) {
	base := filepath.Join(t.TempDir(), "hooks")
	h := newHarness(t, "steering", "AGYAGENT_HOOK_LOG="+base)
	h.client.config.Subagents = testAgySubagents(nil, nil)
	var mu sync.Mutex
	calls := 0
	steer := func(context.Context) ([]llm.BatchInput, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return nil, nil
		}
		return nil, errors.New("bridge unavailable")
	}
	_, err := h.client.Respond(context.Background(), llm.Request{
		Input: []llm.Item{agyTestUser("hello")},
	}, llm.RequestOptions{Steering: steer})
	var agyErr *Error
	if !errors.As(err, &agyErr) || agyErr.Code != "turn_failed" || !strings.Contains(agyErr.Message, "bridge unavailable") {
		t.Fatalf("err = %v, want turn_failed mentioning bridge unavailable", err)
	}
	hooks := readHookCalls(t, base+".1")
	if len(hooks) < 2 || len(hooks[1].Messages) != 0 {
		t.Fatalf("hook calls = %+v, want second hook answered with no messages", hooks)
	}
	record := h.launch(1)
	if _, statErr := os.Stat(filepath.Dir(record.Steering)); !os.IsNotExist(statErr) {
		t.Fatalf("socket folder survived after steering error: %v", statErr)
	}
}

func TestAgySteeringHookRejectsEndingAndWrongSession(t *testing.T) {
	calls := 0
	turn := &turn{
		ctx:       context.Background(),
		opt:       llm.RequestOptions{Steering: func(context.Context) ([]llm.BatchInput, error) { calls++; return []llm.BatchInput{{Text: "x"}}, nil }},
		sessionID: "sess-1",
	}
	if got := turn.handleSteeringHook("other"); len(got.Messages) != 0 || got.Terminate || calls != 0 {
		t.Fatalf("wrong session reply = %+v, calls = %d", got, calls)
	}
	turn.ending = true
	if got := turn.handleSteeringHook("sess-1"); len(got.Messages) != 0 || got.Terminate || calls != 0 {
		t.Fatalf("ending reply = %+v, calls = %d", got, calls)
	}
	turn.ending = false
	turn.sessionID = ""
	if got := turn.handleSteeringHook("sess-1"); len(got.Messages) != 0 || got.Terminate || calls != 0 {
		t.Fatalf("empty session reply = %+v, calls = %d", got, calls)
	}
}

func TestAgySteeringErrorRespectsDoneContext(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := &turn{ctx: canceledCtx, cancel: func() {}}
	canceled.failSteering(errors.New("boom"))
	if err := canceled.failed(); err != nil {
		t.Fatalf("canceled turn failure = %v, want nil", err)
	}

	liveCtx, liveCancel := context.WithCancel(context.Background())
	live := &turn{ctx: liveCtx, cancel: liveCancel}
	live.failSteering(errors.New("boom"))
	var agyErr *Error
	if err := live.failed(); !errors.As(err, &agyErr) || agyErr.Code != "turn_failed" {
		t.Fatalf("live turn failure = %v, want turn_failed", err)
	}

	plainCtx, plainCancel := context.WithCancel(context.Background())
	plain := &turn{ctx: plainCtx, cancel: plainCancel}
	plain.failSteering(context.Canceled)
	if err := plain.failed(); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled steering error = %v, want context.Canceled", err)
	}
}
