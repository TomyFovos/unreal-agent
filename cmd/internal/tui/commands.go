package tui

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type commandArguments uint8

const (
	noArguments commandArguments = iota
	optionalArguments
	requiredArguments
)

type commandCandidate struct {
	Name, Usage, Description string
	Args                     commandArguments
}

var commandCatalog = []commandCandidate{
	{"/stop", "/stop", "停止する対象を選ぶ", noArguments},
	{"/stop sub", "/stop sub", "子の作業を停止（メインは継続）", noArguments},
	{"/stop main", "/stop main", "メインの作業だけを中断", noArguments},
	{"/stop main+sub", "/stop main+sub", "メインと子の作業を中断", noArguments},
	{"/stop session", "/stop session", "会話全体を停止（/resume で再開可能）", noArguments},
	{"/stop now", "/stop now", "hard stop this session", noArguments},
	{"/stop idle", "/stop idle", "stop when the agent is idle", noArguments},
	{"/resume", "/resume", "会話を再開", noArguments},
	{"/retry", "/retry", "resend the last uncertain input safely", noArguments},
	{"/detach", "/detach", "実行を続けたまま画面を閉じる", noArguments},
	{"/login manual", "/login manual", "モデル ID を手動で追加", noArguments},
	{"/login help", "/login help", "手動ログインの手順", noArguments},
	{"/login", "/login", "ログイン・API キー変更・接続先追加", noArguments},
	{"/children", "/children", "how to select a child", noArguments},
	{"/child", "/child ID", "focus a child agent", requiredArguments},
	{"/child-history", "/child-history [after] [limit]", "load a page of its history", optionalArguments},
	{"/child-next", "/child-next", "load the next history page", noArguments},
	{"/child-cancel", "/child-cancel [reason]", "選択中の子を停止する（引数は理由）", optionalArguments},
	{"/child-resume", "/child-resume", "選択した子が親の管理下にあるか確認（再起動はしません）", noArguments},
	{"/child-retry", "/child-retry", "retry the last uncertain child request", noArguments},
	{"/children start", "/children start TEMPLATE", "start child: [PROVIDER MODEL EFFORT] -- TASK", requiredArguments},
	{"/children retry-start", "/children retry-start", "retry an uncertain child start with the same input ID", noArguments},
	{"/model", "/model", "モデルとエージェントの構成", noArguments},
	{"/model versions", "/model versions [latest | all]", "show or set whether older model versions are listed (model-versions.json)", optionalArguments},
	{"/model versions latest", "/model versions latest", "list only the newest version of each model", noArguments},
	{"/model versions all", "/model versions all", "list every model version, older ones included", noArguments},
	{"/permissions", "/permissions", "権限と承認待ちの操作", noArguments},
	{"/usage", "/usage", "残りの利用枠と料金", noArguments},
	{"/analyze", "/analyze", "会話と実行結果の分析", noArguments},
	{"/view", "/view", "会話・エージェント・分割表示", noArguments},
	{"/view chat", "/view chat", "show Live Dock conversation", noArguments},
	{"/view orchestration", "/view orchestration", "show agents and Unreal-owned operations", noArguments},
	{"/view split", "/view split", "show Chat and Orchestration (120+ columns)", noArguments},
	{"/display", "/display", "モデルの表示名・接続先の印・分割幅", noArguments},
	{"/display name", "/display name MODEL [NAME]", "set or clear a model's short display name", requiredArguments},
	{"/display width", "/display width N | + | - | default", "set the Split work-pane width in columns", requiredArguments},
	{"/display chat", "/display chat N | + | - | auto | default", "set the Split conversation width in columns", requiredArguments},
	{"/display gap", "/display gap N | + | - | auto", "set the Split gap width in columns", requiredArguments},
	{"/display work", "/display work N | + | - | auto | default", "set the Split work-pane width in columns", requiredArguments},
	{"/export", "/export", "会話や応答を書き出す", noArguments},
	{"/export last", "/export last", "最新の応答を書き出す", noArguments},
	{"/export all", "/export all", "会話全体を書き出す（会話ID・利用統計などを含む）", noArguments},
	{"/export pick", "/export pick", "応答一覧から選択する", noArguments},
	{"/copy", "/copy", "会話や応答をコピー", noArguments},
	{"/copy all", "/copy all", "会話の発言すべてをコピー", noArguments},
	{"/copy last", "/copy last", "最新の応答をコピー", noArguments},
	{"/help", "/help", "操作方法", noArguments},
}

// SubmittedCommand lets other clients route registered commands exactly as the
// TUI does. A registered but unsupported command must never become chat.
func SubmittedCommand(input string) (string, bool) {
	return submittedCommand(input)
}

// submittedCommand runs only after an explicit submit. Paste/navigation state
// controls the command menu, not routing: registered commands never become
// public chat inputs. Only leading whitespace is removed; arguments, including
// multiline task bodies, remain intact.
func submittedCommand(input string) (string, bool) {
	line := strings.TrimLeftFunc(input, unicode.IsSpace)
	token := commandToken(line)
	if strings.HasPrefix(token, "/") {
		for _, candidate := range commandCatalog {
			if token == commandToken(candidate.Name) {
				return line, true
			}
		}
	}
	return input, false
}

func commandToken(text string) string {
	if end := strings.IndexFunc(text, unicode.IsSpace); end >= 0 {
		return text[:end]
	}
	return text
}

func candidates(s Snapshot, u UIState) []commandCandidate {
	if u.Pasted || !strings.HasPrefix(u.Input, "/") {
		return nil
	}
	if strings.HasPrefix(u.Input, "/child ") {
		prefix := strings.TrimPrefix(u.Input, "/child ")
		if strings.ContainsAny(prefix, " \n\t") {
			return nil
		}
		all := []commandCandidate{{Name: "/child " + string(s.ID), Usage: string(s.ID), Description: "(this session)"}}
		for _, r := range children(u, s) {
			all = append(all, commandCandidate{Name: "/child " + string(r.ID), Usage: string(r.ID), Description: r.Label})
		}
		var out []commandCandidate
		for _, c := range all {
			if strings.HasPrefix(c.Name, u.Input) {
				out = append(out, c)
			}
		}
		return out
	}
	if strings.ContainsAny(u.Input, " \n\t") {
		return nil
	}
	var out []commandCandidate
	for _, c := range menuCatalog() {
		if strings.HasPrefix(c.Name, u.Input) {
			out = append(out, c)
		}
	}
	return out
}

// unlisted commands stay typable but the menu leaves them out: agents start
// and steer children, /stop covers canceling them, and the Split view shows
// what each child does; API keys are not used.
var unlisted = []string{"/retry", "/children", "/child", "/child-history", "/child-next", "/child-cancel", "/child-resume", "/child-retry"}

// menuCatalog is what the command menu lists: commands, not their choices
// (such as /view split), which appear after choosing the command.
func menuCatalog() []commandCandidate {
	var out []commandCandidate
	for _, c := range commandCatalog {
		if !strings.Contains(c.Name, " ") && !slices.Contains(unlisted, c.Name) {
			out = append(out, c)
		}
	}
	return out
}
func menuOptions(s Snapshot, u UIState) []commandCandidate {
	if u.Pasted || u.Sheet != nil || u.Picker != nil || !strings.HasPrefix(u.Input, "/") {
		return nil
	}
	if len(u.MenuOptions) > 0 {
		return u.MenuOptions
	}
	return candidates(s, u)
}

func selectedCommand(s Snapshot, u UIState) (commandCandidate, bool) {
	options := menuOptions(s, u)
	if len(options) == 0 {
		return commandCandidate{}, false
	}
	return options[min(max(0, u.MenuSelection), len(options)-1)], true
}

// menuWindow keeps the selection visible while preserving the previous start
// until navigation or a resize requires scrolling. Metadata never takes the
// selected row, even when only one or two rows are available.
func menuWindow(count, selected, offset, limit int) (start, end int) {
	if count == 0 || limit <= 0 {
		return 0, 0
	}
	selected = min(max(0, selected), count-1)
	if count <= limit {
		return 0, count
	}
	if limit == 1 {
		return selected, selected + 1
	}
	start = min(max(0, offset), selected)
	for {
		rows := max(1, limit-2)
		if start == 0 || start+limit-1 >= count {
			rows = limit - 1
		}
		end = min(count, start+rows)
		if selected < end {
			return start, end
		}
		start++
	}
}

func commandSheet(s Snapshot, u UIState, l layout) []line {
	rows, _ := commandSheetWithin(s, u, l, max(3, min(10, l.height/3)))
	return rows
}

func commandSheetWithin(s Snapshot, u UIState, l layout, budget int) ([]line, int) {
	if budget <= 0 || u.Pasted || u.Sheet != nil || !strings.HasPrefix(u.Input, "/") {
		return nil, 0
	}
	options := menuOptions(s, u)
	if len(options) == 0 {
		parts := strings.Fields(u.Input)
		if len(parts) > 0 {
			for _, c := range commandCatalog {
				if c.Name == parts[0] {
					return []line{l.gutter("", "", textLine(c.Usage+"  "+c.Description, meta).clip(l.text))}, 0
				}
			}
		}
		return nil, 0
	}
	limit := min(budget, max(3, min(10, l.height/3)))
	selected := min(max(0, u.MenuSelection), len(options)-1)
	start, end := menuWindow(len(options), selected, u.MenuOffset, limit)
	var out []line
	if start > 0 && limit > 1 {
		value := u.Theme.symbol("↑", "^") + " 続き"
		if limit == 2 && end < len(options) {
			value = u.Theme.symbol("↑↓", "^v") + " 続き"
		}
		out = append(out, l.gutter("", "", textLine(value, meta)))
	}
	for i := start; i < end; i++ {
		c := options[i]
		value := c.Usage
		if l.text >= 26 {
			value = fmt.Sprintf("%-12s  %s", value, c.Description)
		}
		out = append(out, panelChoice(u.Theme, l.width, i == selected && u.MenuSelection >= 0, value, true))
	}
	if end < len(options) && len(out) < limit {
		out = append(out, l.gutter("", "", textLine(u.Theme.symbol("↓", "v")+" 続き", meta)))
	}
	return out, start
}

type completion struct {
	options   []commandCandidate
	last      string
	selection int
}

func (c *completion) reset() { c.options = nil; c.last = ""; c.selection = -1 }
func (c *completion) resetMenu(u *UIState) {
	c.reset()
	u.MenuOptions = nil
	u.MenuSelection, u.MenuOffset = 0, 0
	u.MenuNavigated = false
}

// An active /child menu follows the displayed session ID, never a row
// number. Losing it leaves no default target until the user navigates.
func (c *completion) refreshChild(s Snapshot, u *UIState, before viewer.PanelSnapshot) bool {
	if u.Pasted || !strings.HasPrefix(u.Input, "/child ") || u.MenuSelection < 0 {
		return false
	}
	old := *u
	old.Viewer = before
	selected, ok := selectedCommand(s, old)
	if !ok {
		return false
	}
	// Tab may have replaced the input with one full ID and cached the
	// original matches. Discard that cache only when the roster changes.
	if slices.EqualFunc(before.Rows, u.Viewer.Rows, func(a, b viewer.Row) bool { return a.ID == b.ID && a.ParentID == b.ParentID && a.Label == b.Label }) {
		return false
	}
	c.resetMenu(u)
	u.MenuSelection = slices.IndexFunc(candidates(s, *u), func(v commandCandidate) bool { return v.Name == selected.Name })
	return u.MenuSelection < 0
}

func (c *completion) move(e *Editor, s Snapshot, u *UIState, delta int) bool {
	u.Input, u.Pasted = e.Text(), e.Pasted
	options := menuOptions(s, *u)
	if len(options) == 0 {
		return false
	}
	u.MenuSelection = min(max(0, min(max(0, u.MenuSelection), len(options)-1)+delta), len(options)-1)
	u.MenuNavigated = true
	return true
}

func commandPrefix(candidate commandCandidate) string {
	value := candidate.Name
	if candidate.Args != noArguments {
		value += " "
	}
	return value
}

func (c *completion) apply(e *Editor, s Snapshot, u *UIState) {
	if e.Pasted || !strings.HasPrefix(e.Text(), "/") {
		c.resetMenu(u)
		return
	}
	u.Input, u.Pasted = e.Text(), e.Pasted
	if u.MenuNavigated {
		options := menuOptions(s, *u)
		if len(options) > 0 {
			c.options = options
			c.selection = min(max(0, u.MenuSelection), len(options)-1)
			e.replace(commandPrefix(options[c.selection]))
			c.last = e.Text()
			u.MenuOptions = options
			u.MenuNavigated = false
			return
		}
	}
	if c.options != nil && e.Text() == c.last {
		c.selection = (c.selection + 1) % len(c.options)
		value := commandPrefix(c.options[c.selection])
		e.replace(value)
		c.last = value
		u.MenuOptions = c.options
		u.MenuSelection = c.selection
		return
	}
	u.Input = e.Text()
	options := candidates(s, *u)
	if len(options) == 0 {
		return
	}
	if len(options) == 1 {
		e.replace(commandPrefix(options[0]))
		c.resetMenu(u)
		return
	}
	prefix := options[0].Name
	for _, o := range options[1:] {
		g := uniseg.NewGraphemes(prefix)
		end := 0
		for g.Next() {
			_, next := g.Positions()
			if !strings.HasPrefix(o.Name, prefix[:next]) {
				break
			}
			end = next
		}
		prefix = prefix[:end]
	}
	e.replace(prefix)
	c.options = options
	c.last = prefix
	c.selection = -1
	u.MenuOptions = options
	u.MenuSelection = 0
	u.MenuOffset = 0
	u.MenuNavigated = false
}
func helpSheet(t Theme, short bool) *Sheet {
	session := []string{"セッション  /stop 停止対象を選択  /resume 再開  /detach 切り離し"}
	keys := []string{"操作     " + t.symbol("⏎", "enter") + " または Ctrl+Enter 送信  " + t.symbol("⇥", "tab") + " 補完  " + t.symbol("↑↓", "up/down") + " 選択  PgUp/PgDn スクロール",
		"改行     Shift/Alt+Enter または \\ の後に Enter",
		"編集     ^A 全選択  文字入力・貼り付けで置換  Backspace/Delete 削除  Esc/矢印で選択解除  Home 先頭",
		"Ctrl+C   会話入力中は下書きを消して会話を停止",
		"Ctrl+C   送信・読み込みなどの結果待ち中は待機だけを中止（受付済みの依頼は継続）",
		"Ctrl+D   作業を続けたまま画面を閉じる",
		"/stop main  メインの作業だけを中断",
		"Ctrl+O   ツールの詳細を表示・非表示",
		"要確認   F8 またはヘッダーの件数をクリックして再表示  Esc で閉じる",
		"回答     Enter で改行  Ctrl+Enter または Ctrl+J で送信",
		"作業履歴  クリック / ^G 個別に開閉  /display 表示・非表示"}
	var lines []string
	if short {
		lines = append(lines, keys...)
		lines = append(lines, session...)
	} else {
		lines = append(lines, session...)
		lines = append(lines, keys...)
	}
	lines = append([]string{"Esc または Enter でヘルプを閉じ、入力欄で / を押して検索"}, lines...)
	for _, command := range menuCatalog() {
		switch command.Name {
		case "/stop", "/resume", "/detach", "/help":
			continue
		}
		description := command.Description
		switch command.Name {
		case "/view":
			description = "会話 (Chat)・エージェント (Orchestration)・分割 (Split)"
		case "/copy":
			description = "メッセージを選んでコピー。Space で複数選択、L で最新の応答"
		case "/export":
			description = "最新の応答、会話全体、または選んだ応答を書き出す"
		}
		lines = append(lines, fmt.Sprintf("%-13s%s", command.Name, description))
	}
	lines = append(lines, "コピー    /copy all 会話の発言すべてをコピー  /copy last 最新の応答",
		"表示      分割表示は120列以上で利用可能",
		"注意事項",
		"Permissions は操作の許可を管理します。OS の隔離機能はありません。",
		"「今後も許可」はこの会話と配下のエージェントの同じ操作に適用します。",
		"ファイルは同じパスへの同じ操作なら、変更内容が異なっても許可されます。",
		"コマンドは実行環境と作業フォルダーも一致する場合に限ります。",
		"/permissions で一括解除できます。権限モードの変更や会話の停止でも解除されます。")
	return &Sheet{Title: "help", Lines: lines}
}
