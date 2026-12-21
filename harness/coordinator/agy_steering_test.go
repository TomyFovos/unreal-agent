package coordinator

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

type coordinatorHookCall struct {
	Tag      string   `json:"tag"`
	Messages []string `json:"messages"`
}

func waitCoordinatorFile(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			return data
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readCoordinatorHookCalls(t *testing.T, path string) []coordinatorHookCall {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var calls []coordinatorHookCall
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var call coordinatorHookCall
		if err := json.Unmarshal(line, &call); err != nil {
			t.Fatalf("hook log line %q: %v", line, err)
		}
		calls = append(calls, call)
	}
	return calls
}

func responseText(response sessionstore.ModelResponse) string {
	var text strings.Builder
	for _, item := range response.Response.Output {
		if item.Type == llm.ItemMessage {
			text.WriteString(item.Data.(llm.Message).Text)
		}
	}
	return text.String()
}

func TestCoordinatorAgySteersWithinSameTurnThroughHook(t *testing.T) {
	adapter := newRecordingAgyAdapter(t, "hook_steer")
	inputs, store, done := newCoordinatorAgyRun(t, adapter)
	steeredQueued := make(chan struct{}, 1)
	store.onAppendInput = func(input inbox.Input) {
		if input.ID == "steer" {
			select {
			case steeredQueued <- struct{}{}:
			default:
			}
		}
	}
	responses := make(chan sessionstore.ModelResponse, 4)
	store.onAppendModelResponse = func(response sessionstore.ModelResponse) {
		responses <- response
	}

	submitTestInput(t, inputs, externalEvent(t, 0, "task", "first task"))
	waitCoordinatorFile(t, adapter.ready)
	submitTestInput(t, inputs, externalEvent(t, 1, "steer", "answer first"))
	select {
	case <-steeredQueued:
	case <-time.After(15 * time.Second):
		t.Fatal("coordinator did not queue the steering input")
	}
	if err := os.WriteFile(adapter.release, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	var first sessionstore.ModelResponse
	select {
	case first = <-responses:
	case <-time.After(15 * time.Second):
		t.Fatal("first turn did not finish through the hook")
	}
	calls := adapter.snapshot()
	if len(calls) != 1 || calls[0].err != nil {
		t.Fatalf("first turn model calls = %d, err = %v; want one successful turn", len(calls), calls[0].err)
	}
	hooks := readCoordinatorHookCalls(t, adapter.hookLog+".1")
	if got := responseText(first); got != "steered answer" {
		t.Fatalf("stored response = %q, want only steered answer; hooks = %+v", got, hooks)
	}
	if strings.Contains(responseText(first), "The user wrote while you were working") {
		t.Fatalf("user_message_chunk echo leaked into the response: %q", responseText(first))
	}
	if len(hooks) != 2 || hooks[0].Tag != "first" || hooks[1].Tag != "second" {
		t.Fatalf("hook calls = %+v, want first and second", hooks)
	}
	if len(hooks[0].Messages) != 0 {
		t.Fatalf("first hook messages = %q, want none", hooks[0].Messages)
	}
	want := fmt.Sprintf("The user wrote while you were working: %q. Answer the user first, then continue if still appropriate.", "answer first")
	if len(hooks[1].Messages) != 1 || hooks[1].Messages[0] != want {
		t.Fatalf("second hook messages = %q, want [%q]", hooks[1].Messages, want)
	}
	prompt1 := string(waitCoordinatorFile(t, adapter.prompts+".1"))
	if !strings.Contains(prompt1, "first task") {
		t.Fatalf("first prompt = %q, want first task", prompt1)
	}

	submitTestInput(t, inputs, externalEvent(t, 2, "follow", "follow up"))
	select {
	case <-responses:
	case <-time.After(15 * time.Second):
		t.Fatal("follow-up turn did not finish")
	}
	adapter.waitFor(t, "second model response", func(calls []agyCallSnapshot) bool {
		return len(calls) == 2 && calls[1].done
	})
	coordinatorAgyStopped(t, inputs, done)
	calls = adapter.snapshot()
	if len(calls) != 2 || calls[1].err != nil {
		t.Fatalf("model calls = %d, second err = %v", len(calls), calls[1].err)
	}
	prompt2 := string(waitCoordinatorFile(t, adapter.prompts+".2"))
	if !strings.Contains(prompt2, "follow up") {
		t.Fatalf("second prompt = %q, want follow up", prompt2)
	}
	if strings.Contains(prompt2, "answer first") || strings.Contains(prompt2, "The user wrote while you were working") {
		t.Fatalf("second prompt resent the steered input: %q", prompt2)
	}
}
