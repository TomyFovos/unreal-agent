package responsesapi

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// No usable working request: leave the input to the working path without making a network call.
func TestAdapterReplyUnsupported(t *testing.T) {
	adapter := newTestAdapter(t, "http://127.0.0.1:1/responses")
	replier, ok := adapter.(llm.Replier)
	if !ok {
		t.Fatal("responses adapter does not satisfy llm.Replier")
	}
	result, err := replier.Reply(t.Context(), llm.ReplyRequest{Prompt: "hello"})
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Reply error = %v, want ErrUnsupported", err)
	}
	if result.Text != "" || result.FirstTextMS != 0 || result.TotalMS != 0 || result.Usage.InputTokens != 0 {
		t.Fatalf("Reply result = %+v, want zero", result)
	}
}

func TestReplyKeepsRequestPrefixAndIsolatesProgress(t *testing.T) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte("session-cache")))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
			Input []struct {
				Content string `json:"content"`
				Role    string `json:"role"`
			} `json:"input"`
			ServiceTier string `json:"service_tier"`
			Tools       []any  `json:"tools"`
			Store       *bool  `json:"store"`
			CacheKey    string `json:"prompt_cache_key"`
			Reasoning   struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Error(err)
			return
		}
		if body.Model != "gpt-test" || body.ServiceTier != "priority" || body.Tools != nil || body.Store == nil || *body.Store ||
			body.CacheKey != key || r.Header.Get("X-Session") != key || body.Reasoning.Effort != "high" {
			t.Errorf("fork request changed model/cache or enabled tools: %v", body)
		}
		if len(body.Input) != 2 || body.Input[0].Content != "hello" || body.Input[1].Role != "user" || body.Input[1].Content != "question" {
			t.Errorf("wrong conversation fork: %v", body.Input)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"[answer]\\nok\"}\n\n")
		writeStreamResponse(t, w, `{"id":"test","status":"completed","output":[
            {"id":"note","type":"message","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"internal note","annotations":[],"logprobs":[]}]},
            {"id":"msg1","type":"message","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"[answer]\nok","annotations":[],"logprobs":[]}]}
        ],"usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":5},"output_tokens":8,"output_tokens_details":{"reasoning_tokens":4}}}`)
	}))
	defer server.Close()
	client := newTestAdapterWithConfig(t, Config{Endpoint: server.URL, AllowFast: true,
		CacheKeyPlacement:      CacheKeyPlacement{Header: "X-Session", UsePromptCacheKeyField: true},
		OnHTTPResponseComplete: func(context.Context, llm.Model, llm.RequestOptions) { t.Error("working observation fired") },
		Trace:                  func(Exchange) { t.Error("working trace fired") },
	}).(llm.Replier)
	req := validRequest()
	req.Model.Fast = true
	req.Model.ReasoningEffort = llm.ReasoningEffortHigh
	backing := append(req.Input, llm.Item{Type: llm.ItemMessage, Data: llm.Message{Text: "sentinel"}})
	req.Input = backing[:1]
	req.Tools = []llm.Tool{{Type: llm.ToolFunction, Name: "Bash"}}
	var progress []llm.Progress
	got, err := client.Reply(t.Context(), llm.ReplyRequest{Request: req, Prompt: "question",
		Options:  llm.RequestOptions{CacheKey: "session-cache", Progress: func(llm.Progress) { t.Error("leaked into working progress") }},
		Progress: func(p llm.Progress) { progress = append(progress, p) },
	})
	if err != nil || got.Text != "[answer]\nok" || got.Usage.InputTokens != 12 || got.Usage.CachedInputTokens != 5 || got.Usage.OutputTokens != 8 || got.Usage.ReasoningTokens != 4 || got.FirstTextMS > got.TotalMS {
		t.Fatal(got, err)
	}
	if len(progress) < 2 || !progress[0].Reset || progress[1].Delta != got.Text || progress[1].Attempt != 1 {
		t.Fatal(progress)
	}
	if backing[1].Data.(llm.Message).Text != "sentinel" || req.Tools[0].Name != "Bash" {
		t.Fatal("working request modified")
	}
}

func TestReplyLeavesToolCallsAndFailedStreamsToWorkingPath(t *testing.T) {
	for _, streamFailure := range []bool{false, true} {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if streamFailure {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
				return
			}
			writeStreamResponse(t, w, completedResponse)
		}))
		client := newTestAdapterWithConfig(t, Config{Endpoint: server.URL, MaxAttempts: new(2)}).(llm.Replier)
		result, err := client.Reply(t.Context(), llm.ReplyRequest{Request: validRequest(), Prompt: "question"})
		server.Close()
		if err == nil || result.Text != "" || calls.Load() != 1 {
			t.Fatalf("failure %t: %+v %v %d calls", streamFailure, result, err, calls.Load())
		}
	}
}

// Use the real shared HTTP client. A reply must be able to finish while the
// main request is still open, and the main turn must keep its own output.
func TestReplyCompletesDuringWorkingStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	working := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []any `json:"input"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Error(err)
			return
		}
		if len(body.Input) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			close(working)
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			writeStreamResponse(t, w, completedResponse)
			return
		}
		writeStreamResponse(t, w, `{"id":"fork","status":"completed","output":[{"id":"msg2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"[answer]\nok","annotations":[],"logprobs":[]}]}]}`)
	}))
	defer server.Close()
	client := newTestAdapter(t, server.URL)
	request := validRequest()
	done := make(chan error, 1)
	go func() {
		main, err := client.Respond(ctx, request, llm.RequestOptions{})
		if err == nil && main.ID != "resp-1" {
			err = fmt.Errorf("unexpected working response %s", main.ID)
		}
		done <- err
	}()
	select {
	case <-working:
	case err := <-done:
		t.Fatalf("working stream ended early: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	result, err := client.(llm.Replier).Reply(ctx, llm.ReplyRequest{Request: request, Prompt: "question"})
	close(release)
	if mainErr := <-done; mainErr != nil {
		t.Fatal(mainErr)
	}
	if err != nil || result.Text != "[answer]\nok" {
		t.Fatal(result, err)
	}
}
