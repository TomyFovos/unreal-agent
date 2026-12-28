package tui

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestReviewDecoder(t *testing.T) {
	for _, seq := range []string{"\x1b[19~", "\x1b[57371;129u", "\x1b[19;129~"} {
		var d Decoder
		if len(d.Feed([]byte(seq[:2]))) != 0 {
			t.Fatal("partial sequence")
		}
		keys := d.Feed([]byte(seq[2:]))
		if len(keys) != 1 || keys[0].Name != "review" {
			t.Errorf("%q: %v", seq, keys)
		}
	}
	var d Decoder
	keys := d.Feed([]byte("\x1b[200~\x1b[19~\x1b[201~\x1b[57371;1:3u"))
	if len(keys) > 0 {
		t.Fatalf("paste or release opened review: %+v", keys)
	}
}

const mergeQuestion = "この修正をマージしても良いですか？\n1. 今はマージしない\n2. マージしてよい"

func TestReviewAnswerAcrossMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newFake()
		c.view.QuestionsSupported = true
		c.view.Questions = []host.Question{{ID: "merge", Text: mergeQuestion}}
		out, key := commandSession(t, Config{Client: c})
		check := func(text string) {
			t.Helper()
			if !strings.Contains(out.text(), text) {
				t.Fatalf("missing %q\n%s", text, out.text())
			}
		}
		check("別の回答を入力")
		esc, f8, enter, down := Key{Name: "escape"}, Key{Name: "review"}, Key{Name: "enter"}, Key{Name: "down"}
		key(down, down, Key{Text: "レビュー後に", Paste: true}, esc)
		check("要確認")
		key(Key{Text: "ログを先に見て"}, enter)
		check("要確認")
		key(Key{Text: "会話の下書き"}, f8)
		check("レビュー後に")
		key(enter, Key{Text: "確認します"}, Key{Name: "enter", CtrlEnter: true})
		check("会話の下書き")
		if len(c.inputs) != 2 || c.inputs[0].AnswerTo != "" || c.inputs[1].AnswerTo != "merge" || c.inputs[1].Kind != inbox.InputExternal {
			t.Fatalf("answer attribution: %+v", c.inputs)
		}
		var got string
		if err := json.Unmarshal(c.inputs[1].Payload, &got); err != nil || !strings.Contains(got, "マージ") || !strings.HasSuffix(got, "レビュー後に\n確認します") {
			t.Fatal(got, err)
		}
		if strings.Contains(out.text(), "要確認 1件") {
			t.Fatal("already accepted")
		}
	})
}

func TestReviewOpenDuringTypingAndStaleDecision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newFake()
		c.view.QuestionsSupported = true
		out, key := commandSession(t, Config{Client: c})
		update := func(q ...host.Question) {
			c.mu.Lock()
			c.view.Revision++
			rev := c.view.Revision
			c.view.Questions = q
			c.mu.Unlock()
			c.events <- host.Event{Generation: "g", Revision: rev}
			synctest.Wait()
		}
		a, b := host.Question{ID: "a", Text: mergeQuestion}, host.Question{ID: "b", Text: "次の確認事項は？"}
		key(Key{Text: "未完成の下書き"})
		update(a)
		if strings.Contains(out.text(), "マージしてよい") || !strings.Contains(out.text(), "要確認") {
			t.Fatal(out.text())
		}
		key(Key{Name: "review"}, Key{Name: "down"})
		update(a, b)
		if !strings.Contains(out.text(), "マージしてよい") {
			t.Fatal("new request replaced active question")
		}
		update(b)
		if strings.Contains(out.text(), "次の確認事項は？") || strings.Contains(out.text(), "別の回答を入力") {
			t.Fatalf("transferred focus: %s", out.text())
		}
		key(Key{Name: "enter"})
		if len(c.inputs) != 0 || !strings.Contains(out.text(), "未完成の下書き") {
			t.Fatal("stale answer submitted or draft lost")
		}
		key(Key{Name: "review"}, Key{Name: "enter"})
		if !strings.Contains(out.text(), b.Text) || len(c.inputs) != 0 {
			t.Fatal("blank answer submitted")
		}
		key(Key{Text: "/stop", Paste: true}, Key{Name: "enter", CtrlEnter: true})
		if len(c.inputs) != 1 || c.inputs[0].Kind != inbox.InputExternal || c.inputs[0].AnswerTo != "b" {
			t.Fatal("answer treated as control")
		}
	})
}

func TestReviewPreservesPickerAndSeparatesPermission(t *testing.T) {
	s := Snapshot{QuestionsSupported: true, Questions: []host.Question{{ID: "q", Text: mergeQuestion}}, Generation: "gen", Running: true, Connected: true,
		Permissions: permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Pending: []permission.Pending{{ID: "op", Tool: "Bash", Scope: "go test"}}}}
	var r reviewState
	orig := &Picker{Kind: "model", Selection: 4}
	u := UIState{Picker: orig}
	f := Frame{ReviewHit: func(x, y int) (string, int) {
		if y == 1 {
			return "badge", 0
		}
		return "outside", 0
	}}
	run := func(k Key) *inbox.Input {
		t.Helper()
		ok, answer := r.key(s, &u, f, k)
		if !ok {
			t.Fatal("unhandled input")
		}
		r.sync(s, &u, false)
		return answer
	}
	r.sync(s, &u, false)
	if r.open() {
		t.Fatal("interrupted picker")
	}
	badge := Key{Name: "workclick", MouseX: 8, MouseY: 1}
	run(badge)
	if !u.Review.List || len(u.Review.Options) != 2 {
		t.Fatalf("mixed queue: %+v", u.Review)
	}
	run(Key{Name: "enter"})
	run(Key{Name: "down"})
	run(Key{Name: "workclick", MouseX: 1, MouseY: 6})
	if r.open() || u.Picker != orig {
		t.Fatal("outside click must only dismiss")
	}
	run(badge)
	run(Key{Name: "enter"})
	if got := run(Key{Name: "enter"}); got != nil || !r.open() {
		t.Fatal("plain Enter answered a selected option")
	}
	answer := run(Key{Name: "enter", CtrlEnter: true})
	if answer == nil || answer.AnswerTo != "q" || !strings.Contains(string(answer.Payload), "マージしてよい") || u.Picker != orig || u.Picker.Selection != 4 {
		t.Fatalf("reply: %+v, picker: %+v", answer, u.Picker)
	}
	s.Questions = nil
	r.sync(s, &u, false)
	if run(badge) != nil || u.Picker.Kind != "permission-once" || u.Picker.permissionSelection.operation.ID != "op" || u.Review.Open {
		t.Fatal("approval not in bottom picker")
	}
	u.Picker = nil
	r.sync(s, &u, false)
	if u.Picker != orig || u.Picker.Selection != 4 {
		t.Fatal("lost settings")
	}
}

func TestReviewQuestionSurvivesFailedSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newFake()
		c.view.QuestionsSupported = true
		c.view.Questions = []host.Question{{ID: "q", Text: "どこに保存しますか？"}}
		c.failSubmit = true
		out, key := commandSession(t, Config{Client: c})
		key(Key{Text: "結果フォルダー"}, Key{Name: "enter", CtrlEnter: true}, Key{Name: "review"})
		if !strings.Contains(out.text(), "結果フォルダー") || len(c.inputs) != 1 {
			t.Fatal(out.text())
		}
		key(Key{Name: "escape"}, Key{Text: "/retry"}, Key{Name: "enter"})
		if len(c.inputs) != 2 || c.inputs[0].ID != c.inputs[1].ID || c.inputs[1].AnswerTo != "q" {
			t.Fatalf("retry: %+v", c.inputs)
		}
	})
}

func TestReviewPendingRequestsDoNotStealFocus(t *testing.T) {
	a := permission.Pending{ID: "a", Tool: "Write", Scope: "one"}
	b := permission.Pending{ID: "b", Tool: "Write", Scope: "two"}
	s := Snapshot{Generation: "g", Connected: true, Running: true, QuestionsSupported: true,
		Permissions: permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Pending: []permission.Pending{a, b}}}
	var r reviewState
	var u UIState
	refresh := func() { r.sync(s, &u, u.Picker == nil && u.Sheet == nil) }
	press := func(name string) {
		t.Helper()
		if handled, answer := r.key(s, &u, Frame{}, Key{Name: name}); !handled || answer != nil {
			t.Fatal("unexpected input", name)
		}
		refresh()
	}
	refresh()
	if u.Picker == nil || u.Picker.permissionSelection.operation != a {
		t.Fatal("first request missing")
	}
	press("review")
	if u.Picker != nil || r.open() {
		t.Fatal("F8 should dismiss")
	}
	press("review")
	press("down")
	press("enter")
	if u.Picker == nil || u.Picker.permissionSelection.operation != b {
		t.Fatal("wrong request")
	}
	u.Picker.Selection = 1 // deny
	press("review")
	press("review")
	if !r.list || r.index != 1 {
		t.Fatal("lost queue selection")
	}
	press("enter")
	if u.Picker == nil || u.Picker.Selection != 1 {
		t.Fatal("lost operation selection")
	}
	u.Picker = nil // Escape
	refresh()
	if u.Picker != nil || r.open() {
		t.Fatal("first request took focus again")
	}

	s.Permissions.Pending = []permission.Pending{a}
	refresh()
	if len(r.positions) != 0 {
		t.Fatal("selection retained after request disappeared")
	}
	old := &Sheet{Title: "ヘルプ", Offset: 4}
	u.Sheet = old
	refresh()
	press("review")
	if u.Sheet != nil || u.Picker == nil {
		t.Fatal("help intercepted permission input")
	}
	press("review")
	if u.Sheet != old || u.Picker != nil {
		t.Fatal("lost previous sheet")
	}

	u.Sheet = nil
	u.Picker = &Picker{Kind: "file"}
	press("review")
	press("review")
	if u.Picker != nil {
		t.Fatal("restored a stale file search")
	}
	s.Permissions.Pending = nil
	refresh()
	s.Questions = []host.Question{{ID: "question", Text: mergeQuestion}}
	refresh()
	s.Permissions.Pending = []permission.Pending{a}
	refresh()
	press("escape")
	if u.Picker != nil || r.open() || !strings.Contains(u.Review.Badge, "2件") {
		t.Fatal("approval took focus after dismissing question")
	}
}

// Feed byte sequences as a terminal would, including split reports and a
// release. Only an explicit submit chord may answer a question.
func TestReviewAnswerKeys(t *testing.T) {
	for _, send := range []string{"\x1b[13;133u", "\x1b[27;5;13~", "\x1b[106;5u", "\n"} {
		s := Snapshot{Generation: "g", Connected: true, Running: true, QuestionsSupported: true,
			Questions: []host.Question{{ID: "answer", Text: "補足は？"}}}
		var r reviewState
		var u UIState
		r.sync(s, &u, true)
		var decoder Decoder
		var inputs []inbox.Input
		feed := func(raw string) {
			t.Helper()
			for i := range len(raw) {
				for _, k := range decoder.Feed([]byte{raw[i]}) {
					ok, in := r.key(s, &u, Frame{}, k)
					if !ok {
						t.Fatalf("key escaped question: %+v", k)
					}
					if in != nil {
						inputs = append(inputs, *in)
					}
				}
			}
		}
		feed(send) // Blank answers are not sent.
		feed("上\\\r下\x1b[13;129u続き\x1b[13;133:3u")
		feed("\x1b[200~\r\n貼付\r\n本文\x1b[201~")
		const text = "上\\\n下\n続き\n貼付\n本文"
		if len(inputs) != 0 || !r.open() || r.active.input.Expanded() != text {
			t.Fatalf("Enter, release or paste submitted an answer: %+v", inputs)
		}
		feed("\\")
		feed(send)
		var payload string
		if len(inputs) != 1 || r.open() || inputs[0].AnswerTo != "answer" || json.Unmarshal(inputs[0].Payload, &payload) != nil || !strings.HasSuffix(payload, "\n"+text+"\\") {
			t.Fatalf("submit %q: %+v %q", send, inputs, payload)
		}
	}
}
