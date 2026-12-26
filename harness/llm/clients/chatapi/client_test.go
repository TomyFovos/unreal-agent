package chatapi

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestChatToolRoundTrip(t *testing.T) {
	r, err := decode([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"one","type":"function","function":{"name":"read","arguments":"{}"}},{"id":"two","type":"function","function":{"name":"grep","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
	if err != nil || len(r.Output) != 2 || r.Output[1].Data.(llm.ToolCall).CallID != "two" {
		t.Fatal(r, err)
	}
	if !slices.Contains(r.Usage.Unknown, llm.UsageCachedInput) {
		t.Fatal("missing usage treated as measured")
	}
	input := []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "read"}}}
	input = append(input, r.Output...)
	for _, id := range []string{"two", "one"} {
		input = append(input, llm.Item{Type: llm.ItemToolResult, Data: llm.ToolResult{CallID: id, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: id}}}})
	}
	raw, err := encode(llm.Request{Input: input, Model: llm.Model{ID: "model"}, Tools: []llm.Tool{{Type: llm.ToolFunction, Name: "read", Parameters: map[string]any{"type": "object"}}}})
	var b struct {
		Messages []message `json:"messages"`
	}
	if err != nil || json.Unmarshal(raw, &b) != nil || len(b.Messages) != 4 || len(b.Messages[1].ToolCalls) != 2 || b.Messages[2].CallID != "one" || b.Messages[3].Content != "two" {
		t.Fatal(string(raw), err)
	}
	if _, err := decode([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"one","type":"function","function":{"name":"read"}},{"id":"one","type":"function","function":{"name":"read"}}]}}]}`)); err == nil {
		t.Fatal("duplicate call ID accepted")
	}
}
func TestChatRespectsPermissionAndRedactsFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":{"code":"auth_error","message":"%s"}}`, r.Header.Get("Authorization"))
	}))
	defer server.Close()
	c := New(server.Client(), server.URL, credential.NewSecret("private-demo"), 1)
	defer c.Close()
	_, err := c.Respond(permission.WithPolicy(t.Context(), permission.DenyAll()), llm.Request{}, llm.RequestOptions{})
	if permission.Failure(err) == nil {
		t.Fatal("request not denied", err)
	}
	_, err = c.Respond(t.Context(), llm.Request{}, llm.RequestOptions{})
	var e *responsesapi.APIError
	if !errors.As(err, &e) || e.StatusCode != 401 || strings.Contains(err.Error(), "private-demo") {
		t.Fatal("unsafe failure handling")
	}
}

func TestChatStableEncoding(t *testing.T) {
	req := llm.Request{
		Model: llm.Model{ID: "test"},
		Input: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "hello"}}},
		Tools: []llm.Tool{{Type: llm.ToolFunction, Name: "read", Description: "Test tool", Parameters: map[string]any{
			"type": "object", "required": []string{"path"}, "additionalProperties": false,
			"properties": map[string]any{"path": map[string]any{"description": "file", "type": "string"}, "limit": map[string]any{"minimum": 1, "type": "integer"}},
		}}},
	}
	first, err := encode(req)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		next, err := encode(req)
		if err != nil || !bytes.Equal(first, next) {
			t.Fatalf("unstable request prefix: %v", err)
		}
	}
}

// A provider caches only an unchanged prefix, so a tool loop must add messages
// after the ones it already sent.
func TestChatToolLoopKeepsEarlierMessages(t *testing.T) {
	encoded := func(steps int) []jsontext.Value {
		t.Helper()
		input := []llm.Item{
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleSystem, Text: "rules"}},
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "task"}},
		}
		for step := range steps {
			var results []llm.Item
			for _, name := range []string{"read", "grep"} {
				id := fmt.Sprintf("%s-%d", name, step)
				input = append(input, llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: id, Name: name, Arguments: "{}"}})
				results = append(results, textResult(id, "output of "+id))
			}
			input = append(input, results...)
		}
		return encodedMessages(t, input)
	}
	previous := encoded(0)
	for steps := 1; steps <= 5; steps++ {
		next := encoded(steps)
		if len(next) != len(previous)+3 { // one assistant message and its two results
			t.Fatalf("step %d: %d messages after %d", steps, len(next), len(previous))
		}
		for i := range previous {
			if !bytes.Equal(previous[i], next[i]) {
				t.Fatalf("step %d rewrote message %d:\n%s\n%s", steps, i, previous[i], next[i])
			}
		}
		previous = next
	}
}

func TestChatPairsResultsWithTheirOwnBatch(t *testing.T) {
	toolCall := func(id, arguments string) llm.Item {
		return llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: id, Name: "read", Arguments: arguments}}
	}
	for name, test := range map[string]struct {
		input []llm.Item
		want  string
	}{
		"a late result stays with its call": {
			input: []llm.Item{toolCall("a", "1"), toolCall("b", "2"), textResult("a", "A"), toolCall("c", "3"), textResult("b", "B"), textResult("c", "C")},
			want:  "calls a=1 b=2 | a:A | b:B | calls c=3 | c:C",
		},
		"a provider that reuses call IDs": {
			input: []llm.Item{toolCall("call_0", "1"), textResult("call_0", "first"), toolCall("call_0", "2"), textResult("call_0", "second")},
			want:  "calls call_0=1 | call_0:first | calls call_0=2 | call_0:second",
		},
		"a pending call and an orphaned result": {
			input: []llm.Item{textResult("gone", "X"), toolCall("a", "1"), textResult("a", "A"), toolCall("pending", "2")},
			want:  "calls a=1 | a:A",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for _, raw := range encodedMessages(t, test.input) {
				var m message
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Fatal(err)
				}
				if len(m.ToolCalls) == 0 {
					got = append(got, m.CallID+":"+m.Content)
					continue
				}
				line := "calls"
				for _, c := range m.ToolCalls {
					line += " " + c.ID + "=" + c.Function.Arguments
				}
				got = append(got, line)
			}
			if strings.Join(got, " | ") != test.want {
				t.Fatalf("got  %s\nwant %s", strings.Join(got, " | "), test.want)
			}
		})
	}
}

func textResult(id, text string) llm.Item {
	return llm.Item{Type: llm.ItemToolResult, Data: llm.ToolResult{CallID: id, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: text}}}}
}

func encodedMessages(t *testing.T, input []llm.Item) []jsontext.Value {
	t.Helper()
	raw, err := encode(llm.Request{Model: llm.Model{ID: "model"}, Input: input})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Messages []jsontext.Value `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	return body.Messages
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOnlyFireworksGetsItsAffinityHeader(t *testing.T) {
	for base, pinned := range map[string]bool{
		"https://api.fireworks.ai/inference/v1": true,
		"https://notfireworks.ai/v1":            false,
		"https://fireworks.ai.example.com/v1":   false,
		"http://127.0.0.1:11434/v1":             false,
	} {
		var sent []string
		c := New(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			sent = append(sent, r.Header.Get("x-session-affinity"))
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
				Body: io.NopCloser(strings.NewReader(`{"id":"r","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))}, nil
		})}, base, credential.NewSecret("private-demo"), 1)
		for _, key := range []string{"session-a", "session-a", "session-b", ""} {
			if _, err := c.Respond(t.Context(), llm.Request{}, llm.RequestOptions{CacheKey: key}); err != nil {
				t.Fatal(base, err)
			}
		}
		if !pinned {
			if strings.Join(sent, "") != "" {
				t.Fatalf("%s got %q", base, sent)
			}
			continue
		}
		if sent[0] == "" || sent[0] != sent[1] || sent[0] == sent[2] || sent[3] != "" || strings.Contains(sent[0], "session") {
			t.Fatalf("%s got %q", base, sent)
		}
	}
}
