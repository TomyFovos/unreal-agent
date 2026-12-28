package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestReviewHeaderAndLegacyAttention(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.Version, u.Viewer.Version = 1, 1
	u.cache = &bodyCache{}
	s.ID = "日本語 F8"
	s.Permissions = permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Pending: []permission.Pending{{ID: "one"}}}
	s.Entries = []Entry{{Role: "agent", Text: "【要確認】入力をお願いします"}}
	before := RenderFrame(s, u, 120, 24)
	if !strings.Contains(frameText(before), "承認待ち 1件") {
		t.Fatal(frameText(before))
	}
	u.Review = &reviewView{Badge: "? 承認待ち 1件  F8"}
	f := RenderFrame(s, u, 120, 24)
	if strings.Count(frameText(f), "承認待ち") != 1 || !strings.Contains(frameText(f), "↑ 会話で確認") {
		t.Fatal("old host question or badge lost", frameText(f))
	}
	u.Input, u.Cursor = "草稿", len("草稿")
	if cached, ok := u.cache.inputFrame(s, u, 120, 24); !ok || cached.ReviewHit == nil || !strings.Contains(frameText(cached), "草稿") {
		t.Fatal("closed review disabled input cache or lost badge")
	}
	s.QuestionsSupported = true
	u.Review.Badge = "! 確認待ち 2件  F8"
	for _, width := range []int{120, 60, 35, 20} {
		f = RenderFrame(s, u, width, 24)
		bounds(t, f, width, 24)
		title := f.Lines[0]
		start := strings.Index(title, "確認待ち")
		if start < 0 || strings.Contains(frameText(f), "↑ 会話で確認") || f.ReviewHit == nil {
			t.Fatal(frameText(f))
		}
		x := uniseg.StringWidth(title[:start]) + 1
		for _, at := range []int{x, x + 1, uniseg.StringWidth(title[:strings.LastIndex(title, "F8")]) + 2} {
			if kind, _ := f.ReviewHit(at, 1); kind != "badge" {
				t.Fatalf("missed badge at %d: %q", at, title)
			}
		}
		if kind, _ := f.ReviewHit(x, 2); kind != "" {
			t.Fatal("badge extends past header")
		}
		if width == 120 {
			if kind, _ := f.ReviewHit(10, 1); kind != "" {
				t.Fatal("session name became clickable")
			}
		}
	}
	u.Review = &reviewView{}
	after := RenderFrame(s, u, 120, 24)
	if after.ReviewHit != nil || strings.Contains(after.Lines[0], "確認待ち") {
		t.Fatal("dismissed badge is stale")
	}
}

func TestReviewDialogGeometryAndInput(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.Version, u.Viewer.Version = 1, 1
	u.cache = &bodyCache{}
	u.Input = "未送信の下書き"
	u.Cursor = len(u.Input)
	r := &reviewView{Badge: "! 要確認 1件  F8", Title: "!  要確認", Body: "マージしても良いですか？", Options: []string{"今はしない", "はい", "別の回答を入力"}}
	u.Review = r
	before := RenderFrame(s, u, 120, 24)
	r.Open = true
	f := RenderFrame(s, u, 120, 24)
	if f.ReviewHit == nil || !f.HideCursor || !strings.Contains(f.Lines[8], "Esc 閉じる   Ctrl+Enter 送信") || !strings.Contains(f.Lines[10], r.Body) {
		t.Fatal(frameText(f))
	}
	for _, hit := range []struct {
		x, y int
		kind string
		i    int
	}{{1, 1, "outside", 0}, {27, 8, "", 0}, {70, 9, "close", 0}, {87, 9, "confirm", 0}, {28, 13, "option", 0}, {58, 14, "option", 1}, {93, 15, "option", 2}, {94, 15, "", 0}, {95, 15, "outside", 0}} {
		if k, i := f.ReviewHit(hit.x, hit.y); k != hit.kind || i != hit.i {
			t.Fatalf("hit at %d,%d = %s %d: %s", hit.x, hit.y, k, i, frameText(f))
		}
	}
	e := &Editor{}
	e.replace("待ってください")
	r.Selection, r.Input = 2, e
	f = RenderFrame(s, u, 120, 24)
	if f.HideCursor || f.CursorY != 14 || f.CursorX != 31+uniseg.StringWidth(e.Text()) || !strings.Contains(f.Lines[f.CursorY], e.Text()) {
		t.Fatal("editor cursor", f.CursorX, f.CursorY, frameText(f))
	}
	e.replace(strings.Repeat("長い行👩🏽‍💻é", 100) + "末尾")
	f = RenderFrame(s, u, 120, 24)
	if f.CursorX > 91 || !strings.Contains(f.Lines[f.CursorY], "末尾") {
		t.Fatal("lost end of input", frameText(f))
	}
	r.Open = false
	after := RenderFrame(s, u, 120, 24)
	if frameText(before) != frameText(after) || before.CursorX != after.CursorX || before.CursorY != after.CursorY {
		t.Fatal("background changed", frameText(after))
	}
}

func TestReviewScrollListAndSmallSizes(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	r := &reviewView{Open: true, Title: "! 要確認", Body: strings.Repeat("何を確認しますか？\n", 40) + "本文の末尾", Input: &Editor{}}
	u.Review = r
	first := RenderFrame(s, u, 48, 12)
	if first.ReviewBodyHeight < 1 || first.ReviewBodyHeight+first.ReviewMaxOffset != 41 || first.ReviewMaxOffset <= 0 || !strings.Contains(frameText(first), "↓") {
		t.Fatal(frameText(first))
	}
	r.Offset = first.ReviewMaxOffset
	last := RenderFrame(s, u, 48, 12)
	if !strings.Contains(frameText(last), "本文の末尾") || last.CursorY != first.CursorY || last.HideCursor {
		t.Fatal(frameText(last))
	}
	for _, w := range []int{0, 1, 2, 3, 5, 8, 12, 18, 20, 24, 30, 48, 60, 120, 160} {
		for _, h := range []int{0, 1, 2, 3, 4, 5, 6, 10, 24} {
			bounds(t, RenderFrame(s, u, w, h), w, h)
		}
	}
	r = &reviewView{Open: true, List: true, Title: "確認待ち 30件", Selection: 29}
	for i := 1; i <= 30; i++ {
		r.Options = append(r.Options, fmt.Sprintf("要確認  質問%d", i))
	}
	u.Review = r
	f := RenderFrame(s, u, 80, 12)
	if !strings.Contains(frameText(f), "Enter 開く") || !strings.Contains(frameText(f), "質問30") || !f.HideCursor {
		t.Fatal(frameText(f))
	}
	k, i := f.ReviewHit(40, 12)
	if k != "option" || i != 29 {
		t.Fatal("list index", k, i)
	}
}

func TestReviewBackdropAndApprovalDock(t *testing.T) {
	row := textLine("AB漢第三DE", normal)
	before := row.plain()
	merged := reviewOverlay(row, textLine("1234", normal), 3)
	if merged.plain() != "AB 1234 DE" || row.plain() != before || row[0].style.fg&modalDim != 0 {
		t.Fatalf("split a glyph or mutated cache: %q", merged.plain())
	}
	s, u := idleSnapshot(), plainUI()
	u.Theme = Theme{Depth: ColorTrue, Hyperlinks: true}
	s.Entries = []Entry{{Role: "agent", Text: "https://example.org"}}
	u.Review = &reviewView{Open: true, Title: "! 要確認", Body: "text", Options: []string{"確認"}}
	f := RenderFrame(s, u, 120, 24)
	if len(f.links) != 0 || strings.Contains(frameText(f), "\x1b]8;") || !strings.Contains(frameText(f), "38;2;94;94;94") || !strings.Contains(frameText(f), "48;2;50;49;53") {
		t.Fatal(frameText(f))
	}
	u.Review = &reviewView{Badge: "? 承認待ち 1件  F8"}
	u.Picker = operationPermissionConfirmation(s, permission.Pending{Tool: "bash", Scope: "go test ./...", CanRemember: true})
	f = RenderFrame(s, u, 120, 24)
	content := sgrRE.ReplaceAllString(frameText(f), "")
	for _, want := range []string{"Bash を許可しますか？", "Esc 閉じる   Enter 確定", "go test ./...", "今回だけ許可", "今後も許可", "拒否", "/permissions で再確認"} {
		if !strings.Contains(content, want) {
			t.Fatalf("missing %s: %s", want, content)
		}
	}
	if !strings.Contains(frameText(f), "48;2;50;49;53") || strings.Count(content, "Esc 閉じる") != 1 {
		t.Fatal(frameText(f))
	}
}

func TestReviewMultilineAnswer(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	e := &Editor{}
	e.replace("先頭\n\n回答👩🏽‍💻\n")
	r := &reviewView{Open: true, Title: "!  要確認", Body: "確認しますか？", Options: []string{"はい", "別の回答を入力"}, Selection: 1, Input: e}
	u.Review = r
	f := RenderFrame(s, u, 120, 24)
	if f.HideCursor || !strings.Contains(frameText(f), "Enter 改行   Ctrl+Enter 送信") || f.CursorY < 3 || !strings.Contains(f.Lines[f.CursorY-3], "先頭") || !strings.Contains(f.Lines[f.CursorY-1], "回答👩🏽‍💻") {
		t.Fatal("multiline answer or instructions missing", frameText(f))
	}
	for i := 0; i < 4; i++ {
		if kind, index := f.ReviewHit(f.CursorX+1, f.CursorY+1-i); kind != "option" || index != 1 {
			t.Fatalf("answer row %d: %q %d", i, kind, index)
		}
	}
	for i, row := range f.Lines {
		if pos := strings.Index(row, "Enter 改行"); pos >= 0 {
			if kind, _ := f.ReviewHit(uniseg.StringWidth(row[:pos])+1, i+1); kind != "" {
				t.Fatalf("newline hint triggers %s", kind)
			}
		}
	}
	e.replace(strings.Repeat("複数行\n", 30) + "末尾")
	for _, w := range []int{1, 7, 28, 45, 100} {
		for _, h := range []int{1, 4, 9, 18, 33} {
			frame := RenderFrame(s, u, w, h)
			bounds(t, frame, w, h)
			if frame.HideCursor != (frame.Width == 0) || w >= 28 && !strings.Contains(frame.Lines[frame.CursorY], "末尾") {
				t.Fatalf("size %dx%d, cursor %d,%d: %s", w, h, frame.CursorX, frame.CursorY, frameText(frame))
			}
		}
	}
}
