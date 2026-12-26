package host

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// ReplyDraft is a separate, immutable snapshot of text for a human question.
// It does not participate in model state, conversation history or billing.
type ReplyDraft struct {
	InputID string
	Text    string
}

type replyStream struct {
	session *Session
	inputID string
	mu      sync.Mutex
	buf     strings.Builder
	attempt uint64
	last    time.Time
}

// Only a complete answer tag makes the following text displayable. Never
// preview the internal classification, tool arguments or unconfirmed actions.
func replyBody(text string) string {
	tag, body, ok := strings.Cut(strings.TrimSpace(text), "\n")
	if !ok || strings.TrimSpace(tag) != "[answer]" {
		return ""
	}
	return strings.ToValidUTF8(strings.TrimSpace(body), "")
}

func (d *replyStream) clear() {
	s := d.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replyDraft != nil && s.replyDraft.InputID == d.inputID {
		s.replyDraft = nil
		s.broadcast(Event{Kind: "progress"})
	}
}

func (d *replyStream) update(ctx context.Context, p llm.Progress) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ctx.Err() != nil || p.Attempt < d.attempt {
		return
	}
	if p.Reset || p.Attempt > d.attempt {
		d.attempt = p.Attempt
		d.buf.Reset()
		if !d.last.IsZero() {
			d.clear()
		}
		d.last = time.Time{}
	}
	if p.Delta == "" {
		return
	}
	d.buf.WriteString(p.Delta)
	if !d.last.IsZero() && time.Since(d.last) < 30*time.Millisecond {
		return
	}
	body := replyBody(d.buf.String())
	if body == "" {
		return
	}
	s := d.session
	// Never stall the provider's streaming reader behind a history refresh.
	if !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()
	if !s.running || ctx.Err() != nil {
		return
	}
	if stop := s.pendingStop(); stop != nil && stop.Mode == inbox.StopHard {
		return
	}
	s.replyDraft = &ReplyDraft{InputID: d.inputID, Text: body}
	d.last = time.Now()
	s.broadcast(Event{Kind: "progress"})
}
