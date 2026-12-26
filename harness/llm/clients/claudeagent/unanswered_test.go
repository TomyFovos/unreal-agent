package claudeagent

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

// fakeLimit is what the test set for the next turns of the "limited" fake.
func fakeLimit() string {
	limit, _ := os.ReadFile(os.Getenv("CLAUDEAGENT_ARGS") + ".limit")
	return string(limit)
}

// fakeLimited has taken up the message. It then meets a usage limit at once or
// after a tool, or dies, also in the new conversation that follows a "lost"
// one. Without a limit it answers.
func fakeLimited(f *fake, cwd string) int {
	switch fakeLimit() {
	case "":
		f.text("msg_done", "Done.")
		f.result("Done.")
		return 0
	case "died", "lost":
		return 1
	case "after a tool":
		input := map[string]any{"file_path": "sample.txt"}
		f.step(100, 1000, 10, 20, "")
		f.toolUse("toolu_limited", "Read", input)
		f.toolResult("toolu_limited", "sample", false)
		f.batch("batch-limited", cwd, map[string]any{"tool_name": "Read", "tool_input": input, "tool_use_id": "toolu_limited", "tool_response": "sample"})
	}
	f.emit(map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": "You've hit your session limit · resets 3pm"})
	return 1
}

func TestRetrySendsOnlyWhatTheConversationLacks(t *testing.T) {
	t.Parallel()
	ctx, _, _ := withMode(t, permission.FullAccess)
	call := func(id string) llm.Item {
		return llm.Item{ProviderID: itemPrefix + id, Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: id, Name: "ClaudeCode", Arguments: "{}"}}
	}
	result := func(id, text string) llm.Item {
		return llm.Item{Type: llm.ItemToolResult, Data: llm.ToolResult{CallID: id, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: text}}}}
	}
	type attempt struct {
		limit     string
		delivered int
		input     []llm.Item
		sent      string
		resumed   bool
	}
	first, second := user("a whole window"), user("written while waiting")
	for name, attempts := range map[string][]attempt{
		"limit before the answer": {
			{limit: "at once", input: []llm.Item{first}, sent: "a whole window"},
			{limit: "at once", input: []llm.Item{first}, sent: llm.EmptyWindowPrompt, resumed: true},
			{limit: "at once", input: []llm.Item{first, second}, sent: "written while waiting", resumed: true},
			{input: []llm.Item{first, second}, sent: llm.EmptyWindowPrompt, resumed: true},
			{delivered: 3, input: []llm.Item{first, second, assistant("Done.", true), user("next")}, sent: "next", resumed: true},
		},
		"limit after a tool": {
			{limit: "after a tool", input: []llm.Item{first}, sent: "a whole window"},
			{limit: "at once", delivered: 2, input: []llm.Item{first, call("toolu_limited"), result("toolu_limited", "sample")}, sent: llm.EmptyWindowPrompt, resumed: true},
			{delivered: 2, input: []llm.Item{first, call("toolu_limited"), result("toolu_limited", "sample"), result("earlier", "late")}, sent: "[recorded tool result] late", resumed: true},
		},
		"changed text": {
			{limit: "at once", input: []llm.Item{first}, sent: "a whole window"},
			{input: []llm.Item{user("a changed window"), second}, sent: "a changed window\n\nwritten while waiting"},
		},
		"lost conversation": {
			{limit: "at once", input: []llm.Item{first}, sent: "a whole window"},
			{limit: "lost", input: []llm.Item{first}, sent: "a whole window"},
			{input: []llm.Item{first}, sent: "a whole window"},
		},
		"no result": {
			{limit: "died", input: []llm.Item{first}, sent: "a whole window"},
			{input: []llm.Item{first}, sent: "a whole window"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, "limited")
			bindings := map[string]llm.ConversationBinding{}
			for i, a := range attempts {
				if err := os.WriteFile(h.args+".limit", []byte(a.limit), 0o600); err != nil {
					t.Fatal(err)
				}
				// A Client can be recreated for each request.
				client, err := NewClient(h.client.config)
				if err != nil {
					t.Fatal(err)
				}
				_, err = client.Respond(ctx, llm.Request{Input: a.input, Window: &llm.ConversationWindow{Boundary: "window-1", DeliveredItems: a.delivered}}, llm.RequestOptions{
					Identity: llm.RequestIdentity{SessionID: name}, Tools: h.tools, ConversationBindings: bindings,
					RecordConversationBinding: func(_ context.Context, b llm.ConversationBinding) error { bindings[b.Provider] = b; return nil },
				})
				if (err != nil) != (a.limit != "") {
					t.Fatalf("attempt %d: err = %v", i, err)
				}
				args, sent := h.launch(t)
				if sent != a.sent || slices.Contains(args, "--resume") != a.resumed {
					t.Fatalf("attempt %d sent %q (resumed %t), want %q (%t)", i, sent, slices.Contains(args, "--resume"), a.sent, a.resumed)
				}
			}
		})
	}
}

// TestInstalledCLIKeepsAFailedTurnsInput checks what unanswered relies on with
// an installed claude. The API it calls is this test, the key is made up and
// its home is empty, so no account takes part.
func TestInstalledCLIKeepsAFailedTurnsInput(t *testing.T) {
	binary := os.Getenv("UNREAL_LIVE_CLAUDE_BINARY")
	if binary == "" {
		t.Skip("set UNREAL_LIVE_CLAUDE_BINARY to an installed claude")
	}
	for _, status := range []int{http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError, 529} {
		for _, tool := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d after a tool %t", status, tool), func(t *testing.T) {
				h := newHarness(t, "unused")
				if err := os.WriteFile(filepath.Join(h.workspace, "sample.txt"), []byte("SAMPLE-CONTENT"), 0o600); err != nil {
					t.Fatal(err)
				}
				var replies []int // per main request: an error status, 1 for a tool call, 0 for the answer
				var last string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					if r.URL.Path != "/v1/messages" || !strings.Contains(string(body), "WINDOW-TEXT") {
						fmt.Fprint(w, `{"input_tokens":1,"data":[]}`)
						return
					}
					last = string(body)
					reply := 0
					if len(replies) > 0 {
						reply, replies = replies[0], replies[1:]
					}
					block, delta, stop := `{"type":"text","text":""}`, `{"type":"text_delta","text":"ANSWER"}`, "end_turn"
					switch reply {
					case 0:
					case 1:
						arguments, _ := json.Marshal(map[string]string{"file_path": filepath.Join(h.workspace, "sample.txt")})
						partial, _ := json.Marshal(map[string]string{"type": "input_json_delta", "partial_json": string(arguments)})
						block, delta, stop = `{"type":"tool_use","id":"toolu_sample","name":"Read","input":{}}`, string(partial), "tool_use"
					default:
						w.Header().Set("x-should-retry", "false")
						w.WriteHeader(reply)
						fmt.Fprint(w, `{"type":"error","error":{"type":"api_error","message":"refused by the test"}}`)
						return
					}
					w.Header().Set("content-type", "text/event-stream")
					for _, event := range []string{
						`{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
						`{"type":"content_block_start","index":0,"content_block":` + block + `}`,
						`{"type":"content_block_delta","index":0,"delta":` + delta + `}`,
						`{"type":"content_block_stop","index":0}`,
						`{"type":"message_delta","delta":{"stop_reason":"` + stop + `","stop_sequence":null},"usage":{"output_tokens":1}}`,
						`{"type":"message_stop"}`,
					} {
						kind := strings.Split(event, `"`)[3]
						fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, event)
					}
				}))
				defer server.Close()
				environment := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "ANTHROPIC_BASE_URL=" + server.URL, "CLAUDE_CODE_MAX_RETRIES=0", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1"}
				client, err := NewAPIClient(Config{Binary: binary, Directory: h.workspace, Results: observed.NewResults(), Environ: func() []string { return environment }}, credential.Material{Token: credential.NewSecret("made-up-key")})
				if err != nil {
					t.Fatal(err)
				}
				h.results = client.config.Results
				ctx, _, _ := withMode(t, permission.FullAccess)
				bindings := map[string]llm.ConversationBinding{}
				window := &llm.ConversationWindow{Boundary: "window-1"}
				input := []llm.Item{user("WINDOW-TEXT")}
				respond := func(want bool, next ...int) {
					t.Helper()
					replies = next
					_, err := client.Respond(ctx, llm.Request{Model: llm.Model{ID: "claude-haiku-5-5"}, Input: input, Window: window}, llm.RequestOptions{
						Identity: llm.RequestIdentity{SessionID: t.Name()}, Tools: h.tools, ConversationBindings: bindings,
						RecordConversationBinding: func(_ context.Context, b llm.ConversationBinding) error { bindings[b.Provider] = b; return nil },
					})
					if (err == nil) != want {
						t.Fatalf("answered = %t, want %t: %v", err == nil, want, err)
					}
				}
				if tool {
					respond(false, 1, status)
					if len(h.responses) != 1 {
						t.Fatalf("recorded %d tool batches, want 1", len(h.responses))
					}
					input = append(input, h.responses[0].Output...)
					window.DeliveredItems = len(input)
					input = append(input, llm.Item{Type: llm.ItemToolResult, Data: llm.ToolResult{CallID: "toolu_sample", Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: "SAMPLE-CONTENT"}}}})
				} else {
					respond(false, status)
				}
				respond(false, status)
				respond(false, status)
				respond(true, 0)
				if got := strings.Count(last, "WINDOW-TEXT"); got != 1 {
					t.Errorf("the answered request holds the window %d times", got)
				}
				if want := map[bool]int{true: 1}[tool]; strings.Count(last, "SAMPLE-CONTENT") != want {
					t.Errorf("the answered request holds the tool result %d times, want %d", strings.Count(last, "SAMPLE-CONTENT"), want)
				}
			})
		}
	}
}
