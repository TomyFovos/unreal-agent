package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"uuid"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
)

func (e *purposeEditor) show(page string, selection int) {
	e.page = page
	e.picker.Selection = selection
	e.picker.Offset = 0
	e.field = ""
	if page == "roles" && len(e.draft.Purposes) > 0 {
		e.column = min(e.column, len(e.role().Candidates))
	}
	if page == "models" {
		e.desired = map[[2]string]orchestration.Choice{}
		e.rows = nil
		e.query = ""
		e.rebuild()
		for i, r := range e.rows {
			if e.rank(r) == e.column {
				e.picker.Selection = i
				break
			}
		}
	}
}
func (e *purposeEditor) edit(field, value string) { e.field = field; e.input.replace(value) }

func (e *purposeEditor) submitField() {
	value := strings.TrimSpace(e.input.Text())
	switch e.field {
	case "合計上限", "親ごとの上限":
		e.submitLimit(value)
		return
	case "レビュー名":
		e.editReviewName(value)
		return
	case "検索":
		e.query = value
		e.picker.Selection = 0
		e.picker.Offset = 0
		e.rows = nil
	case "順位":
		if row, ok := e.selected(); ok {
			rank, _ := strconv.Atoi(value)
			if !e.place(row, rank) {
				return
			}
		}
	case "説明":
		e.role().Description = value
	case "名前", "追加", "複製":
		if value == "" {
			e.message = "用途名を入力してください"
			return
		}
		for i, p := range e.draft.Purposes {
			if (i != e.index || e.field != "名前") && strings.EqualFold(p.Name, value) || strings.EqualFold(p.ID, value) && !(e.field == "名前" && i == e.index) {
				e.message = "別の用途名を入力してください"
				return
			}
		}
		if e.field == "名前" {
			e.role().Name = value
			break
		}
		p := orchestration.Purpose{Role: "worker"}
		if e.field == "複製" {
			p = *e.role()
			p.Disabled = false
			p.Candidates = slices.Clone(p.Candidates)
			p.Parents = slices.Clone(p.Parents)
			for i := range p.Candidates {
				p.Candidates[i].AllowFallback = false
			}
			if p.Role == "main" {
				p.Role = "worker"
			}
		}
		p.ID = "p-" + uuid.New().String()
		p.Name = value
		e.draft.Purposes = append(e.draft.Purposes, p)
		e.index = len(e.draft.Purposes) - 1
		e.column = 0
		e.show("type", slices.Index(purposeRoles, p.Role))
	}
	e.field = ""
	e.input.Clear()
}

var purposeRoles = []string{"worker", "lead", "collector"}

// Navigation changes only the previous and current model labels. Edits,
// messages and incoming catalogs still use the full redraw path.
func (e *purposeEditor) move(k Key, height int) bool {
	p := e.picker
	var delta int
	switch k.Name {
	case "up":
		delta = -1
	case "down", "tab":
		delta = 1
	case "pageup":
		delta = -max(1, height-7)
	case "pagedown":
		delta = max(1, height-7)
	case "home":
		delta = -len(p.Options)
	case "end":
		delta = len(p.Options)
	default:
		return false
	}
	previous := p.Selection
	p.move(delta)
	if e.page == "models" && e.message == "" {
		if previous != p.Selection {
			e.drawModel(previous)
			e.drawModel(p.Selection)
		}
		return true
	}
	if e.page == "roles" {
		e.index = p.Selection
		e.column = min(e.column, len(e.role().Candidates))
	}
	e.message = ""
	e.redraw()
	return true
}

func (e *purposeEditor) key(k Key, height int) bool {
	if k.Name == "cancel" {
		return true
	}
	if e.busy {
		return k.Name == "escape" && e.page == "scope"
	}
	if e.field == "" && !k.Paste && e.move(k, height) {
		return false
	}
	defer e.redraw()
	e.message = ""
	if e.field != "" {
		switch k.Name {
		case "escape":
			e.field = ""
			e.input.Clear()
		case "enter":
			e.submitField()
		default:
			k.Text = strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return -1
				}
				return r
			}, k.Text)
			k.Paste = false
			e.input.Apply(k)
		}
		return false
	}
	if k.Paste {
		return false
	}
	p := e.picker
	if k.Name == "escape" {
		switch e.page {
		case "scope", "apply":
			return true
		case "roles":
			if e.changed() {
				e.show("discard", 0)
			} else if e.back == nil {
				return true
			} else {
				e.show("scope", 0)
			}
		case "review-members", "review-delete":
			e.show("reviews", min(e.reviewIndex, max(0, len(e.draft.Reviews)-1)))
		case "models":
			if e.query != "" {
				e.query = ""
			} else {
				e.show("roles", e.index)
			}
		default:
			e.show("roles", e.index)
		}
		return false
	}
	key := strings.ToLower(k.Text)
	if k.Name == "enter" {
		key = "enter"
	}
	if k.Name == "space" {
		key = " "
	}
	switch e.page {
	case "apply":
		if key == "enter" {
			if p.Selection == 0 || e.first().Provider == "" {
				return true
			}
			e.save(true)
		}
	case "scope":
		if key == "enter" {
			e.load()
		}
	case "discard":
		if key == "enter" {
			if p.Selection == 1 {
				e.draft = e.original.Config.Clone()
				e.show("scope", 0)
			} else {
				e.show("roles", e.index)
			}
		}
	case "limits":
		e.limitsKey(key)
	case "reviews", "review-members", "review-delete", "pattern", "permit":
		e.reviewKey(key)
	case "roles":
		if e.matrixKey(k, key) {
			break
		}
		switch key {
		case "enter":
			e.show("models", 0)
		case "a", "+":
			e.edit("追加", "")
		case "c":
			e.edit("複製", "")
		case "n":
			e.edit("名前", e.role().Name)
		case "d":
			e.edit("説明", e.role().Description)
		case "t":
			if e.role().Role != "main" {
				e.show("type", slices.Index(purposeRoles, e.role().Role))
			}
		case "x":
			if e.role().Role != "main" {
				if !e.role().Disabled && e.isParent(e.role().ID) {
					e.message = "L で子の親指定を外してから無効にしてください"
				} else if e.role().Disabled || !e.inReview(e.role().ID) {
					e.role().Disabled = !e.role().Disabled
				} else {
					e.message = "R でレビュー担当から外してから無効にしてください"
				}
			}
		case "[", "]":
			next := e.index + 1
			if key == "[" {
				next = e.index - 1
			}
			if next >= 0 && next < len(e.draft.Purposes) {
				ps := e.draft.Purposes
				ps[next], ps[e.index] = ps[e.index], ps[next]
				e.index = next
				p.Selection = next
			}
		case "s":
			e.show("confirm", 0)
		}
	case "type":
		if key == "enter" {
			next := purposeRoles[p.Selection]
			if next != "lead" && e.isParent(e.role().ID) {
				e.message = "この役割は親に指定されています。先に子の L で外してください"
				break
			}
			if next == "lead" && slices.ContainsFunc(e.role().Parents, func(id string) bool { return id != "main" }) {
				e.message = "統括の親にはメインだけを指定できます。L で変更してください"
				break
			}
			e.role().Role = next
			e.show("roles", e.index)
		}
	case "confirm":
		if key == "enter" {
			switch {
			case p.Selection == 0:
				e.save(false)
			case p.Selection == 1 && !e.defaults && e.canApply && e.first().Provider != "":
				e.save(true)
			case p.Options[p.Selection] == "編集に戻る":
				e.show("roles", e.index)
			}
		}
	case "models":
		if key == "/" {
			e.edit("検索", e.query)
			break
		}
		if key == "s" {
			e.show("confirm", 0)
			break
		}
		r, ok := e.selected()
		if !ok {
			break
		}
		switch {
		case k.Name == "left":
			e.adjust(r, -1)
		case k.Name == "right":
			e.adjust(r, 1)
		case key == "f":
			e.adjust(r, 0)
		case key == "enter" && e.rank(r) >= 0 && e.rank(r) != e.column:
			e.edit("順位", "")
		case key == "enter":
			if e.setCell(r) {
				e.show("roles", e.index)
			}
		case key == "#":
			e.edit("順位", "")
		case key == " ":
			choices := e.role().Candidates
			if i := e.rank(r); i >= 0 {
				e.removeCandidate(i)
				e.column = min(e.column, len(e.role().Candidates))
			} else {
				e.place(r, len(choices)+1)
			}
		case len(key) == 1 && key[0] >= '1' && key[0] <= '9':
			e.place(r, int(key[0]-'0'))
		}
	}
	return false
}

func (e *purposeEditor) redraw() {
	p := e.picker
	*p = Picker{Kind: "purposes", Selection: p.Selection, Offset: p.Offset}
	scope := "この会話"
	if e.defaults {
		scope = "今後の既定"
	}
	p.Title = "オーケストレーション　·　" + scope
	p.keys = advanceKeys
	switch e.page {
	case "keys":
		p.Title = "モデル構成の操作"
		p.Options = []string{"↑↓ 役割　←→ 候補　Enter モデルの選択", "1–9 選んだ候補を指定順位に移動　Del 解除", "B 自動切替の許可・解除　L 親・並列数", "R レビュー担当　P テンプレート", "A 役割追加　C 複製　N 名前変更　D 説明", "T 実行種類　X 有効/無効　[ ] 行の並べ替え", "S 保存　Esc 戻る"}
		p.keys = "Esc 戻る"
	case "apply":
		p.Title = "メイン統括の第1候補"
		p.Options = []string{"戻る"}
		if c := e.first(); c.Provider != "" {
			p.Instructions = []string{SafeText(formatChoice(c))}
			for _, v := range mainChoices(e.draft)[1:] {
				if v.AllowFallback {
					p.Instructions = append(p.Instructions, "自動切替可　"+SafeText(formatChoice(v)))
				}
			}
			p.Options = append(p.Options, "次の応答からこのモデルを使用")
		} else {
			p.Hint = "候補が変更されました。/model を開き直してください"
		}
	case "scope":
		p.Title = "オーケストレーション"
		p.Options = []string{"この会話", "今後の既定（新しい会話に適用）"}
	case "limits":
		e.drawLimits()
	case "reviews", "review-members", "review-delete", "pattern", "permit":
		e.drawReview()
	case "roles":
		p.Title = "モデル構成　·　" + scope
		for i, r := range e.draft.Purposes {
			state := ""
			if r.Disabled {
				state = "停止中　"
			}
			model := "継承　" + formatChoice(e.original.Inherited[r.Role])
			if r.Role == "main" && len(r.Candidates) == 0 && e.defaults {
				model = "起動時に選択したモデルを維持"
			}
			if len(r.Candidates) > 0 {
				model = fmt.Sprintf("%d 件　%s", len(r.Candidates), formatChoice(r.Candidates[0]))
			}
			p.Options = append(p.Options, SafeText(fmt.Sprintf("%s%s　[%s]　%s", state, r.Name, r.Role, model)))
			if i == e.index {
				p.Hint = SafeText(r.Description)
				if r.Role == "main" && !e.defaults {
					if active, ok := e.original.Inherited["main"]; ok {
						p.Instructions = []string{"現在のメイン　" + SafeText(formatChoice(active))}
					}
				}
			}
		}
		p.Footer = []string{"←→ 候補　1–9 順位　Del 解除　B 自動切替の許可・解除　S 保存",
			"L 親・並列数　R レビュー担当　P テンプレート　A 役割追加　C 複製　N 名前変更　? 操作一覧"}
		if e.field == "" && !e.busy {
			p.Matrix = e.buildMatrix()
		}
	case "type":
		p.Title = "実行種類　·　" + SafeText(e.role().Name)
		p.Options = []string{"worker　作業者", "lead　統括", "collector　情報収集"}
	case "models":
		e.rebuild()
		r := e.role()
		p.Title = SafeText(fmt.Sprintf("%s　·　第%d候補　·　%s", r.Name, e.column+1, scope))
		if e.query != "" {
			p.Title += "　/ " + SafeText(e.query)
		}
		var issues []string
		for _, provider := range e.providers {
			if e.pending[provider.ID] {
				issues = append(issues, SafeText(provider.Name)+" 取得中")
			} else if provider.Availability != "available" || len(provider.Catalog.Models) == 0 {
				issues = append(issues, SafeText(provider.Name)+" 取得不可")
			}
		}
		if len(issues) > 0 {
			p.Instructions = []string{strings.Join(issues, "　")}
		}
		p.Footer = []string{modelCellHelp, "/ 検索　S 保存"}
		p.Options = make([]string, len(e.rows))
		for i := range e.rows {
			e.drawModel(i)
		}
		if len(e.rows) == 0 {
			p.Hint = "一致するモデルがありません"
		}
	case "discard":
		p.Title = "未保存の変更があります"
		p.Options = []string{"編集を続ける", "変更を破棄する"}
	case "confirm":
		p.Title = "保存内容の確認　·　" + scope
		if e.defaults {
			p.Instructions = []string{"新しい会話に適用します。現在のメインは切り替わりません。"}
		}
		p.Options = []string{"保存のみ（現在のモデルを継続）"}
		if !e.defaults && e.canApply && e.first().Provider != "" {
			p.Options = append(p.Options, "保存して次の応答から "+SafeText(formatChoice(e.first()))+" を使用")
		}
		p.Options = append(p.Options, "編集に戻る")
		e.changes()
	}
	switch e.page {
	case "confirm", "discard", "review-members", "review-delete", "permit", "apply":
		p.keys = confirmKeys
	case "roles":
		p.keys = "Esc 戻る   Enter モデル"
	case "models":
		p.keys = "Esc 戻る   Enter 設定"
	case "reviews":
		p.keys = "Esc 戻る   Enter 担当"
	case "limits":
		p.keys = "Esc 戻る   Enter 編集"
	}
	if e.field != "" {
		value := e.input.Text()
		p.Hint = e.field + "　" + SafeText(value[:e.input.cursor]) + "▏" + SafeText(value[e.input.cursor:])
		p.Footer = nil
		p.keys = confirmKeys
	}
	if e.message != "" {
		p.Instructions = append([]string{SafeText(e.message)}, p.Instructions...)
	}
	if e.busy {
		p.keys = " "
		if e.page == "scope" {
			p.keys = "Esc 中止"
		}
		p.Footer = nil
	}
}

const modelCellHelp = "←→ 強度　数字・# 順位　Space 追加/解除"

func (e *purposeEditor) drawModel(i int) {
	p, r, row := e.picker, e.role(), e.rows[i]
	rank := e.rank(row)
	label := "·"
	if rank >= 0 {
		label = strconv.Itoa(rank + 1)
	}
	var c orchestration.Choice
	mode := ""
	if rank >= 0 || p.Selection == i {
		c = e.choice(row)
		mode = "　" + choiceMode(c) + automaticLabel(c)
	}
	name := row.model.Name
	if name == "" {
		name = row.model.ID
	}
	if row.offline {
		mode += "　利用不可"
	}
	if i == p.Selection {
		p.Footer[0] = modelCellHelp
		if rank >= 0 && rank != e.column {
			p.keys = "Esc 戻る   Enter 順位入力"
			p.Footer[0] = "←→ 強度　数字 順位　Space 追加/解除"
		}
		p.Hint = SafeText(row.model.ID + "　·　" + choiceMode(c))
		if row.model.AllowsFast(row.provider) {
			p.Hint += "　F Fast切替（消費増）"
		}
		if row.offline {
			p.Hint = "利用不可　·　/login または /model refresh で接続確認"
			if rank == 0 && len(r.Candidates) > 1 {
				p.Hint = "利用不可　·　手動候補 " + SafeText(formatChoice(r.Candidates[1]))
				for _, next := range r.Candidates[1:] {
					if next.AllowFallback {
						p.Hint = "利用不可　·　自動切替可 " + SafeText(formatChoice(next))
						break
					}
				}
			}
		}
	}
	p.Options[i] = SafeText(fmt.Sprintf("%2s  %s　·　%s%s", label, row.label, name, mode))
}

func (e *purposeEditor) changes() {
	for i, p := range e.draft.Purposes {
		before := e.original.Config.Purposes
		j := slices.IndexFunc(before, func(old orchestration.Purpose) bool { return p.ID == old.ID })
		if i == j && samePurpose(p, before[j]) {
			continue
		}
		action := "変更"
		if j == -1 {
			action = "追加"
		} else if p.Disabled {
			action = "無効化"
		}
		row := fmt.Sprintf("%s　%d. %s [%s]", action, i+1, p.Name, p.Role)
		if j >= 0 && p.Name != before[j].Name {
			row += "（旧 " + before[j].Name + "）"
		}
		if j < 0 || before[j].Description != p.Description {
			row += "　" + p.Description
		}
		if len(p.Candidates) == 0 {
			row += "　継承"
		}
		pList := []string{row}
		if p.Role != "main" {
			pList = append(pList, "  "+purposeLimitsLabel(e.draft, p))
		}
		for n, c := range p.Candidates {
			pList = append(pList, fmt.Sprintf("  %d. %s%s", n+1, formatChoice(c), automaticLabel(c)))
		}
		for _, entry := range pList {
			e.picker.Options = append(e.picker.Options, SafeText(entry))
		}
	}
	e.reviewChanges()
	if !e.changed() {
		e.picker.Hint = "設定の変更なし"
	} else {
		e.picker.Hint = "変更点を下に表示　·　↑↓ で確認"
	}
}

func renderPurposeEditor(u UIState, l layout, view ViewMode) Frame {
	if u.Picker.Matrix != nil {
		return renderPurposeMatrix(u, l, view)
	}
	f := Frame{Width: l.width, Height: l.height, View: view}
	if l.height == 0 {
		return f
	}
	l.text = max(1, l.width-2)
	p := *u.Picker
	footer := p.Footer
	p.Footer = nil
	budget := max(1, l.height-len(footer))
	rows, offset := pickerRows(&p, u, l, budget)
	f.PickerOffset = offset
	for _, row := range rows {
		f.Lines = append(f.Lines, row.clip(l.width).paint(u.Theme))
	}
	for len(f.Lines) < budget {
		f.Lines = append(f.Lines, "")
	}
	for _, tip := range footer {
		if len(f.Lines) < l.height {
			f.Lines = append(f.Lines, textLine(tip, meta).clip(l.width).paint(u.Theme))
		}
	}
	return f
}
