package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
)

const reviewMarkdownSample = "署名方法は次の案でよいですか？\n\n" +
	"|署名|推奨|理由|\n|---|---|---|\n" +
	"|配布|ZIP に署名|受け取った側が、登録した公開鍵を使って配布物を検証できます。追加のサービスは不要で、同じ手順をすべての製品で使えます。|\n" +
	"|方針|鍵を分ける|配布用の鍵とは別に管理します。|\n\n" +
	"## 今回の範囲\n- **確認事項** と `sample.zip`\n- [手順](https://example.org/guide)"

func TestReviewMarkdownPage(t *testing.T) {
	u, s := plainUI(), idleSnapshot()
	u.Theme = Theme{Depth: ColorTrue, Hyperlinks: true}
	r := &reviewView{Open: true, Title: "!  要確認", Body: reviewMarkdownSample, Input: &Editor{}, page: &reviewPage{}}
	u.Review = r
	f := RenderFrame(s, u, 208, 46)
	raw := frameText(f)
	got := sgrRE.ReplaceAllString(raw, "")
	for _, want := range []string{"署名", " │ ", "推奨", "理由", "┼", "今回の範囲", "• 確認事項", "sample.zip", "手順 (https://example.org/guide)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"## ", "**", "|---|", "[手順](", "`sample.zip`", "\x1b]8;"} {
		if strings.Contains(raw, unwanted) {
			t.Fatalf("unexpected %q:\n%s", unwanted, raw)
		}
	}
	regular := style{fg: stateMain, bg: modalBase}
	bold := regular
	bold.bold = true
	if !strings.Contains(raw, u.Theme.sgr(regular)+"署名方法") || !strings.Contains(raw, u.Theme.sgr(bold)+"今回の範囲") || !strings.Contains(raw, u.Theme.sgr(bold)+"確認事項") {
		t.Fatal("lost Markdown contrast", raw)
	}
	if len(f.links) != 0 || f.ReviewMaxOffset != 0 {
		t.Fatal("link activation or unnecessary scroll")
	}
	wide, rows := r.questionPage(f.Width, u.Theme)
	if wide <= chatReadingColumns || wide >= f.Width || rows[0].text[0].style != normal {
		t.Fatal("width or cache mutation", wide)
	}
	r.Input.replace("返答")
	_, again := r.questionPage(f.Width, u.Theme)
	if &again[0] != &rows[0] {
		t.Fatal("typing invalidated the question layout")
	}
	narrow, wrapped := r.questionPage(48, u.Theme)
	if narrow > 45 || len(wrapped) <= len(rows) {
		t.Fatal("resize did not reflow the table")
	}
	u.Theme.Plain = true
	if plain := frameText(RenderFrame(s, u, 208, 46)); !strings.Contains(plain, "|---|") || !strings.Contains(plain, "**確認事項**") {
		t.Fatal(plain)
	}
	r.Body = "再開しますか？"
	if w, short := r.questionPage(208, u.Theme); w != 68 || len(short) != 1 || short[0].text.plain() != r.Body {
		t.Fatal("compact question changed")
	}
}

func TestReviewMarkdownScrollAndResize(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.Theme = Theme{NoColor: true}
	s.Generation, s.Running, s.Connected, s.QuestionsSupported = "g", true, true, true
	s.Questions = []host.Question{{ID: "q", Text: strings.Repeat(reviewMarkdownSample+"\n\n", 7) + "本文末尾"}}
	var state reviewState
	state.sync(s, &u, true)
	if state.active == nil || !state.active.free() {
		t.Fatal("expected free answer")
	}
	state.active.input.replace("未送信")
	draw := func(w, h int) Frame {
		f := RenderFrame(s, u, w, h)
		for i := range f.Lines {
			f.Lines[i] = sgrRE.ReplaceAllString(f.Lines[i], "")
		}
		bounds(t, f, w, h)
		if f.HideCursor || !strings.Contains(f.Lines[f.CursorY], "未送信") {
			t.Fatal("answer missing", frameText(f))
		}
		return f
	}
	first := draw(208, 30)
	if first.ReviewMaxOffset == 0 || !strings.Contains(frameText(first), fmt.Sprintf("PgUp/PgDn  1-%d/", first.ReviewBodyHeight)) {
		t.Fatal(frameText(first))
	}
	f := first
	for _, key := range []string{"wheeldown", "pageup", "pagedown", "pagedown", "pagedown", "pagedown", "pagedown", "pagedown"} {
		if ok, input := state.key(s, &u, f, Key{Name: key}); !ok || input != nil {
			t.Fatal("unexpected answer")
		}
		state.sync(s, &u, false)
		f = draw(208, 30)
		if f.CursorY != first.CursorY || f.CursorX != first.CursorX {
			t.Fatal("editor moved")
		}
		if key == "wheeldown" && u.Review.Offset != 3 {
			t.Fatal("wheel did not scroll")
		}
	}
	if !strings.Contains(frameText(f), "本文末尾") || state.active.input.Text() != "未送信" {
		t.Fatal(frameText(f))
	}
	for _, width := range []int{39, 69, 98, 120, 208, 330} {
		for _, height := range []int{7, 15, 16, 25, 60} {
			draw(width, height)
		}
	}
	state.close()
	if state.page.rows != nil {
		t.Fatal("closed question retained its rendering")
	}
}

func TestReviewManyChoicesLeaveSpaceForBody(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	r := &reviewView{Open: true, Title: "!  要確認", Body: strings.Repeat("確認文\n", 50), Selection: 19, Input: &Editor{}}
	u.Review = r
	for i := range 20 {
		r.Options = append(r.Options, fmt.Sprintf("選択肢%d", i))
	}
	r.Input.replace("回答\n二行目")
	f := RenderFrame(s, u, 120, 24)
	if f.ReviewBodyHeight < 6 || f.HideCursor || !strings.Contains(f.Lines[f.CursorY], "二行目") {
		t.Fatal(frameText(f))
	}
	if k, index := f.ReviewHit(f.CursorX+1, f.CursorY+1); k != "option" || index != 19 {
		t.Fatal(k, index)
	}
}

func TestReviewHeightPreservesVisibleBody(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.Review = &reviewView{Open: true, Title: "!  要確認", Body: strings.Repeat("確認文\n", 60), Input: &Editor{}}
	previous := 0
	for height := 6; height <= 48; height++ {
		f := RenderFrame(s, u, 106, height)
		bounds(t, f, 106, height)
		if f.ReviewBodyHeight < previous {
			t.Fatalf("height %d: body shrank from %d to %d rows", height, previous, f.ReviewBodyHeight)
		}
		previous = f.ReviewBodyHeight
	}
}
