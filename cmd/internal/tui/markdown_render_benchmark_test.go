package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// A synthetic rendering report: each message has a unique body, with prose
// and links plus a rotating list, table, fenced code, or quoted note.
func markdownBenchmarkSection(i int) string {
	topics := [...]struct{ title, result string }{
		{"履歴の読み込み", "古い会話を読み込んでも、同じ発言が二重に並ばないことを確認しました。表示の先頭では、追加の履歴が残っているか分かります。"},
		{"全角文字の折り返し", "日本語の長い段落に Latin identifiers が混ざる箇所を比較しました。幅の境界で日本語の文字が欠けず、続きの行に移ります。"},
		{"配色の切り替え", "配色を変更したあとも本文の文字列は変わりません。強調と見出しの見え方は、新しい端末設定に合わせて切り替わります。"},
		{"狭い画面での表", "画面を細くすると長いセルは折り返し、列を維持できない場合は縦に並びます。広げ直すと表の見出しと各行の位置がそろいます。"},
		{"コードの字下げ", "長いコード行を含む例を用意しました。先頭の空白を維持しながら折り返すため、行の続きと新しいコード行を区別できます。"},
		{"リンクの表示", "本文中のリンクは端末が対応していればラベルから開けます。表示幅が不足する場合も、ラベルの文字を途中で捨てません。"},
		{"スクロール位置", "会話の途中まで戻ってから画面幅を変更しました。行数は変わりますが、上端に出ていた発言から読み続けられます。"},
		{"生成中の下書き", "生成中の本文は最後の段落が終わるまで待たずに表示します。時計だけの更新と本文が伸びる更新は別々に確認します。"},
		{"確定後の再描画", "生成が終わると下書きは履歴の発言に置き換わります。見出しや箇条書きの折り返し方は、確定の前後で一致します。"},
	}
	topic := topics[i%len(topics)]
	text := fmt.Sprintf("## %d. %s\n\n**確認結果:** %s `RenderFrame` の比較手順は [検証記録](https://example.com/render/checks/%d) を参照してください。\n\n", i+1, topic.title, topic.result, i+1)
	switch i % 4 {
	case 0:
		return text + "- 最初に現在の画面を記録する。\n- 幅を変えて、読みかけの発言を探す。\n  - 収まらない項目は `wrapLine` の結果と比較する。\n- 元の幅に戻して **表示位置** がずれないことを確認する。\n"
	case 1:
		return text + "| 対象 | 見るところ | 結果 |\n| :--- | :--- | ---: |\n| 日本語と **Latin** | 文字幅を数え直してセルの境界がそろうか | 済み |\n| 長いパス | `cmd/internal/tui/render.go` が列内で折り返すか | 要再確認 |\n"
	case 2:
		return text + "```go\nframe := RenderFrame(snapshot, ui, width, height)\nfmt.Printf(\"本文の開始行: %d, 表示行: %d, 折り返しを含む合計行: %d\\n\", frame.ConversationY, frame.ConversationHeight, frame.ConversationRows)\n```\n"
	default:
		return text + "> **注意:** 時計だけが変わった場合は、本文を描き直す必要はありません。\n> 生成中の発言が伸びたときは、画面の更新結果を確認します。\n\n実行時の補足: https://example.com/render/notes\n"
	}
}

var benchmarkMarkdownRows []displayRow

func BenchmarkMarkdownRelayout(b *testing.B) {
	for _, count := range []int{200, 1024} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			s := idleSnapshot()
			s.Version = 1
			s.Entries = make([]Entry, count)
			s.Entries[0] = Entry{Role: "agent", Text: markdownRenderSample1, Sequence: 1}
			for i := 1; i < count; i++ {
				s.Entries[i] = Entry{Role: "agent", Text: markdownBenchmarkSection(i - 1), Sequence: sessionstore.Sequence(i + 1)}
			}
			u := UIState{Theme: Theme{Depth: ColorTrue, Hyperlinks: true}, Now: time.Unix(1800000000, 0), cache: &bodyCache{}}
			u.Viewer.Version = 1
			u.index = u.cache.prepare(s, u)
			narrow, wide := layout{text: 78, main: 80}, layout{text: 120, main: 122}
			benchmarkMarkdownRows = u.cache.conversationRows(s, u, narrow)
			b.ReportAllocs()
			for b.Loop() {
				// Every iteration uses a different body width from the last frame.
				benchmarkMarkdownRows = u.cache.conversationRows(s, u, wide)
				narrow, wide = wide, narrow
			}
		})
	}
}

func BenchmarkStreamingDraft(b *testing.B) {
	const width, height = 123, 48 // Wide terminal with a centered Chat column.
	const tail = "## まとめ\n\n末尾の確認："
	const suffix = "更新を表示しました。"
	var draft strings.Builder
	for i := 0; draft.Len()+len(tail) < 20_000; i++ {
		draft.WriteString(markdownBenchmarkSection(i))
		draft.WriteByte('\n')
	}
	draft.WriteString(tail)
	before := host.Progress{Mode: "streaming", Text: draft.String()}
	after := before
	s := idleSnapshot()
	s.Entries = []Entry{
		{Role: "agent", Text: markdownRenderSample1, Sequence: 1},
		{Role: "you", Text: "表示の検証結果をまとめてください。", Sequence: 2},
	}
	u := UIState{View: ViewChat, Theme: Theme{Depth: ColorTrue, Hyperlinks: true}, Now: time.Unix(1800000000, 0), cache: &bodyCache{}}
	u.Viewer.Version = 1
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		// Restore the previous draft without discarding the canonical caches.
		s.Version++
		s.Revision++
		s.Progress = &before
		RenderFrame(s, u, width, height)
		// Progress events advance Version even when canonical entries and clock stay fixed.
		s.Version++
		s.Revision++
		s.Progress = &after
		b.StartTimer()
		after.Text = before.Text + suffix
		benchmarkFrame = RenderFrame(s, u, width, height)
	}
	if !strings.Contains(strings.Join(benchmarkFrame.Lines, "\n"), suffix) {
		b.Fatal("appended draft text is not visible in the rendered frame")
	}
}
