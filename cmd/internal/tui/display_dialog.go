package tui

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// Display choices come from the same catalog as /model. Opening /display
// does not fetch catalogs. Fetch missing catalogs only on the model names page.
type displayUpdate struct {
	owner     *displayDialog
	providers []modelcatalog.Provider
	requested string
	catalog   modelcatalog.Catalog
	err       error
}

type displayChoice struct {
	id, label string
	providers []string
}

type displayDialog struct {
	picker        *Picker
	ctx           context.Context
	cancel        context.CancelFunc
	config        Config
	state         *displayState
	updates       chan<- displayUpdate
	providers     []modelcatalog.Provider
	selections    []*sessionstore.RuntimeSelection
	pending       map[string]bool // "" lists providers; other IDs load independently
	loaded        bool
	page, message string
	choices       []displayChoice
	target        displayChoice
	index, width  int
	split         bool
	input         Editor
}

func newDisplayDialog(ctx context.Context, c Config, d *displayState, s Snapshot, updates chan<- displayUpdate) *displayDialog {
	ctx, cancel := context.WithCancel(ctx)
	e := &displayDialog{ctx: ctx, cancel: cancel, config: c, state: d, updates: updates, picker: &Picker{}, pending: map[string]bool{},
		selections: []*sessionstore.RuntimeSelection{s.Selection, s.PendingSelection}}
	e.show("menu", 0)
	e.draw()
	return e
}

func (e *displayDialog) show(page string, i int) {
	e.input.Clear()
	e.page = page
	if page == "menu" {
		e.choices = nil
	}
	e.picker.Selection, e.picker.Offset = i, 0
}

func (e *displayDialog) load(id string) {
	if e.pending[id] {
		return
	}
	e.pending[id] = true
	go func() {
		u := displayUpdate{owner: e, requested: id}
		switch {
		case id != "":
			u.catalog, u.err = e.config.ProviderCatalog(e.ctx, id, false)
		case e.config.ProviderCatalogs != nil:
			u.providers, u.err = e.config.ProviderCatalogs(e.ctx)
		case e.config.ModelCatalog != nil:
			var c modelcatalog.Catalog
			c, u.err = e.config.ModelCatalog(e.ctx)
			provider := ""
			if s := e.selections[0]; s != nil {
				provider = s.Provider
			}
			u.providers = []modelcatalog.Provider{{ID: provider, Catalog: c}}
		}
		select {
		case e.updates <- u:
		case <-e.ctx.Done():
		}
	}()
}

func (e *displayDialog) accept(u displayUpdate) {
	delete(e.pending, u.requested)
	if u.err != nil || u.requested != "" && len(u.catalog.Models) == 0 {
		if u.requested == "" && (e.page == "names" || e.page == "marks") {
			e.message = "一覧を取得できませんでした。Esc で戻って再度お試しください"
		} else if e.page == "names" {
			e.message = "一部の接続先を取得できませんでした。開き直すと再試行します。"
		}
	} else if u.requested == "" {
		e.providers = slices.Clone(u.providers)
		e.loaded = true
		e.loadMissingCatalogs()
	} else {
		for i, p := range e.providers {
			if p.ID == u.requested {
				e.providers[i].Catalog = u.catalog
			}
		}

	}
	if e.page == "names" || e.page == "marks" {
		e.draw()
	}
}

func (e *displayDialog) loadMissingCatalogs() {
	if e.page != "names" || e.config.ProviderCatalog == nil {
		return
	}
	for _, b := range e.providers {
		if b.ID != "" && b.Availability == "available" && len(b.Catalog.Models) == 0 {
			e.load(b.ID)
		}
	}
}

// Each ID has only one stored short name. Include offline aliases so
// they can be removed, and disclose all known providers sharing the ID.
func (e *displayDialog) targets() []displayChoice {
	marks := e.page == "marks"
	var choices []displayChoice
	ids := map[string]int{}
	labels := map[string]string{}
	for _, b := range e.providers {
		labels[b.ID] = b.Name
	}
	add := func(id, label, provider string) {
		if id == "" || id == "login-required" {
			return
		}
		if !marks {
			id = modelDisplayID(id)
		}
		i, ok := ids[id]
		if !ok {
			i = len(choices)
			ids[id] = i
			choices = append(choices, displayChoice{id: id, label: firstNonEmpty(label, id)})
		}
		item := &choices[i]
		if provider != "" && !slices.Contains(item.providers, provider) {
			item.providers = append(item.providers, provider)
		}
	}
	for _, s := range e.selections {
		if s == nil || s.Provider == "login-required" {
			continue
		}
		name := firstNonEmpty(labels[s.Provider], modelcatalog.ProviderName(s.Provider))
		if marks {
			add(s.Provider, name, "")
		} else {
			add(s.Model, s.Name, name)
		}
	}
	for _, b := range e.providers {
		label := firstNonEmpty(b.Name, modelcatalog.ProviderName(b.ID))
		if marks {
			add(b.ID, label, "")
			continue
		}
		for _, m := range b.Catalog.Models {
			add(m.ID, m.Name, label)
		}

	}
	saved := e.state.config.ModelNames
	if marks {
		saved = e.state.config.RouteMarks
	}
	for _, id := range slices.Sorted(maps.Keys(saved)) {
		add(id, id, "")
	}
	return choices
}

func (e *displayDialog) current(id string) string {
	if e.page == "marks" || e.page == "mark" {
		return e.state.routeMark(id)
	}
	return e.state.name(id)
}

func (e *displayDialog) drawTargets() {
	p := e.picker
	p.Title = "モデルの表示名"
	if e.page == "marks" {
		p.Title = "接続先の印"
	}
	i := p.Selection
	// Retain the selected target if a late catalog changes the ordering.
	var selected displayChoice
	if i < len(e.choices) {
		selected = e.choices[i]
	}
	e.choices = e.targets()
	for j, row := range e.choices {
		if row.id == selected.id {
			p.Selection = j
		}
		label := row.label
		label += "　→　" + firstNonEmpty(e.current(row.id), "標準")
		if len(row.providers) > 0 {
			label += "　·　" + strings.Join(row.providers, "、")
		}
		p.Options = append(p.Options, SafeText(label))
	}
	p.move(0)
	e.targetHint()
}

func (e *displayDialog) targetHint() {
	p := e.picker
	p.Hint = ""
	if e.pending[""] || len(p.Options) == 0 && len(e.pending) > 0 {
		p.Hint = "モデルと接続先を読み込んでいます"
	} else if len(p.Options) == 0 {
		if e.message == "" {
			p.Hint = "表示できる項目がありません。/login で接続を追加してください"
		}
	} else if selected := e.choices[p.Selection]; e.page == "names" {
		p.Hint = SafeText(selected.id)
	}
}

func (e *displayDialog) draw() {
	p := e.picker
	*p = Picker{Kind: "display", Selection: p.Selection, Offset: p.Offset}
	switch e.page {
	case "menu":
		p.Title = "表示設定"
		visibility := "表示"
		if e.state.config.HideWorkHistory {
			visibility = "非表示"
		}
		p.Options = []string{"モデルの表示名", "接続先の印", "分割レイアウト", "チャットの作業履歴　" + visibility, "現在の設定（詳細）"}
		if e.state.invalid != "" {
			p.Hint = "設定を読み込めません。詳細で保存先を確認してください"
		}
	case "work-history":
		p.Title = "チャットの作業履歴"
		p.Options = []string{"表示", "非表示"}
		p.applied = 1
		if e.state.config.HideWorkHistory {
			p.applied = 2
		}
		p.Footer = []string{"作業行をクリック、または Ctrl+G で個別に開閉できます"}
	case "details":
		p.Title = "現在の設定（詳細）"
		for _, line := range e.state.lines(e.config.DisplayFile, e.width) {
			p.Options = append(p.Options, SafeText(line))
		}
	case "names", "marks":
		e.drawTargets()
	case "name", "mark":
		p.Title = "モデルの表示名"
		if e.page == "mark" {
			p.Title = "接続先の印"
		}
		p.Title += "　·　" + SafeText(e.target.label)
		p.Options = []string{"保存", "標準に戻す"}
		p.Hint = e.field()
		value := strings.TrimSpace(e.input.Text())
		if p.Selection == 1 {
			value = ""
		}
		sample := firstNonEmpty(value, e.target.id)
		if e.page == "mark" {
			sample = value + "モデル名"
		}
		p.Footer = []string{"表示例　" + SafeText(sample)}
		if len(e.target.providers) != 0 {
			p.Footer = append(p.Footer, "対象　"+SafeText(strings.Join(e.target.providers, "、")))
		}
	case "layout", "columns", "reset":
		e.drawLayout()
	}
	switch e.page {
	case "menu":
		p.keys = topKeys
	case "name", "mark", "reset", "columns", "work-history":
		p.keys = confirmKeys
	case "details":
		p.keys = "Esc 戻る   Enter 戻る"
	default:
		p.keys = advanceKeys
	}
	if e.message != "" {
		p.Instructions = []string{e.message}
	}
}

func (e *displayDialog) field() string {
	v := e.input.Text()
	if e.input.Selected {
		return "入力　【" + v + "】"
	}
	pos := e.input.cursor
	return "入力　" + v[:pos] + "▏" + v[pos:]
}

func (e *displayDialog) edit(value string) {
	e.input.replace(value)
	e.input.Apply(Key{Name: "selectall"})
}

func (e *displayDialog) saveLabel() {
	value := strings.TrimSpace(e.input.Text())
	if e.picker.Selection == 1 {
		value = ""
	} else if !validDisplayName(value) {
		e.message = "1〜32文字で入力してください"
		return
	}
	var err error
	if e.page == "name" {
		_, err = e.state.setModelName(e.config.DisplayFile, e.target.id, value)
	} else {
		_, err = e.state.setRouteMark(e.config.DisplayFile, e.target.id, value)
	}
	e.saved(err)
}

func (e *displayDialog) saved(err error) {
	if err != nil {
		e.message = "保存できませんでした。詳細で保存先を確認してください"
		if e.state.invalid == "" {
			e.message = "保存できなかったため、今回だけ反映しました。"
		}
		return
	}
	e.back()
	e.message = "保存しました"
	if e.config.DisplayFile == "" {
		e.message = "保存できなかったため、今回だけ反映しました。"
	}
}

func (e *displayDialog) back() {
	switch e.page {
	case "menu":
	case "name", "mark":
		e.show(e.page+"s", e.index)
	case "columns", "reset":
		e.show("layout", e.index)
	default:
		e.show("menu", slices.Index(displayPages, e.page))
	}
}

func (e *displayDialog) choose() {
	i := e.picker.Selection
	switch e.page {
	case "menu":
		e.show(displayPages[i], 0)
		if e.page == "work-history" && e.state.config.HideWorkHistory {
			e.picker.Selection = 1
		}
		if i < 2 && !e.loaded && (e.config.ProviderCatalogs != nil || e.config.ModelCatalog != nil) {
			e.load("")
		} else {
			e.loadMissingCatalogs()
		}
	case "work-history":
		next := e.state.config
		if next.HideWorkHistory == (i == 1) {
			e.back()
			return
		}
		next.HideWorkHistory = i == 1
		_, err := e.state.persistSplitConfig(e.config.DisplayFile, next)
		e.saved(err)
	case "details":
		e.back()
	case "names", "marks":
		if i >= len(e.choices) {
			return
		}
		row := e.choices[i]

		e.target, e.index = row, i
		e.show(strings.TrimSuffix(e.page, "s"), 0)
		e.edit(e.current(row.id))
	case "name", "mark":
		e.saveLabel()
	case "layout":
		if i == 3 {
			e.index = i
			e.show("reset", 0)
		} else {
			e.adjust(0)
		}
	case "columns", "reset":
		if e.page == "reset" && i == 0 {
			e.back()
			return
		}
		next, ok := e.layoutPreview()
		if !ok {
			lo, hi := splitPartRange(displayParts[e.index])
			e.message = fmt.Sprintf("%d〜%d の整数で入力してください", lo, hi)
			return
		}
		_, err := e.state.persistSplitConfig(e.config.DisplayFile, next)
		e.saved(err)
	}
}

func (e *displayDialog) key(k Key, width int, split bool, height int) bool {
	e.message = ""
	e.width, e.split = width, split
	p := e.picker
	switch k.Name {
	case "cancel", "escape":
		if e.page == "menu" {
			return true
		}
		e.back()
	case "up", "down", "tab", "pageup", "pagedown":
		delta := 1
		if k.Name == "pageup" || k.Name == "pagedown" {
			delta = max(1, height-7)
		}
		if k.Name == "up" || k.Name == "pageup" {
			delta = -delta
		}
		p.move(delta)
		if e.page == "names" || e.page == "marks" {
			// Moving the cursor only changes the hint, not the catalog or labels.
			p.Instructions = nil
			e.targetHint()
			return false
		}
	case "enter":
		e.choose()
	default:
		switch e.page {
		case "name", "mark", "columns":
			if e.page == "columns" && (k.Name == "left" || k.Name == "right") {
				e.adjust(map[string]int{"left": -1, "right": 1}[k.Name])
				break
			}
			if strings.IndexFunc(k.Text, unicode.IsControl) >= 0 {
				e.message = "改行や制御文字は使えません"
				break
			}
			if k.Text != "" || k.Name == "delete" || k.Name == "backspace" {
				p.Selection = 0
			}
			k.Paste = false
			e.input.Apply(k)
		default:
			switch k.Name {
			case "home":
				p.move(-len(p.Options))
			case "end":
				p.move(len(p.Options))
			case "left", "right":
				if e.page == "layout" && p.Selection < 3 {
					e.adjust(map[string]int{"left": -1, "right": 1}[k.Name])
				}
			}
		}
	}
	e.draw()
	return false
}

var displayPages = []string{"names", "marks", "layout", "work-history", "details"}
var displayParts = []string{"chat", "gap", "work"}
var displayPartNames = []string{"会話", "間隔", "作業欄"}

func (e *displayDialog) layoutPreview() (displayConfig, bool) {
	c := e.state.config
	switch e.page {
	case "reset":
		c.ChatColumns, c.GapColumns, c.WorkPaneColumns, c.Auto = 0, nil, 0, ""
	case "columns":
		kind := displayParts[e.index]
		switch e.picker.Selection {
		case 0:
			n, err := strconv.Atoi(strings.TrimSpace(e.input.Text()))
			lo, hi := splitPartRange(kind)
			if err != nil || n < lo || n > hi {
				return c, false
			}
			c = numericSplitConfig(c, kind, n)
		case 1:
			d := displayState{config: c}
			_, _ = d.setSplitAuto("", kind, e.width, e.split)
			c = d.config
		case 2:
			switch kind {
			case "chat":
				c.ChatColumns = 0
			case "gap":
				c.GapColumns = nil
			case "work":
				c.WorkPaneColumns = 0
			}
		}
	}
	return c, true
}

func (e *displayDialog) adjust(step int) {
	if e.page == "layout" {
		e.index = e.picker.Selection
		e.show("columns", 0)
	}
	e.picker.Selection = 0
	c := e.state.config
	chat, gap, work, _ := resolveSplitWidths(e.width, c)
	n := []int{chat, gap, work}[e.index]
	if col, err := strconv.Atoi(e.input.Text()); err == nil {
		n = col
	} else if c.autoPart() != displayParts[e.index] {
		switch e.index {
		case 0:
			if c.ChatColumns != 0 {
				n = c.ChatColumns
			}
		case 1:
			if c.GapColumns != nil {
				n = *c.GapColumns
			}
		case 2:
			if c.WorkPaneColumns != 0 {
				n = c.WorkPaneColumns
			}
		}
	}
	e.edit(strconv.Itoa(clampSplitPart(displayParts[e.index], n+step)))
}

func (e *displayDialog) drawLayout() {
	p := e.picker
	c, ok := e.layoutPreview()
	chat, gap, work, fb := resolveSplitWidths(e.width, c)
	p.Title = "分割レイアウト"
	switch e.page {
	case "layout":
		for i, name := range displayPartNames {
			mode := ""
			if c.autoPart() == displayParts[i] {
				mode = "　自動"
			}
			p.Options = append(p.Options, fmt.Sprintf("%s　%d 列%s", name, []int{chat, gap, work}[i], mode))
		}
		p.Options = append(p.Options, "全体を標準に戻す")
		p.Hint = "←→ 幅を調整　数値・自動・標準"
	case "columns":
		p.Title += "　·　" + displayPartNames[e.index]
		p.Options = []string{"列数を指定して保存", "自動調整にする", "指定した列数を解除"}
		p.Hint = e.field() + " 列　←→ 調整"
	case "reset":
		p.Title = "分割レイアウト全体を標準に戻しますか？"
		p.Options = []string{"戻る", "標準に戻す"}
	}
	if ok {
		if e.page != "layout" {
			p.Footer = []string{fmt.Sprintf("表示例　会話 %d　間隔 %d　作業欄 %d", chat, gap, work)}
		}
		if e.width < 120 {
			p.Footer = append(p.Footer, "120列以上で分割表示できます")
		} else if fb {
			p.Footer = append(p.Footer, "幅が足りないため、この画面では標準幅になります")
		}
	}
}
