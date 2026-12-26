package host

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func TestPendingQuestionsSurviveOtherMessagesAndResume(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	h, err := New(ctx, Config{Directory: t.TempDir(), Build: factory(modelFunc(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		if calls.Add(1) > 1 {
			return echo(ctx, llm.Request{}, llm.RequestOptions{})
		}
		return llm.Response{Stop: llm.StopComplete, Output: []llm.Item{
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Example:\n~~~\n【要確認】quoted\n~~~"}},
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "\n 【要確認】マージしますか？\n1. はい\n2. いいえ\n【要確認】色は？\n1. 青\n2. 紫"}},
		}}, nil
	}))})
	checkHostRestore(t, err)
	t.Cleanup(func() { h.Close() })
	s, err := h.Create(ctx, Options{ID: "questions"})
	checkHostRestore(t, err)
	submit := func(in inbox.Input) Receipt {
		t.Helper()
		out, err := s.Submit(timeout(t), s.Generation, in)
		checkHostRestore(t, err)
		return out
	}
	view := func() View {
		t.Helper()
		v, err := s.InspectBefore(0, 1)
		checkHostRestore(t, err)
		return v
	}
	state := func() contextstate.State {
		t.Helper()
		st, err := s.ContextState(ctx)
		checkHostRestore(t, err)
		return st.RenderWindow(0)
	}
	submit(input("start", "開始"))
	waitSelection(t, func() bool { return len(view().Questions) != 0 })
	first := view()
	if !first.QuestionsSupported || len(first.Questions) != 2 || first.Questions[0].Text != "マージしますか？\n1. はい\n2. いいえ" ||
		first.Questions[1].Text != "色は？\n1. 青\n2. 紫" {
		t.Fatalf("questions: %+v", first.Questions)
	}
	a, b := first.Questions[0].ID, first.Questions[1].ID
	for i, id := range []string{a, b} {
		addr, err := record.Locator(id).Address()
		if err != nil || addr.Part != 1 || addr.Line != []int64{2, 5}[i] || addr.Session != "questions" {
			t.Fatalf("question identity: %+v %v", addr, err)
		}
	}
	first.Questions[0].Text = "edited outside Host"
	other := input("side", "別件の進捗は？")
	if one, two := submit(other), submit(other); one != two {
		t.Fatal("ordinary retry identity changed")
	}
	next, err := s.Inspect(first.History.NextAfter, 1)
	checkHostRestore(t, err)
	if len(next.Questions) != 2 || !strings.HasPrefix(next.Questions[0].Text, "マージ") || len(state().QuestionsToUser.Current) != 2 {
		t.Fatalf("unrelated input cleared pending questions: %+v %+v", next.Questions, state().QuestionsToUser)
	}

	answer := input("answer", "2. 紫")
	answer.AnswerTo = b
	receipt := submit(answer)
	if submit(answer) != receipt {
		t.Fatal("retry sent another answer")
	}
	conflict := func(in inbox.Input) {
		t.Helper()
		if _, err := s.Submit(timeout(t), s.Generation, in); !errors.Is(err, ErrConflict) {
			t.Fatalf("conflicting input %+v: %v", in, err)
		}
	}
	change := answer
	change.AnswerTo = a
	conflict(change)
	change = answer
	change.ID = "another-answer"
	conflict(change)
	change.AnswerTo = "rec:different/1/message/0?line=1"
	conflict(change)
	if got := view().Questions; len(got) != 1 || got[0].ID != a {
		t.Fatalf("wrong question dismissed: %+v", got)
	}
	checkState := func() {
		t.Helper()
		st := state()
		if len(st.QuestionsToUser.Current) != 1 || st.QuestionsToUser.Current[a].ID != a || st.Waiting.Current["user_answer:"+a].ID != a {
			t.Fatalf("snapshot no longer tracks the unanswered question: %+v %+v", st.QuestionsToUser, st.Waiting)
		}
		if _, ok := st.QuestionsToUser.Processed.Sources[receipt.Locator]; !ok {
			t.Fatal("explicit answer did not retain the original user message locator")
		}
	}
	checkState()
	select {
	case <-s.Done():
		t.Fatalf("unexpected stop: %v", s.Wait(ctx))
	default:
	}
	stop(t, s)
	s, err = h.Resume(ctx, Options{ID: s.ID})
	checkHostRestore(t, err)
	checkState()
	if got := view().Questions; len(got) != 1 || got[0].ID != a || submit(answer) != receipt {
		t.Fatalf("restore changed question IDs or retried the answer: %+v", got)
	}
	recordAnswer := func(call string, source record.Locator) error {
		args, err := json.Marshal(contextstate.AnswerNote{ID: a, Source: source})
		checkHostRestore(t, err)
		_, err = s.ContextCommand(ctx, s.Generation, call, contextstate.Command{Action: contextstate.AnswerUser, Args: args})
		return err
	}
	if !errors.Is(recordAnswer("reassign", receipt.Locator), ErrConflict) {
		t.Fatal("StateAnswer reassigned an explicit answer")
	}
	natural := submit(input("chat", "マージは待ってください"))
	checkHostRestore(t, recordAnswer("natural", natural.Locator))
	if got := view(); !got.QuestionsSupported || len(got.Questions) != 0 || len(state().QuestionsToUser.Current) != 0 {
		t.Fatalf("StateAnswer did not close the remaining question: %+v", got.Questions)
	}
	stop(t, s)
}

func TestLegacyQuestionMigrationAndConcurrentAnswers(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	store, err := localfile.New(dir)
	checkHostRestore(t, err)
	const id = "migration"
	_, err = store.Create(ctx, id)
	checkHostRestore(t, err)
	var previous session.TurnID
	for _, name := range []string{"one", "two", "current"} {
		checkHostRestore(t, store.AppendInput(ctx, id, input(name, "old input")))
		turn := session.TurnID(name)
		checkHostRestore(t, store.AppendTurn(ctx, id, session.Turn{ID: turn, PreviousTurnID: previous, Type: session.TurnRegular}))
		checkHostRestore(t, store.AppendModelResponse(ctx, id, sessionstore.ModelResponse{TurnID: turn, Response: llm.Response{Stop: llm.StopComplete,
			Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "【要確認】" + name}}},
		}}))
		previous = turn
	}
	h := newTestHost(t, dir)
	s, err := h.Resume(ctx, Options{ID: id})
	checkHostRestore(t, err)
	_, err = s.Submit(timeout(t), s.Generation, input("after-upgrade", "other message"))
	checkHostRestore(t, err)
	v, err := s.InspectBefore(0, 1)
	checkHostRestore(t, err)
	st, err := s.ContextState(ctx)
	checkHostRestore(t, err)
	open := st.Render(0).QuestionsToUser.Current
	if len(v.Questions) != 1 || v.Questions[0].Text != "current" || len(open) != 1 || open[v.Questions[0].ID].FirstLine != "【要確認】current" {
		t.Fatalf("migration: %+v %+v", v.Questions, open)
	}
	answers := make(chan error, 2)
	for _, client := range []string{"terminal1", "terminal2"} {
		in := input(client, "yes")
		in.AnswerTo = v.Questions[0].ID
		go func() {
			_, err := s.Submit(ctx, s.Generation, in)
			answers <- err
		}()
	}
	e1, e2 := <-answers, <-answers
	if !(e1 == nil && errors.Is(e2, ErrConflict) || e2 == nil && errors.Is(e1, ErrConflict)) {
		t.Fatalf("expected one accepted answer and one conflict: %v, %v", e1, e2)
	}
	stop(t, s)
}

func TestOnlyParentHumanInputCanAnswer(t *testing.T) {
	s := Session{ID: "main"}
	item := sessionstore.Item{Sequence: 2, Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostReply, Reply: &sessionstore.Reply{InputID: "x", Class: sessionstore.ReplyClassAnswer, Text: "【要確認】 A?\n1. Continue"},
	}}
	s.observeQuestions(item)
	s.observeQuestions(sessionstore.Item{Sequence: 3, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{
		{Type: llm.ItemMessage, ParentCallID: "nested", Data: llm.Message{Role: llm.RoleAssistant, Text: "【要確認】child"}},
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Phase: "analysis", Text: "【要確認】private"}},
	}}}})
	if len(s.questions) != 1 || s.questions[0].ID != string(record.Item("main", 2)) || s.questions[0].Text != "A?\n1. Continue" {
		t.Fatalf("reply-path question: %+v", s.questions)
	}
	child := Session{ID: "child", lifecycle: "child"}
	child.observeQuestions(item)
	if len(child.questions) != 0 {
		t.Fatalf("child question exposed to user: %+v", child.questions)
	}
	for _, kind := range []inbox.InputKind{inbox.InputPeer, inbox.InputControl, inbox.InputCrash} {
		in := inbox.Input{ID: "x", Kind: kind, AnswerTo: s.questions[0].ID}
		if in.Validate() == nil {
			t.Fatalf("non-human answer passed validation: %+v", in)
		}
		s.observeQuestions(sessionstore.Item{Sequence: 3, Data: in})
		if len(s.questions) != 1 {
			t.Fatal("non-human input consumed pending question")
		}
	}
}
