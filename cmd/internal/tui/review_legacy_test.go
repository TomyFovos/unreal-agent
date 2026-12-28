package tui

import (
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

const reviewDecision = `PR を main に入れてよいでしょうか。
https://example.org/pull/21?tab=files

- いま：現行版です。
- 入れると：
  - 配布形式が変わります。
  - 設定は変わりません。
- 入れないと：現行版のままです。
- 確認の結果：CI は正常です。

1. 承認する（推奨）。年内の計画に沿うためです。
2. 保留する。気になる点を教えてください。`

const reviewWithReport = reviewDecision + "\n\n別プロジェクトの件\n- 状態：実行中\n- 問題はありますか？"

func TestReviewDecisionSeparatesReport(t *testing.T) {
	for _, text := range []string{reviewWithReport, strings.ReplaceAll(reviewWithReport, "- ", "・"), strings.ReplaceAll(reviewWithReport, "\n", "\r\n")} {
		s := Snapshot{Generation: "g", Running: true, Connected: true, QuestionsSupported: true, Questions: []host.Question{{ID: "decision", Text: text}}}
		var r reviewState
		var u UIState
		r.sync(s, &u, true)
		view := u.Review
		if !view.Open || strings.Contains(view.Body, "別プロジェクト") || !slices.Equal(view.Options, []string{"承認する（推奨）", "保留する", "別の回答を入力"}) {
			t.Fatalf("unexpected modal: %+v", view)
		}
		for _, want := range []string{"入れてよいでしょうか。", "https://example.org/pull/21?tab=files", "配布形式が変わります", "設定は変わりません", "CI は正常", "年内の計画", "気になる点"} {
			if !strings.Contains(view.Body, want) {
				t.Errorf("decision lacks %q: %s", want, view.Body)
			}
		}
		_, reply := r.key(s, &u, Frame{}, Key{Name: "enter", CtrlEnter: true})
		if reply == nil || reply.AnswerTo != "decision" || !strings.HasSuffix(string(reply.Payload), `承認する"`) {
			t.Fatalf("incorrect answer: %+v", reply)
		}
	}
}

func TestReviewLegacyHostAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := conversationFixture("【要確認】以前の質問ですか？", "【要確認】"+reviewWithReport)
		out, key := commandSession(t, Config{Client: c})
		assert := func(want string) {
			t.Helper()
			if !strings.Contains(out.text(), want) || strings.Contains(out.text(), "↑ 会話で確認") {
				t.Fatalf("expected %q and no duplicate banner:\n%s", want, out.text())
			}
		}
		assert("別の回答を入力")
		key(Key{Name: "escape"})
		assert("要確認 1件")
		key(Key{Name: "review"}, Key{Name: "down"}, Key{Name: "down"}, Key{Text: "別の回答", Paste: true}, Key{Name: "escape"}, Key{Name: "review"})
		assert("別の回答")
		if len(c.inputs) != 0 {
			t.Fatal("opening, closing or typing sent a decision")
		}
		key(Key{Name: "up"}, Key{Name: "enter"})
		if len(c.inputs) != 0 {
			t.Fatal("plain Enter answered a legacy question")
		}
		key(Key{Name: "enter", CtrlEnter: true})
		if len(c.inputs) != 1 || c.inputs[0].Kind != inbox.InputExternal || c.inputs[0].AnswerTo != "" {
			t.Fatalf("unexpected wire reply: %+v", c.inputs)
		}
		var text string
		if err := json.Unmarshal(c.inputs[0].Payload, &text); err != nil || !strings.Contains(text, "main に入れてよい") || !strings.HasSuffix(text, "\n保留する") || strings.Contains(text, "気になる点") {
			t.Fatal(text, err)
		}
		key(Key{Name: "review"})
		if strings.Contains(out.text(), "別の回答を入力") || strings.Contains(out.text(), "要確認 1件") {
			t.Fatal("accepted decision reopened")
		}
	})
}

func TestReviewLegacyUsesCanonicalQuestionsOnly(t *testing.T) {
	m := NewModel("s")
	c := conversationFixture("【要確認】回答済み", "報告\n【要確認】見出し例", "例： 【要確認】を付けます。")
	v := c.view
	appendItem := func(kind sessionstore.ItemKind, data any) {
		v.History.Items = append(v.History.Items, host.HistoryItem{Sequence: sessionstore.Sequence(len(v.History.Items) + 1), Kind: kind, Data: data})
	}
	apply := func(want int) {
		t.Helper()
		v.Revision++
		if err := m.apply(v); err != nil {
			t.Fatal(err)
		}
		if got := m.Snapshot().Questions; len(got) != want {
			t.Fatalf("revision %d, questions: %+v", v.Revision, got)
		}
	}
	appendItem(sessionstore.ItemModelResponse, sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Phase: "analysis", Text: "【要確認】内部の分析"}},
		{Type: llm.ItemMessage, ParentCallID: "nested", Data: llm.Message{Role: llm.RoleAssistant, Text: "【要確認】子の記録"}},
	}}})
	apply(0)
	appendItem(sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: &sessionstore.Reply{Text: "【要確認】" + mergeQuestion}})
	apply(1)
	apply(1)
	appendItem(sessionstore.ItemInput, inbox.Input{Kind: inbox.InputExternal, Payload: []byte(`"返答"`)})
	apply(0)
	appendItem(sessionstore.ItemModelResponse, sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "【要確認】次は？"}},
	}}})
	apply(1)
	v.QuestionsSupported = true
	apply(0)
}

// A bare historical heading is not enough information for an answer. Do
// not scan old history or promote it when the user scrolls back.
func TestReviewLegacyHeadingOutsideTail(t *testing.T) {
	c := lazyFixture(historyPageItems + 1)
	c.view.History.Items[0].Data = sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "【要確認】" + mergeQuestion}},
	}}}
	c.view.HistoryState = &host.HistoryState{Attention: []string{firstLine(mergeQuestion)}}
	v, err := c.InspectBefore(t.Context(), "s", 0, historyPageItems)
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel("s")
	if err = m.seedTail(v); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if i > 0 {
			if err = m.LoadOlder(t.Context(), c); err != nil {
				t.Fatal(err)
			}
		}
		s := m.Snapshot()
		var r reviewState
		var u UIState
		r.sync(s, &u, true)
		if len(s.Questions) > 0 || r.open() || !strings.Contains(plainRows(attentionBand(s, u, layout{width: 120})), "↑ 会話で確認") || c.backwards != i+1 {
			t.Fatalf("unexpected historical review: %+v, reads: %d", s.Questions, c.backwards)
		}
	}
}
