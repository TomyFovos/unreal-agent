package tui

import (
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/internal/displaytext"
)

func (m *Model) setReplyDraft(d *host.ReplyDraft) {
	m.state.replyDraft = nil
	if d == nil || d.InputID == "" || d.Text == "" || m.state.MainInterrupted {
		return
	}
	text := displaytext.Clean(d.Text)
	m.state.replyDraft = &Entry{Role: "agent", Code: "reply", InputID: d.InputID, Text: clipBytes(text, messageDisplayBytes), Clipped: len(text) > messageDisplayBytes, UnsafeLinks: text != d.Text}
}

// Pair only an explicit reply with its source on the same loaded page. Keep
// the recorded order for exports, paging, normal turns and unmatched replies.
// The common case without an intervening item does not copy the transcript.
func conversationReplies(entries []Entry, draft *Entry) []Entry {
	var replies map[string]int
	for i := range entries {
		e := &entries[i]
		if e.Code != "reply" || e.InputID == "" {
			continue
		}
		if draft != nil && e.InputID == draft.InputID {
			draft = nil
		}
		if i > 0 && entries[i-1].Role == "you" && entries[i-1].InputID == e.InputID {
			continue
		}
		if replies == nil {
			replies = make(map[string]int)
		}
		replies[e.InputID] = i
	}
	if len(replies) == 0 && draft == nil {
		return entries
	}
	var out []Entry
	for i := range entries {
		e := &entries[i]
		if e.Code == "reply" && e.InputID != "" {
			if index, ok := replies[e.InputID]; ok && index == -i-1 {
				continue
			}
		}
		if out != nil {
			out = append(out, *e)
		}
		if e.Role != "you" || e.InputID == "" {
			continue
		}
		index, found := replies[e.InputID]
		var answer *Entry
		if found && index > i {
			answer = &entries[index]
			replies[e.InputID] = -index - 1
		} else if draft != nil && draft.InputID == e.InputID {
			answer = draft
			draft = nil
		}
		if answer == nil {
			continue
		}
		if out == nil {
			out = make([]Entry, 0, len(entries)+1)
			out = append(out, entries[:i+1]...)
		}
		out = append(out, *answer)
	}
	if out == nil {
		return entries
	}
	return out
}
