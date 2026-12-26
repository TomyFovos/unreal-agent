package tui

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func backgroundTextUI(parent session.ID) UIState {
	u := plainUI()
	for i, id := range []session.ID{"child-a", "child-b"} {
		u.Viewer.Rows = append(u.Viewer.Rows, viewer.Row{ID: id, ParentID: parent, CreatedAt: time.Unix(int64(i), 0)})
	}
	return u
}

func inOrder(t *testing.T, got string, wants ...string) {
	t.Helper()
	last := -1
	for _, want := range wants {
		i := strings.Index(got[last+1:], want)
		if i < 0 {
			t.Fatalf("missing/out-of-order %q:\n%s", want, got)
		}
		last += 1 + i + len(want) - 1
	}
}

// The main agent's text stays in the chat in a turn that a child's message
// started, also after the user writes during that turn. Its own tool runs
// and the children's messages still fold into the background line, and a
// child dispatch stays as a chip, as in a turn the user started (12/05).
func TestMainAgentTextShowsInBackgroundTurns(t *testing.T) {
	s := idleSnapshot()
	u := backgroundTextUI(s.ID)
	bash := func(turn session.TurnID, command string) Entry {
		return Entry{Role: "agent", TurnID: turn, Calls: []Receipt{{Name: "claude_code", Target: "Bash " + command, Status: operation.StatusCompleted}}}
	}
	s.Entries = []Entry{
		{Role: "you", Text: "認証のテストを任せて"},
		{Role: "agent", TurnID: "t1", Text: "実装統括に渡しました。"},
		{Role: "peer", PeerID: "child-a", PeerKind: "ended", Text: "child-a の完了報告"},
		bash("t2", "subagent show child-a"),
		{Role: "agent", TurnID: "t2", Calls: []Receipt{{Name: "SubagentStart", Target: "次の子", Status: operation.StatusCompleted}}},
		{Role: "agent", TurnID: "t2", Text: "子の報告を受け入れました。\n次の作業を始めます。"},
		{Role: "you", Text: "なぜ今1本なのか"},
		{Role: "peer", PeerID: "child-b", PeerKind: "message", Text: "child-b の質問"},
		bash("t2", "subagent list"),
		{Role: "agent", TurnID: "t2", Text: "少ない主な原因は、週の枠が残り少ないことです。\n残りは明日戻ります。"},
	}
	got := chatText(s, u, 120)
	inOrder(t, got,
		"▎ 認証のテストを任せて", "● 実装統括に渡しました。",
		"┄ 裏の作業  1ターン · ツール1回 · 報告 [A]",
		"SubagentStart 次の子",
		"  子の報告を受け入れました。\n  次の作業を始めます。",
		"▎ なぜ今1本なのか",
		"┄ 裏の作業  1ターン · ツール1回 · 報告 [B]",
		"● 少ない主な原因は、週の枠が残り少ないことです。\n  残りは明日戻ります。")
	for _, hidden := range []string{"subagent", "Bash", "child-a の完了報告", "child-b の質問"} {
		if strings.Contains(got, hidden) {
			t.Fatalf("folded detail %q shown:\n%s", hidden, got)
		}
	}
}

// Chat folds work between user inputs; /copy still returns the messages.
// A page includes the Host's contiguous run crossing its start, but not
// runs hidden behind older, unloaded replies.
func TestBackgroundTextAgreesAcrossChatCopyAndHostPages(t *testing.T) {
	t.Parallel()
	client, through, _ := copySessionFixture(t, func(add func(sessionstore.ItemKind, any)) {
		inputs, calls := 0, 0
		input := func(kind inbox.InputKind, payload any) {
			inputs++
			raw, _ := json.Marshal(payload)
			add(sessionstore.ItemInput, inbox.Input{ID: inbox.ID(fmt.Sprint(inputs)), Kind: kind, Payload: raw})
		}
		peer := func(sender, kind, text string) {
			input(inbox.InputPeer, inbox.PeerMessage{Version: 1, Sender: sender, Target: "copy-bench", Handle: "h-" + sender, Kind: kind, Text: text})
		}
		// The store keeps one response per turn. Statuses only move the
		// receipts' states, so the fixture leaves them out.
		var turn session.TurnID
		turns := 0
		respond := func(text string, tools ...string) {
			previous := turn
			turns++
			turn = session.TurnID(fmt.Sprint("turn-", turns))
			add(sessionstore.ItemTurn, session.Turn{ID: turn, PreviousTurnID: previous, Type: session.TurnRegular})
			r := llm.Response{}
			if text != "" {
				r.Output = append(r.Output, llm.Item{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: text}})
			}
			for _, name := range tools {
				calls++
				r.Output = append(r.Output, llm.Item{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: fmt.Sprint("call-", calls), Name: name, Arguments: `{}`}})
			}
			add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: turn, Response: r})
		}
		input(inbox.InputExternal, "認証のテストを任せて")
		respond("", "Read")
		respond("実装統括に渡しました。", "SubagentStart")
		peer("child-a", "ready", "準備できました")
		peer("child-a", "progress", "child-a の進捗")
		peer("child-a", "ended", "child-a の完了報告")
		respond("", "Bash")
		respond("子の報告を受け入れました。", "Bash", "Read")
		input(inbox.InputExternal, "なぜ今1本なのか")
		peer("child-b", "message", "child-b の質問")
		respond("", "Bash")
		respond("少ない主な原因は、週の枠が残り少ないことです。")
		peer("child-b", "ended", "child-b の完了報告")
		respond("", "Bash", "Bash")
		respond("【報告】終わりました。")
	})
	owner := client.owner
	view, err := owner.Inspect(0, int(through))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(view.History.Items); n != int(through) || view.History.Items[n-1].Sequence != through {
		t.Fatalf("the Host changed the fixture: %d items, want %d", n, through)
	}
	full := NewModel(owner.ID)
	if err = full.apply(view); err != nil {
		t.Fatal(err)
	}
	u := backgroundTextUI(owner.ID)
	chat := chatText(full.Snapshot(), u, 120)
	private := []string{"準備できました", "child-a の進捗", "child-a の完了報告", "child-b の質問", "child-b の完了報告"}
	inOrder(t, chat,
		"▎ 認証のテストを任せて", "▷ 裏の作業  3ターン · ツール4回 · 報告 [A]", "● 実装統括に渡しました。", "SubagentStart",
		"● 子の報告を受け入れました。",
		"▎ なぜ今1本なのか", "▷ 裏の作業  2ターン · ツール3回 · 報告 [B]", "● 少ない主な原因は、週の枠が残り少ないことです。",
		"● 【報告】終わりました。")
	for _, hidden := range append([]string{"Bash", "Read"}, private...) {
		if strings.Contains(chat, hidden) {
			t.Fatalf("folded detail %q shown:\n%s", hidden, chat)
		}
	}
	choices, err := CopyChoices(t.Context(), client, owner.ID, through)
	if err != nil {
		t.Fatal(err)
	}
	copied, err := CopyMessagesText(t.Context(), client, owner.ID, choices)
	if err != nil {
		t.Fatal(err)
	}
	inOrder(t, copied, "認証のテストを任せて", "実装統括に渡しました。", "子の報告を受け入れました。", "なぜ今1本なのか", "少ない主な原因は、週の枠が残り少ないことです。", "【報告】終わりました。")
	for _, hidden := range private {
		if strings.Contains(copied, hidden) {
			t.Fatalf("copied %q:\n%s", hidden, copied)
		}
	}
	folded := func(text string) []string {
		var rows []string
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, "裏の作業") {
				// A prefix from an older page has no loaded details. Compare
				// the full summary independently of its disclosure control.
				rows = append(rows, strings.Replace(line, "▷ 裏の作業", "┄ 裏の作業", 1))
			}
		}
		return rows
	}
	if len(folded(chat)) != 2 {
		t.Fatal(chat)
	}
	for first := sessionstore.Sequence(2); first <= through; first++ {
		page, err := owner.InspectBefore(through+1, int(through-first+1))
		if err != nil {
			t.Fatal(err)
		}
		tail := NewModel(owner.ID)
		if err = tail.seedTail(page); err != nil {
			t.Fatal(err)
		}
		got := folded(chatText(tail.Snapshot(), u, 120))
		// Reconstruct the complete crossing run from canonical entries
		// independently of the Host's prefix bookkeeping.
		expected := full.Snapshot()
		begin := 0
		for i, e := range expected.Entries {
			if e.Sequence >= first {
				break
			}
			if e.Role == "you" || e.Role == "agent" && e.Text != "" {
				begin = i + 1
			}
		}
		expected.Entries = expected.Entries[begin:]
		want := folded(chatText(expected, u, 120))
		if !slices.Equal(got, want) {
			t.Fatalf("page from %d (prefix %+v):\n%q\nwant\n%q", first, page.History.WorkPrefix, got, want)
		}
	}
}
