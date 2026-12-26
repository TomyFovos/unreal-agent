package responsesapi

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// A Reply can pass through a provider-specific Respond wrapper before the
// HTTP adapter. Keep reply-only settings on the call, never on the client.
type replyKey struct{}

// ReplyOnce forks the input of a stateless Responses or Chat Completions
// request. Reuse the normal wire encoder, permissions and cache key. None of
// the working turn's tools, callbacks or mutable conversation state travel
// with the fork. Only the coordinator may act on a completed reply.
func ReplyOnce(ctx context.Context, client llm.Adapter, req llm.ReplyRequest) (llm.ReplyResult, error) {
	if err := ctx.Err(); err != nil {
		return llm.ReplyResult{}, err
	}
	request := req.Request
	if request.Model.ID == "" || len(request.Input) == 0 || strings.TrimSpace(req.Prompt) == "" {
		return llm.ReplyResult{}, errors.ErrUnsupported
	}
	request.Tools = nil
	request.Window = nil
	n := len(request.Input)
	request.Input = append(request.Input[:n:n], llm.Item{
		Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: req.Prompt},
	})
	start := time.Now()
	var first time.Duration
	opts := llm.RequestOptions{CacheKey: req.Options.CacheKey, Progress: func(p llm.Progress) {
		if p.Delta != "" && first == 0 {
			first = time.Since(start)
		}
		if req.Progress != nil {
			req.Progress(p)
		}
	}}
	result, err := client.Respond(context.WithValue(ctx, replyKey{}, true), request, opts)
	total := time.Since(start)
	if err != nil {
		return llm.ReplyResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return llm.ReplyResult{}, err
	}
	if result.Failure != nil || result.Stop != llm.StopComplete {
		return llm.ReplyResult{}, errors.New("incomplete reply")
	}
	var text strings.Builder
	for _, item := range result.Output {
		if item.Type == llm.ItemToolCall {
			return llm.ReplyResult{}, errors.New("unexpected tool call in reply")
		}
		if m, ok := item.Data.(llm.Message); ok && m.Role == llm.RoleAssistant && m.Phase != "commentary" {
			text.WriteString(m.Text)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return llm.ReplyResult{}, errors.New("empty reply")
	}
	if first == 0 {
		// Non-streaming transports deliver their text at completion.
		first = total
	}
	return llm.ReplyResult{Text: text.String(), FirstTextMS: first.Milliseconds(), TotalMS: total.Milliseconds(), Usage: result.Usage}, nil
}
