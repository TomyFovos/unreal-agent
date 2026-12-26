package claudeagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// replyTools is the forked reply path's whole tool list: read-only tools
// only, so the answer call cannot write, run commands or fetch the web.
const replyTools = "Read,Grep,Glob"

// replyDenied answers every tool request the reply path refuses.
const replyDenied = "reply path: only Read, Grep and Glob are allowed"

// replyAllowed marks a read-only tool the reply path let through at the gate.
const replyAllowed = "reply path: read-only tool allowed"

// ErrNoConversation reports that there is no working conversation to fork:
// a fork needs a conversation the last real call already created.
var ErrNoConversation = errors.New("claudeagent: no conversation to fork")

// Reply answers one prompt from a fork of the working conversation (the
// "reply path"). It resumes the conversation of the last real call — chosen
// exactly as the keep-alive chooses it — same model, effort, system prompt
// and environment, with --fork-session and --no-session-persistence added
// and only the read-only tools enabled, so the answer never becomes part of
// the working conversation. The conversation lock is deliberately not taken:
// the working turn holds it, and the fork must run beside it.
//
// Only Read, Grep and Glob are allowed, automatically and without asking a
// human; every other tool request is refused. Nothing is recorded: no
// conversation, no binding, no tool rendezvous, no progress — the caller
// gets the answer text plus timing and usage.
//
// A conversation that does not exist yet cannot be forked: the reply path
// reports ErrNoConversation (wrapped with errors.ErrUnsupported, so the
// coordinator treats it as "reply path unused") and starts no CLI.
//
// The forked turn itself is never retried here: if Claude Code no longer
// has the conversation, the error is returned and the working path keeps
// the input.
func (c *Client) Reply(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
	request, opt := req.Request, req.Options
	if opt.Identity.SessionID == "" {
		return llm.ReplyResult{}, fmt.Errorf("%w: %w", ErrNoConversation, errors.ErrUnsupported)
	}
	base := sessionUUID(c.config.Namespace, opt.Identity.SessionID)
	session, reason := c.keepAliveConversation(request, opt, base)
	if reason != "" || session == "" {
		return llm.ReplyResult{}, fmt.Errorf("%w: %w", ErrNoConversation, errors.ErrUnsupported)
	}
	if err := ctx.Err(); err != nil {
		return llm.ReplyResult{}, err
	}

	// Same options as the keep-alive (which silences progress, the tool
	// bridge and the conversation recorders), plus a fork-local turn
	// identity so the call's own records never collide with the working
	// turn's. The reply path additionally drops RecordActivity below so a
	// fork leaves no host record behind; timing is measured in Reply.
	id := fmt.Sprintf("%s:reply:%d", opt.Identity.TurnID, time.Now().Unix())
	replyOpt := keepAliveOptions(opt, id)
	replyOpt.RecordActivity = nil
	replyOpt.AfterToolBatch = nil

	wait := cliUpdateWait{path: c.config.Binary}
	started := time.Now()
	var firstTextMS atomic.Int64
	// FirstTextMS is measured here: keepAliveOptions silenced Progress, so
	// the fork's own Progress only times the first text_delta. The working
	// turn's Progress is never called from the fork.
	replyOpt.Progress = func(p llm.Progress) {
		if p.Delta != "" {
			firstTextMS.CompareAndSwap(0, time.Since(started).Milliseconds())
		}
		if req.Progress != nil {
			req.Progress(p)
		}
	}
	response, err := c.run(ctx, request, replyOpt, base, session, true, req.Prompt, &wait, runReply)
	total := time.Since(started)
	if err != nil {
		return llm.ReplyResult{}, err
	}
	wait.finish("done")

	text := responseText(response)
	if strings.TrimSpace(text) == "" {
		return llm.ReplyResult{}, errors.New("claudeagent: reply path returned an empty answer")
	}
	first := firstTextMS.Load()
	if first == 0 {
		// No text_delta arrived (e.g. text only in the result frame):
		// fall back to the measured generation interval or the call total.
		first = generationMS(response, total)
	}
	return llm.ReplyResult{
		Text:        text,
		FirstTextMS: first,
		TotalMS:     total.Milliseconds(),
		Usage:       response.Usage,
	}, nil
}

// replyToolAllowed reports whether the reply path lets this tool run.
func replyToolAllowed(name string) bool {
	switch name {
	case "Read", "Grep", "Glob":
		return true
	}
	return false
}

// responseText joins the run's assistant text items into the answer.
func responseText(response llm.Response) string {
	var parts []string
	for _, item := range response.Output {
		if msg, ok := item.Data.(llm.Message); ok && msg.Role == llm.RoleAssistant {
			parts = append(parts, msg.Text)
		}
	}
	return strings.Join(parts, "")
}

// generationMS is the fallback for FirstTextMS when no text_delta was
// observed: the provider-measured generation interval, else the call total.
func generationMS(response llm.Response, total time.Duration) int64 {
	if g := response.Generation; g != nil && g.DurationMicros > 0 {
		return g.DurationMicros / 1000
	}
	return total.Milliseconds()
}

// Compile-time proof that the client satisfies the forked-reply口.
var _ llm.Replier = (*Client)(nil)
