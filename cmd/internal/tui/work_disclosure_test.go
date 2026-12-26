package tui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestWorkDisclosureSetting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "display.json")
	d := startDisplay(t, Config{DisplayFile: path}, Snapshot{})
	if _, err := d.state.setModelName(path, "model", "別名"); err != nil {
		t.Fatal(err)
	}
	d.press("end", "up", "enter")
	if d.page != "work-history" || d.picker.Selection != 0 {
		t.Fatal(d.page, d.picker)
	}
	d.press("down", "enter")
	got := loadDisplay(path)
	if got.invalid != "" || !got.config.HideWorkHistory || got.name("model") != "別名" {
		t.Fatalf("hidden state: %+v", got)
	}
	d.press("enter")
	if d.picker.Selection != 1 {
		t.Fatal("missing saved selection")
	}
	d.press("up", "enter")
	got = loadDisplay(path)
	if got.invalid != "" || got.config.HideWorkHistory || got.config.Version != 1 || got.name("model") != "別名" {
		t.Fatalf("restored state: %+v", got)
	}
}

func TestWorkDisclosureSelective(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.cache = &bodyCache{}
	u.Viewer.Version = 1
	s.Version = 1
	s.Entries = []Entry{
		{Role: "you", Sequence: 1, Text: "確認して"},
		{Role: "agent", Sequence: 2, Calls: []Receipt{{Name: "Bash", Target: "initial.go", Status: operation.StatusCompleted}}},
		{Role: "agent", Sequence: 3, Text: "一次確認が完了しました"},
		{Role: "you", Sequence: 4, Text: "次も確認して"},
		{Role: "peer", Sequence: 5, PeerID: "private-id", PeerKind: "progress", Text: "状態を復元"},
		{Role: "agent", Sequence: 6, Text: "続けています", Calls: []Receipt{{Name: "Read", Target: "next.go", Status: operation.StatusCompleted}, {Name: "SubagentStart", Target: "dispatch"}}},
		{Role: "error", Code: "user_message", Sequence: 7, Text: "要確認"},
	}
	draw := func() string { return frameText(RenderFrame(s, u, 120, 34)) }
	if text := draw(); strings.Count(text, "裏の作業") != 2 || strings.Contains(text, "initial.go") || strings.Contains(text, "状態を復元") {
		t.Fatal(text)
	}
	if !u.toggleWork(5) {
		t.Fatal("missing group")
	}
	opened := draw()
	if strings.Contains(opened, "initial.go") || !strings.Contains(opened, "next.go") || !strings.Contains(opened, "状態を復元") || strings.Contains(opened, "private-id") || strings.Count(opened, "dispatch") != 1 || strings.Count(opened, "続けています") != 1 {
		t.Fatal(opened)
	}
	u.Viewer.Version++
	u.Now = u.Now.Add(time.Second)
	if got := draw(); !strings.Contains(got, "next.go") || strings.Count(got, "dispatch") != 1 {
		t.Fatal(got)
	}
	if !u.toggleWork(2) {
		t.Fatal("missing first group")
	}
	if got := draw(); !strings.Contains(got, "initial.go") || !strings.Contains(got, "next.go") {
		t.Fatal(got)
	}
	u.toggleWork(5)
	if got := draw(); strings.Contains(got, "next.go") || !strings.Contains(got, "initial.go") {
		t.Fatal(got)
	}
	u.splitConfig.HideWorkHistory = true
	if got := draw(); strings.Contains(got, "裏の作業") || strings.Contains(got, "initial.go") || !strings.Contains(got, "続けています") || !strings.Contains(got, "要確認") || strings.Contains(got, "dispatch") {
		t.Fatal(got)
	}
	u.ToolDetails = true
	if got := draw(); !strings.Contains(got, "initial.go") || !strings.Contains(got, "next.go") || strings.Contains(got, "状態を復元") {
		t.Fatal(got)
	}
	u.ToolDetails = false
	u.splitConfig.HideWorkHistory = false
	u.toggleWork(2)
	s.Entries[4].Text = "Authorization: Bearer sk-abcdef1234567890abcdef1234567890"
	s.Version++
	u.toggleWork(5)
	if got := draw(); strings.Contains(got, "abcdef") {
		t.Fatal("unredacted peer content")
	}
	if len(s.Entries[5].Calls) != 2 || s.Entries[5].Calls[0].Target != "next.go" {
		t.Fatal("modified canonical entries")
	}
}

func TestWorkDisclosureDecoderAndScreen(t *testing.T) {
	d := &Decoder{}
	keys := d.Feed([]byte("\x07\x1b[103;5u\x1b[<0;4;5M\x1b[<0;4;5m\x1b[<4;4;5M\x1b[<2;4;5M\x1b[200~\x1b[<0;4;5M\x1b[201~"))
	if len(keys) != 3 || keys[0].Name != "workpicker" || keys[1].Name != "workpicker" || keys[2].Name != "workclick" || keys[2].MouseX != 4 || keys[2].MouseY != 5 {
		t.Fatal(keys)
	}
	s, u := idleSnapshot(), plainUI()
	u.View = ViewSplit
	u.cache = &bodyCache{}
	s.Entries = []Entry{{Role: "agent", Sequence: 1, Calls: []Receipt{{Name: "Read", Target: "source.go"}}}, {Role: "you", Sequence: 2, Text: "次の依頼"}, {Role: "peer", Sequence: 3, PeerID: "agent", PeerKind: "message", Text: "update"}}
	f := RenderFrame(s, u, 160, 24)
	p := u.workPicker(f)
	if p == nil || len(p.workRows) != 2 || p.workRows[0] != 3 || p.workRows[1] != 1 {
		t.Fatal(p)
	}
	k := Key{Name: "workclick", MouseX: 4, MouseY: f.ConversationY + 1}
	if got := u.workClick(f, k); got != 1 {
		t.Fatalf("hit=%d view=%s", got, frameText(f))
	}
	for _, bad := range []Key{{MouseX: f.ConversationWidth + 1, MouseY: k.MouseY}, {MouseX: 1, MouseY: k.MouseY + 1}, {MouseX: 1, MouseY: f.ConversationY}, {MouseX: 1, MouseY: k.MouseY, Paste: true}, {MouseX: 1, MouseY: f.Height - 2}} {
		if u.workClick(f, bad) != 0 {
			t.Fatalf("misdirected click: %+v", bad)
		}
	}
	u.Picker = &Picker{Kind: "permission-once"}
	if u.workClick(f, k) != 0 || u.workPicker(f) != nil {
		t.Fatal("click reached history through an approval")
	}
	u.Picker = nil
	s.Version++
	s.Entries = s.Entries[1:]
	_ = RenderFrame(s, u, 160, 24)
	if u.toggleWork(p.workRows[1]) {
		t.Fatal("old selection toggled a different group")
	}
}

func TestWorkDisclosureLiveRun(t *testing.T) {
	f := newFake()
	f.view.History.Items = toolDetailsItems(claudeCall("call-0", "Bash", "command", "echo one"))
	keys, out, done := make(chan Key, 16), &screenObserver{}, make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true}, Size: func() (int, int) { return 120, 30 }})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "裏の作業") })
	keys <- Key{Text: "未送信"}
	keys <- Key{Name: "workpicker"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "開く") })
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "echo one") })
	for i, row := range strings.Split(out.text(), "\n") {
		if strings.Contains(row, "裏の作業") {
			keys <- Key{Name: "workclick", MouseY: i + 1, MouseX: 4}
			break
		}
	}
	waitFor(t, func() bool {
		return !strings.Contains(out.text(), "echo one") && strings.Contains(out.text(), "裏の作業")
	})
	if !strings.Contains(out.text(), "未送信") {
		t.Fatal(out.text())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inputs) != 0 {
		t.Fatal("disclosure submitted input")
	}
}

func TestWorkDisclosureLongGroup(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.cache = &bodyCache{}
	for seq := sessionstore.Sequence(1); seq <= 80; seq++ {
		s.Entries = append(s.Entries, Entry{Role: "agent", Sequence: seq, Calls: []Receipt{{Name: "Bash", Target: "main.go"}}})
	}
	f := RenderFrame(s, u, 100, 24)
	if !u.toggleWork(1) {
		t.Fatal(frameText(f))
	}
	f = RenderFrame(s, u, 100, 24)
	u.Scroll = u.revealedScroll(f, 1)
	if got := frameText(RenderFrame(s, u, 100, 24)); !strings.Contains(got, "裏の作業") || !strings.Contains(got, "main.go") {
		t.Fatal(got)
	}
}

// Exercise the real renderer at the Split threshold with a user question
// received while a child and the main agent are both working.
func TestWorkDisclosureScene(t *testing.T) {
	s, u := idleSnapshot(), childUI(1)
	u.View = ViewSplit
	u.cache = &bodyCache{}
	s.Version, u.Viewer.Version = 1, 1
	u.Viewer.Rows[1].Label = "再開時の一覧への反映"
	s.Entries = []Entry{
		{Role: "you", Sequence: 1, Text: "再開したエージェントが画面に戻らない原因を調べて。"},
		{Role: "agent", Sequence: 2, Calls: []Receipt{{Name: "claude_code", Target: "Read cmd/internal/tui/render.go", Status: operation.StatusCompleted}}},
		{Role: "agent", Sequence: 3, Text: "再開の記録を確認しました。"},
		{Role: "you", Sequence: 4, Text: "前の会話は残っている？"},
		{Role: "peer", Sequence: 5, PeerKind: "progress", PeerID: "child-0000", Text: "再開直後の一覧を検証中です。"},
		{Role: "agent", Sequence: 6, Text: "はい。再開前の会話も記録に残っています。"},
	}
	draw := func(name string) Frame {
		f := RenderFrame(s, u, 120, 24)
		bounds(t, f, 120, 24)
		t.Logf("%s\n%s", name, frameText(f))
		return f
	}
	f := draw("default")
	if !strings.Contains(frameText(f), "報告 [A] 再開時の一覧への反映") || !strings.Contains(frameText(f), "ファイルの確認　render.go") || strings.Contains(frameText(f), "cmd/internal/") {
		t.Fatal(frameText(f))
	}
	u.Picker = u.workPicker(f)
	if u.Picker == nil || len(u.Picker.Options) != 2 {
		t.Fatal(u.Picker)
	}
	p := draw("ctrl-g")
	if !strings.Contains(frameText(p), "開く") {
		t.Fatal(frameText(p))
	}
	u.Picker = nil
	u.toggleWork(2)
	d := draw("expanded")
	if !strings.Contains(frameText(d), "Read cmd/internal/tui/render.go") || strings.Contains(frameText(d), "再開直後") {
		t.Fatal(frameText(d))
	}
	u.splitConfig.HideWorkHistory = true
	h := draw("hidden")
	if strings.Contains(frameText(h), "render.go") || strings.Contains(frameText(h), "報告 [A]") || !strings.Contains(frameText(h), "再開前の会話") {
		t.Fatal(frameText(h))
	}
	u.splitConfig.HideWorkHistory = false
	u.Viewer.Rows[1].Label = "表示更新"
	u.Viewer.Version++
	if text := frameText(RenderFrame(s, u, 120, 24)); !strings.Contains(text, "報告 [A] 表示更新") {
		t.Fatal("stale work title", text)
	}
}

func TestWorkDisclosureCenteredHitAndMarkers(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.Entries = []Entry{{Role: "agent", Sequence: 1, Calls: []Receipt{{Name: "Read", Target: "sample.go"}}}, {Role: "agent", Sequence: 2, Text: "結果"}}
	u.cache = &bodyCache{}
	s.Version, u.Viewer.Version = 1, 1
	for _, tc := range []struct {
		view        ViewMode
		width, left int
	}{{ViewChat, 120, 16}, {ViewChat, 201, 57}, {ViewChat, 80, 0}, {ViewSplit, 160, 0}, {ViewSplit, 119, 16}} {
		u.View = tc.view
		for _, mark := range []string{"▷", "▽"} {
			f := RenderFrame(s, u, tc.width, 24)
			if f.ConversationX != tc.left || !strings.HasPrefix(f.Lines[f.ConversationY], strings.Repeat(" ", tc.left+2)+mark+" ") {
				t.Fatalf("%+v %s: %s", tc, mark, frameText(f))
			}
			p := u.workPicker(f)
			if p == nil || len(p.Options) != 1 || !strings.Contains(p.Options[0], mark) {
				t.Fatalf("%+v: %+v", tc, p)
			}
			click := func(x int) sessionstore.Sequence { return u.workClick(f, Key{MouseX: x, MouseY: f.ConversationY + 1}) }
			if click(tc.left) != 0 || click(tc.left+3) != 1 || click(tc.left+f.ConversationWidth+1) != 0 {
				t.Fatal("misaligned work hit", tc)
			}
			y := f.ConversationY + 1
			if !f.overHistory(1, y) || f.overHistory(tc.width, y) != (f.View == ViewChat) || f.overHistory(1, f.ConversationY) || f.overHistory(1, f.ConversationY+f.ConversationHeight+1) {
				t.Fatalf("history wheel area: %+v", tc)
			}
			if !u.toggleWork(1) {
				t.Fatal("cannot toggle")
			}
		}
	}
	u.View = ViewChat
	u.Theme.ASCII = true
	for _, mark := range []string{">", "v"} {
		f := RenderFrame(s, u, 80, 24)
		if !strings.HasPrefix(f.Lines[f.ConversationY], "  "+mark+" ") {
			t.Fatal(f.Lines)
		}
		u.toggleWork(1)
	}
}

func TestSplitKeepsOneMainProgressIndicator(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.Progress = &host.Progress{Mode: "streaming"}
	s.Version, u.Viewer.Version = 1, 1
	u.cache = &bodyCache{}
	u.View = ViewSplit
	for _, width := range []int{150, 119, 150} {
		f := RenderFrame(s, u, width, 26)
		got := frameText(f)
		if strings.Count(got, "考え中") != 1 || !strings.Contains(got, u.Theme.spinner(u.Now.UnixMilli())+" 考え中") {
			t.Fatalf("width %d: %s", width, got)
		}
		if f.View == ViewSplit && !strings.Contains(f.Lines[f.OrchestrationY], "考え中") {
			t.Fatal(got)
		}
	}
}

func TestLiveDisclosureKeepsItsHitArea(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.TailBackground = true
	s.Entries = []Entry{{Role: "agent", Sequence: 1, Calls: []Receipt{{Name: "Read", Target: "sample.go"}}}}
	s.Progress = &host.Progress{Mode: "streaming"}
	s.Version, u.Viewer.Version = 1, 1
	u.cache = &bodyCache{}
	u.View = ViewChat
	for _, mark := range []string{"▷", "▽"} {
		f := RenderFrame(s, u, 120, 24)
		line := f.Lines[f.ConversationY]
		if !strings.HasPrefix(line, strings.Repeat(" ", f.ConversationX)+u.Theme.spinner(u.Now.UnixMilli())+" "+mark+" ") {
			t.Fatal(line)
		}
		right := textLine(line, normal).width()
		hit := func(x int) sessionstore.Sequence { return u.workClick(f, Key{MouseX: x, MouseY: f.ConversationY + 1}) }
		if hit(right) != 1 || hit(right+1) != 0 || hit(f.ConversationX+3) != 1 {
			t.Fatal("moving hit target", line)
		}
		u.toggleWork(1)
	}
}

func TestWorkDisclosureInterleavedReplies(t *testing.T) {
	s := idleSnapshot()
	u := backgroundTextUI(s.ID)
	u.View, u.cache = ViewSplit, &bodyCache{}
	s.Version, u.Viewer.Version = 1, 1
	s.Entries = []Entry{
		{Role: "you", Sequence: 1, Text: "調査して"},
		{Role: "agent", Sequence: 2, TurnID: "a", Calls: []Receipt{{Name: "Read", Target: "before.go", Status: operation.StatusCompleted}}},
		{Role: "agent", Sequence: 3, Text: "【報告】最初の結果"},
		{Role: "peer", Sequence: 4, PeerID: "child-a", PeerKind: "progress", Text: "進捗の内訳"},
		{Role: "agent", Sequence: 5, TurnID: "a", Text: "【要確認】次へ進めますか", Calls: []Receipt{
			{Name: "Bash", Target: "inspect.sh", Status: operation.StatusCompleted},
			{Name: "SubagentStart", Target: "dispatch", Status: operation.StatusCompleted},
		}},
	}
	draw := func() Frame { return RenderFrame(s, u, 160, 36) }
	check := func(f Frame, expanded bool, summary string) {
		t.Helper()
		text := frameText(f)
		if strings.Count(text, "裏の作業") != 1 || !strings.Contains(text, summary) {
			t.Fatal(text)
		}
		for _, item := range []string{"【報告】最初の結果", "【要確認】次へ進めますか", "dispatch"} {
			if strings.Count(text, item) != 1 {
				t.Fatalf("expected one %s: %s", item, text)
			}
		}
		for _, item := range []string{"before.go", "進捗の内訳", "inspect.sh"} {
			if n := strings.Count(text, item); expanded && n != 1 || !expanded && n != 0 {
				t.Fatalf("expanded=%t count %s=%d: %s", expanded, item, n, text)
			}
		}
		p := u.workPicker(f)
		if p == nil || len(p.workRows) != 1 || p.workRows[0] != 2 {
			t.Fatal("expected one stable keyboard target", p)
		}
	}
	first := draw()
	check(first, false, "▷ 裏の作業  1ターン · ツール2回 · 報告 [A]")
	for i, line := range first.Lines {
		if strings.Contains(line, "裏の作業") {
			seq := u.workClick(first, Key{MouseX: first.ConversationX + 4, MouseY: i + 1})
			if seq != 2 || !u.toggleWork(seq) {
				t.Fatalf("wrong click target %d", seq)
			}
			break
		}
	}
	check(draw(), true, "▽ 裏の作業  1ターン · ツール2回 · 報告 [A]")
	s.Entries = append(s.Entries,
		Entry{Role: "peer", Sequence: 6, PeerID: "child-a", PeerKind: "ended", Text: "完了の内訳"},
		Entry{Role: "agent", Sequence: 7, TurnID: "b", Calls: []Receipt{{Name: "Read", Target: "after.go", Status: operation.StatusCompleted}}},
		Entry{Role: "agent", Sequence: 8, Text: "最終結果"})
	s.Version++
	expanded := draw()
	check(expanded, true, "▽ 裏の作業  2ターン · ツール3回 · 報告 [A]")
	inOrder(t, frameText(expanded), "before.go", "【報告】最初の結果", "進捗の内訳", "inspect.sh", "【要確認】次へ進めますか", "dispatch", "完了の内訳", "after.go", "最終結果")
	if !u.toggleWork(2) {
		t.Fatal("lost disclosure after live append")
	}
	closed := draw()
	check(closed, false, "▷ 裏の作業  2ターン · ツール3回 · 報告 [A]")
	if text := frameText(closed); strings.Contains(text, "完了の内訳") || strings.Contains(text, "after.go") || strings.Count(text, "最終結果") != 1 {
		t.Fatal(text)
	}
}
