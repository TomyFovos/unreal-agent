package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// Exercise the same registry and protocol wrappers as a selected model. Allow
// retries on the working turn so a leaking retry policy fails this test.
func TestSelectedHTTPReply(t *testing.T) {
	for _, id := range []string{"openai-codex", "opencode-go", "fireworks", Responses, ChatCompletions} {
		t.Run(id, func(t *testing.T) {
			var requests atomic.Int32
			cache := fmt.Sprintf("%x", sha256.Sum256([]byte("cache-fixture")))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) > 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				var body struct {
					Model     string `json:"model"`
					Tools     []any  `json:"tools"`
					Input     []any  `json:"input"`
					Messages  []any  `json:"messages"`
					Reasoning struct {
						Effort string `json:"effort"`
					} `json:"reasoning"`
					Tier string `json:"service_tier"`
					Key  string `json:"prompt_cache_key"`
				}
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Error(err)
					return
				}
				if body.Model != "explicit-model" || body.Tools != nil || len(body.Input)+len(body.Messages) != 2 || r.Header.Get("Authorization") != "Bearer chosen" {
					t.Errorf("unexpected fork %+v", body)
				}
				if id == ChatCompletions {
					if r.URL.Path != "/chat/completions" || len(body.Messages) != 2 {
						t.Error("wrong chat endpoint/history")
					}
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"[answer]\nok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":9}}}`)
					return
				}
				usage := `{"input_tokens":12,"output_tokens":4,"input_tokens_details":{"cached_tokens":9},"opencode":{"allowance":0.02}}`
				switch id {
				case "openai-codex":
					if body.Reasoning.Effort != "xhigh" || body.Tier != "priority" || body.Key != cache || r.Header.Get("session-id") != cache {
						t.Errorf("Codex settings %+v", body)
					}
				case "opencode-go":
					if body.Reasoning.Effort != "max" || r.Header.Get("x-opencode-session") != cache {
						t.Errorf("Go settings %+v", body)
					}
				case "fireworks":
					if r.Header.Get("x-session-affinity") != cache {
						t.Error("Fireworks affinity")
					}
					usage = `{"prompt_tokens":12,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":9}}`
				case Responses:
					if body.Key != cache || r.URL.Path != "/responses" {
						t.Error("wrong compatible endpoint/cache")
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, `data: {"type":"response.completed","response":{"id":"reply","status":"completed","output":[{"type":"message","id":"msg","role":"assistant","phase":"final_answer","status":"completed","content":[{"type":"output_text","text":"[answer]\nok","annotations":[],"logprobs":[]}]}],"usage":%s}}`+"\n\n", usage)
			}))
			defer server.Close()

			sel := fixtureSelection(id, server.URL)
			switch id {
			case "opencode-go":
				sel.Endpoint += "/inference/go/openai/v1"
			case Responses, ChatCompletions:
				p := Compatible{Name: "chosen", BaseURL: server.URL, Protocol: id, Models: []string{sel.Model.ID}}
				var err error
				sel, err = p.Selection()
				if err != nil {
					t.Fatal(err)
				}
			}
			sel.MaxAttempts = 2
			reg, err := New(Defaults(map[string][]Model{id: {sel.Model}})...)
			if err != nil {
				t.Fatal(err)
			}
			c, _, err := reg.WithCompatibleProfiles().Build(BuildConfig{
				Selection: sel,
				Resolver: credential.ResolverFunc(func(context.Context, credential.Reference) (credential.Material, error) {
					return credential.Material{Token: credential.NewSecret("chosen"), AccountID: "test"}, nil
				}),
				RequestEffort: func(context.Context, string, llm.ReasoningEffort) llm.ReasoningEffort {
					return llm.ReasoningEffortXHigh
				},
				SupportsFast: func(context.Context, string) bool { return true },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			replier := c.(llm.Replier)
			req := replyRequest()
			req.Request = llm.Request{
				Model: llm.Model{ID: sel.Model.ID, ReasoningEffort: llm.ReasoningEffortUltra, Fast: id == "openai-codex"},
				Input: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleSystem, Text: "existing"}}},
				Tools: []llm.Tool{{Name: "write", Type: llm.ToolFunction}}, PublicHistory: true,
				Window: &llm.ConversationWindow{Boundary: "unchanged", DeliveredItems: 1},
			}
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := replier.Reply(canceled, req); !errors.Is(err, context.Canceled) || requests.Load() != 0 {
				t.Fatalf("canceled reply reached provider: %v", err)
			}
			got, err := replier.Reply(t.Context(), req)
			u := got.Usage
			if err != nil || got.Text != "[answer]\nok" || u.InputTokens != 12 || u.OutputTokens != 4 || u.CachedInputTokens != 9 ||
				u.Provider != sel.Provider || u.AuthMethod != string(sel.Auth.Method) || !llm.ReportedTokens(u).InputKnown || req.Request.Window.Boundary != "unchanged" {
				t.Fatalf("reply %+v, %v", got, err)
			}
			if id == "openai-codex" && (u.Fast == nil || !*u.Fast) {
				t.Error("lost fast usage")
			}
			if id == "opencode-go" && (u.Charge == nil || u.Charge.Charged == nil || *u.Charge.Charged != 0.02) {
				t.Error("lost reported charge")
			}
			if got, err := replier.Reply(t.Context(), req); err == nil || got.Text != "" || requests.Load() != 2 {
				t.Fatalf("expected one failing attempt, got %d total requests: %+v %v", requests.Load(), got, err)
			}
		})
	}
}
