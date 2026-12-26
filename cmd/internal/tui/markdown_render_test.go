package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const markdownRenderExampleTable = `| 項目 | 説明 | 状態 |
|:---|:---:|---:|
| 描画 | 全角の文字を含む長めの説明文で、列が収まらない場合を確かめるための行 | 済み |
| copy | 元の Markdown | 未 |`

// Two benchmark rows from the table-layout example in DESIGN-markdown-rendering-20261128.md.
const markdownRenderBenchmarkTable = `| Benchmark | 1 | 2 | 3 | 4 | 5 | 6 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| RenderFrameLargeSession | 7742/13427/37 | 10278/14252/39 | 11929/14572/40 | 10766/14499/39 | 11921/14837/40 | 8939/13846/38 |
| RenderFrameLargeSessionKeyInput | 34891/70098/192 | 33831/70118/192 | 33695/70066/192 | 29831/70157/192 | 32364/70081/192 | 33355/70072/192 |`

// The two complete source examples from DESIGN-markdown-rendering-20261128.md,
// in order: the recommended Split view, then the three-way comparison.
const markdownRenderSample1 = "## 表とコードの直し\n" +
	"**3件**を直しました。`wrapLine()` の字下げと表の幅です。\n\n" +
	"- 表：全角の幅で列をそろえる\n" +
	"  - 収まらないときは列の中で折り返し、それでも無理なら縦に並べる\n" +
	"- コード：長い行は折り返して `↪` を付ける\n\n" +
	markdownRenderExampleTable + "\n\n" +
	"```go\n" +
	"fmt.Println(\"とても長い行です。端末の幅を超えたときに折り返すか、はみ出すかを確かめるための行です。\")\n" +
	"```"

const markdownRenderSample2 = "## 変更点\n" +
	"**3件**を直しました。`wrapLine()` の字下げと表の幅です。\n\n" +
	"- 表：全角の幅で列をそろえる\n" +
	"  - 収まらないときは縦に並べる\n" +
	"- コード：長い行は折り返す\n\n" +
	"| 項目 | 状態 |\n" +
	"|---|---|\n" +
	"| 表 | 済み |\n" +
	"| コード | 未 |\n\n" +
	"> 注意：`/copy` は元の Markdown をコピーする。\n\n" +
	"```go\n" +
	"fmt.Println(\"こんにちは\")\n" +
	"```"

func markdownGoldenSGR(params, text string) string {
	return "\x1b[" + params + "m" + text + "\x1b[0m"
}

func TestMarkdownRenderExamples(t *testing.T) {
	for _, sample := range []struct {
		name, source, heading, nested, lastBullet string
	}{
		{"sample1", markdownRenderSample1, "表とコードの直し", "収まらないときは列の中で折り返し、それでも無理なら縦に並べる", "コード：長い行は折り返して "},
		{"sample2", markdownRenderSample2, "変更点", "収まらないときは縦に並べる", "コード：長い行は折り返す"},
	} {
		for _, width := range []int{78, 100, 117} {
			for _, mode := range []struct {
				name  string
				theme Theme
			}{
				{"color", Theme{Depth: ColorTrue}},
				{"NO_COLOR", Theme{Depth: ColorTrue, NoColor: true}},
				{"Plain", Theme{Plain: true}},
				{"ASCII", Theme{ASCII: true}},
			} {
				t.Run(fmt.Sprintf("%s/%d/%s", sample.name, width, mode.name), func(t *testing.T) {
					sgr := markdownGoldenSGR
					heading, bold, inline := sgr("1", sample.heading), sgr("1", "3件"), sgr("36", "wrapLine()")
					bullet, nested, quote, seam := "• ", "  ◦ ", sgr("2", "│ "), "↪"
					copyCode, arrow := sgr("36", "/copy"), sgr("36", "↪")
					fenceOpen, fenceClose := sgr("2", "go"), ""
					if mode.theme.ASCII {
						bullet, nested, quote, seam = "- ", "  * ", sgr("2", "| "), ">"
					}
					if mode.theme.NoColor {
						inline, copyCode, arrow = "`wrapLine()`", "`/copy`", "`↪`"
						fenceOpen, fenceClose = sgr("2", "```go"), sgr("2", "```")
					}
					if mode.theme.Plain {
						heading, bold, inline = "## "+sample.heading, "**3件**", "`wrapLine()`"
						bullet, nested, quote, copyCode, arrow = "- ", "  - ", "> ", "`/copy`", "`↪`"
						fenceOpen, fenceClose = "```go", "```"
					}
					want := []string{
						heading, bold + "を直しました。" + inline + " の字下げと表の幅です。", "",
						bullet + "表：全角の幅で列をそろえる", nested + sample.nested, bullet + sample.lastBullet,
					}
					var code []string
					if sample.name == "sample1" {
						want[5] += arrow + " を付ける" // ASCII must not substitute this authored arrow.
						want = append(want, "")
						want = append(want, markdownGoldenExampleTable(width, mode.theme)...)
						want = append(want, "")
						switch width {
						case 78:
							code = []string{`fmt.Println("とても長い行です。端末の幅を超えたときに折り返すか、はみ出すかを`, `確かめるための行です。")`}
						case 100:
							code = []string{`fmt.Println("とても長い行です。端末の幅を超えたときに折り返すか、はみ出すかを確かめるための行です。"`, `)`}
						case 117:
							code = []string{`fmt.Println("とても長い行です。端末の幅を超えたときに折り返すか、はみ出すかを確かめるための行です。")`}
						}
					} else {
						want = append(want, "")
						if mode.theme.Plain {
							want = append(want, "| 項目 | 状態 |", "|---|---|", "| 表 | 済み |", "| コード | 未 |")
						} else {
							rail := markdownGoldenTableRail(mode.theme)
							want = append(want, sgr("1", "項目")+"  "+rail+sgr("1", "状態"),
								markdownGoldenTableRule(mode.theme, "───────┼─────"), "表    "+rail+"済み", "コード"+rail+"未")
						}
						want = append(want, "", quote+"注意："+copyCode+" は元の Markdown をコピーする。", "")
						code = []string{`fmt.Println("こんにちは")`}
					}
					want = append(want, fenceOpen)
					seamAt := -1
					if len(code) > 1 {
						seamAt = len(want) + 1
					}
					for _, part := range code {
						if !mode.theme.NoColor && !mode.theme.Plain {
							part = sgr("36", part)
						}
						want = append(want, part)
					}
					if fenceClose != "" {
						want = append(want, fenceClose)
					}
					checkMarkdownRenderRows(t, sample.source, width, mode.theme, want, seamAt, seam)
				})
			}
		}
	}
}

func TestMarkdownRenderAdditionalDecorations(t *testing.T) {
	const source = `# One
## Two
### Three
#### Four
##### Five
###### Six


**注意:**この行は*斜体*と~~削除~~と***強調***、snake_case_name。

> > 入れ子

1. first
2. second
10. tenth

- first
  - second
    - third

---`
	const width = 78
	sgr := markdownGoldenSGR
	for _, mode := range []struct {
		name                      string
		theme                     Theme
		quote, bullet, ruleSymbol string
	}{
		{"color", Theme{}, "│ │ ", "    ▪ third", "─"},
		{"NO_COLOR", Theme{NoColor: true}, "│ │ ", "    ▪ third", "─"},
		{"ASCII", Theme{ASCII: true}, "| | ", "    + third", "-"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			first, second := "• first", "  ◦ second"
			if mode.theme.ASCII {
				first, second = "- first", "  * second"
			}
			want := []string{
				sgr("1;4", "One"), sgr("1", "Two"), sgr("1;3", "Three"),
				sgr("3", "Four"), sgr("3", "Five"), sgr("3", "Six"), "",
				sgr("1", "注意:") + "この行は" + sgr("3", "斜体") + "と" + sgr("9", "削除") + "と" + sgr("1;3", "強調") + "、snake_case_name。", "",
				sgr("2", mode.quote) + "入れ子", "",
				" 1. first", " 2. second", "10. tenth", "",
				first, second, mode.bullet, "",
				sgr("2", strings.Repeat(mode.ruleSymbol, width)),
			}
			checkMarkdownRenderRows(t, source, width, mode.theme, want, -1, "")
		})
	}
}

func TestMarkdownRenderWrapsHeadingAndNestedItems(t *testing.T) {
	const width = 78
	chars := strings.Repeat("猫", 40)
	source := "## " + chars + "\n\n- parent\n  - " + chars + "\n" +
		"    - [x] checked\n      - fourth\n\n```go extra-info\nx := 1\n```"
	sgr := markdownGoldenSGR
	want := []string{
		sgr("1", strings.Repeat("猫", 39)), sgr("1", "猫"), "",
		"• parent", "  ◦ " + strings.Repeat("猫", 37), "    猫猫猫",
		"    ▪ [x] checked", "      • fourth", "",
		sgr("2", "go"), sgr("36", "x := 1"),
	}
	checkMarkdownRenderRows(t, source, width, Theme{Depth: ColorTrue}, want, -1, "")
}

func TestMarkdownRenderModeCacheMatchesFreshFrames(t *testing.T) {
	const width, height = 120, 40
	s, u := idleSnapshot(), UIState{View: ViewSplit, Now: time.Unix(100, 0), cache: &bodyCache{}}
	s.Version, u.Viewer.Version = 1, 1 // Exercise reusable render and conversation caches.
	s.Entries = []Entry{{Role: "agent", Text: markdownRenderSample1}}
	for _, mode := range []struct {
		name   string
		theme  Theme
		inline string
		bullet string
	}{
		{"color", Theme{}, "wrapLine()", "•"},
		{"NO_COLOR", Theme{NoColor: true}, "`wrapLine()`", "•"},
		{"Plain", Theme{Plain: true}, "`wrapLine()`", "-"},
		{"ASCII", Theme{ASCII: true}, "wrapLine()", "-"},
		{"color_restored", Theme{}, "wrapLine()", "•"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			u.Theme = mode.theme
			frame := cachedFrameOracle(t, s, u, width, height)
			y := frame.ConversationY
			want := "  " + mode.bullet + " 表：全角の幅で列をそろえる"
			if prose, bullet := sgrRE.ReplaceAllString(frame.Lines[y+1], ""), sgrRE.ReplaceAllString(frame.Lines[y+3], ""); !strings.Contains(prose, "。"+mode.inline+" の字下げ") || strings.TrimRight(bullet, " ") != want {
				t.Fatalf("wrong mode: prose %q, bullet %q (want inline %q, bullet %q)", prose, bullet, mode.inline, want)
			}
		})
	}
}

func checkMarkdownRenderRows(t *testing.T, text string, width int, theme Theme, want []string, seamAt int, seam string) {
	t.Helper()
	body := entryBody(Entry{Role: "agent", Text: text}, width, theme)
	if len(body) != len(want) {
		got := make([]string, len(body))
		for i, row := range body {
			got[i] = row.text.paint(theme)
		}
		t.Fatalf("got %d rows, want %d\ngot:  %q\nwant: %q", len(body), len(want), got, want)
	}
	l := layout{main: width + 2}
	for i, row := range body {
		if got := row.text.paint(theme); got != want[i] {
			t.Errorf("body row %d: got %q, want %q", i+1, got, want[i])
		}
		wantSeam, gutter := "", "  "
		if i == seamAt {
			wantSeam, gutter = seam, seam+" "
		}
		if row.seam != wantSeam || row.text.width() > width {
			t.Errorf("body row %d: seam %q, want %q; width %d (maximum %d)", i+1, row.seam, wantSeam, row.text.width(), width)
		}
		marked := l.row(displayRow{content: row.text, role: "agent", seam: row.seam})
		wantMarked := gutter + sgrRE.ReplaceAllString(want[i], "")
		if got := marked.plain(); got != wantMarked {
			t.Errorf("marked row %d: got %q, want %q", i+1, got, wantMarked)
		}
		if i == seamAt && !theme.Plain && !theme.NoColor {
			// Like the code itself, the continuation mark uses ANSI cyan
			// even in truecolor; it occupies the gutter, not the body.
			if got, want := marked.paint(theme), markdownGoldenSGR("36", wantMarked); got != want {
				t.Errorf("code continuation row %d: got %q, want %q", i+1, got, want)
			}
		}
	}
}
