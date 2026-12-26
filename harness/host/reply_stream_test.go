package host

import (
	"context"
	"errors"
	"testing"

	"encoding/json/v2"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestReplyDraftBoundToInputAndSeparateFromWorkingTurn(t *testing.T) {
	s := progressSession()
	s.progress = &Progress{TurnID: "turn1", Mode: "streaming", Text: "main"}
	ch := make(chan Event, 8)
	s.subscribers[1] = ch
	adapter := s.withProgress(replyTestModel{reply: func(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
		for _, part := range []string{"[ans", "wer]\r\n", "\xe3", "\x81"} {
			req.Progress(llm.Progress{Delta: part})
		}
		if s.replyDraft != nil || len(ch) != 0 {
			t.Fatal("classification or partial rune leaked")
		}
		req.Progress(llm.Progress{Delta: "\x82"})
		if len(ch) != 1 {
			t.Fatal("no draft event")
		}
		e := <-ch
		if e.Kind != "progress" || e.ReplyDraft == nil || e.ReplyDraft.Text != "あ" || e.ReplyDraft.InputID != "q" || e.Progress.Text != "main" {
			t.Fatalf("bad draft event: %+v", e)
		}
		req.Progress(llm.Progress{Attempt: 2, Reset: true})
		req.Progress(llm.Progress{Attempt: 1, Delta: "[answer]\nstale"})
		if s.replyDraft != nil {
			t.Fatal("draft survived retry")
		}
		req.Progress(llm.Progress{Attempt: 2, Delta: "[answer]\n残っています"})
		return llm.ReplyResult{Text: "[answer]\n残っています"}, nil
	}})
	if _, err := adapter.(llm.Replier).Reply(t.Context(), llm.ReplyRequest{InputID: "q"}); err != nil {
		t.Fatal(err)
	}
	if s.replyDraft == nil || s.replyDraft.Text != "残っています" || s.progress.Text != "main" {
		t.Fatal("draft lost or working progress overwritten")
	}
	for _, id := range []string{"other", "q"} {
		reply := &sessionstore.Reply{Text: "残っています", Class: "answer"}
		if id == "q" {
			reply.InputID = "q"
		} else {
			reply.InputID = "other"
		}
		rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: reply}})
		if (s.replyDraft == nil) != (id == "q") {
			t.Errorf("draft mismatch after %s", id)
		}
	}
}

func TestReplyDraftDoesNotLeakActionOrFailedReply(t *testing.T) {
	for _, tag := range []string{"[stop:main]", "[stop:main+sub]", "[forward]", "invalid", "[answer]"} {
		s := progressSession()
		a := s.withProgress(replyTestModel{reply: func(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
			req.Progress(llm.Progress{Delta: tag + "\ntext"})
			if (s.replyDraft != nil) != (tag == "[answer]") {
				t.Fatal(tag)
			}
			return llm.ReplyResult{}, errors.New("disconnected")
		}})
		_, err := a.(llm.Replier).Reply(t.Context(), llm.ReplyRequest{InputID: "q"})
		if err == nil || s.replyDraft != nil {
			t.Errorf("failed draft remained for %s", tag)
		}
	}
}

func TestReplyDraftImmediatelyClearedByHardStop(t *testing.T) {
	s := progressSession()
	d := &replyStream{session: s, inputID: "q"}
	d.update(t.Context(), llm.Progress{Delta: "[answer]\nlive"})
	if s.replyDraft == nil {
		t.Fatal("no initial draft")
	}
	data, err := json.Marshal(inbox.ControlMessage{Mode: inbox.StopHard, Reason: "stop"})
	if err != nil {
		t.Fatal(err)
	}
	rememberProgressItem(s, sessionstore.Item{Kind: sessionstore.ItemInput, Data: inbox.Input{Kind: inbox.InputControl, ID: "stop", Payload: data}})
	if s.replyDraft != nil {
		t.Fatal("stale draft after stop")
	}
	late := &replyStream{session: s, inputID: "q"}
	late.update(t.Context(), llm.Progress{Delta: "[answer]\nlate"})
	if s.replyDraft != nil {
		t.Fatal("late draft after stop")
	}
}
