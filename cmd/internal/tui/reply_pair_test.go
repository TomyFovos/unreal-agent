package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestConversationRepliesKeepQuestionsAndAnswersTogether(t *testing.T) {
	q := entriesFor(host.HistoryItem{Sequence: 1, Data: inbox.Input{ID: "q1", Kind: inbox.InputExternal, Payload: []byte("\"どこ？\"")}})[0]
	a := entriesFor(host.HistoryItem{Sequence: 6, Data: sessionstore.HostRecord{Kind: sessionstore.HostReply, Reply: &sessionstore.Reply{InputID: "q1", Text: "ここです。", Class: "answer"}}})[0]
	q2 := Entry{Role: "you", InputID: "q2", Sequence: 3}
	a2 := Entry{Role: "agent", InputID: "q2", Sequence: 5, Code: "reply"}
	items := []Entry{q, {Role: "peer", Sequence: 2}, q2, {Role: "agent", Sequence: 4}, a2, a}
	seq := func(items []Entry) []int {
		var result []int
		for _, e := range items {
			result = append(result, int(e.Sequence))
		}
		return result
	}
	if got := seq(conversationReplies(items, nil)); !slices.Equal(got, []int{1, 6, 2, 3, 5, 4}) {
		t.Fatal(got)
	}
	if got := seq(items); !slices.Equal(got, []int{1, 2, 3, 4, 5, 6}) {
		t.Fatal("history changed", got)
	}
	if got := seq(conversationReplies(items[1:], nil)); !slices.Equal(got, []int{2, 3, 5, 4, 6}) {
		t.Fatal("orphan missing", got)
	}
	var m Model
	m.setReplyDraft(&host.ReplyDraft{InputID: "q1", Text: "回答\x1b[31m"})
	if m.state.replyDraft == nil || strings.Contains(m.state.replyDraft.Text, "\x1b") {
		t.Fatal("unsanitized draft")
	}
	if got := seq(conversationReplies(items[:3], m.state.replyDraft)); !slices.Equal(got, []int{1, 0, 2, 3}) {
		t.Fatal(got)
	}
	if got := seq(conversationReplies(items, m.state.replyDraft)); !slices.Equal(got, []int{1, 6, 2, 3, 5, 4}) {
		t.Fatal("duplicate draft", got)
	}
	if got := seq(conversationReplies(items[1:3], m.state.replyDraft)); !slices.Equal(got, []int{2, 3}) {
		t.Fatal("orphan draft", got)
	}
}

// The transient and persisted copies resolve to one place on screen. A
// simultaneous work update cannot interrupt the question and its answer.
func TestReplyOnScreenWhileWorkProgresses(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.Connected, s.Running = true, true
	s.Version, u.Viewer.Version = 1, 1
	u.cache = &bodyCache{}
	s.Entries = []Entry{
		{Role: "you", InputID: "q", Text: "前の会話は残る？", Sequence: 1},
		{Role: "peer", PeerKind: "progress", Text: "checking", Sequence: 2},
		{Role: "agent", Text: "別件のテスト完了", Sequence: 3},
	}
	m := &Model{state: s}
	if !m.progress(host.Event{Kind: "progress", Generation: s.Generation, Revision: s.Revision + 1, ReplyDraft: &host.ReplyDraft{InputID: "q", Text: "はい。"}}) {
		t.Fatal("draft event rejected")
	}
	draw := func() string { return frameText(RenderFrame(m.state, u, 120, 24)) }
	check := func(text, answer string) {
		t.Helper()
		q, a, w := strings.Index(text, "前の会話"), strings.Index(text, answer), strings.Index(text, "別件")
		if q < 0 || a <= q || w <= a || strings.Count(text, "はい。") != 1 || strings.Contains(text, "[answer]") {
			t.Fatal(text)
		}
	}
	check(draw(), "はい。")
	m.state.Entries = append(m.state.Entries, Entry{Role: "agent", Code: "reply", InputID: "q", Sequence: 4, Text: "はい。残ります。"})
	m.state.Version++
	check(draw(), "はい。残ります。")
	m.setReplyDraft(nil)
	m.state.Version++
	u.splitConfig.HideWorkHistory = true
	check(draw(), "はい。残ります。")
}
