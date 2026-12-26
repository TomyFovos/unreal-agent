package chatapi

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestReplyUsesSelectedChatEndpointWithoutTools(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string    `json:"model"`
			Messages []message `json:"messages"`
			Tools    []any     `json:"tools"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer demo" || body.Model != "selected" || len(body.Tools) != 0 ||
			len(body.Messages) != 2 || body.Messages[0].Content != "prior" || body.Messages[1].Content != "question" {
			t.Error("chat request", body)
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"[answer]\nyes"},"finish_reason":"stop"}],"usage":{"prompt_tokens":25,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":16}}}`)
	}))
	defer server.Close()
	c := New(server.Client(), server.URL+"/v1", credential.NewSecret("demo"), 2)
	defer c.Close()
	req := llm.ReplyRequest{
		Request: llm.Request{
			Model: llm.Model{ID: "selected"},
			Input: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "prior"}}},
			Tools: []llm.Tool{{Name: "Edit", Type: llm.ToolFunction}},
		},
		Prompt: "question",
	}
	if _, err := c.Reply(permission.WithPolicy(t.Context(), permission.DenyAll()), req); permission.Failure(err) == nil {
		t.Fatal("permission not enforced", err)
	}
	got, err := c.Reply(t.Context(), req)
	if err != nil || got.Text != "[answer]\nyes" || got.Usage.InputTokens != 25 || got.Usage.CachedInputTokens != 16 || got.Usage.OutputTokens != 4 || got.FirstTextMS != got.TotalMS {
		t.Fatal(got, err)
	}
}
