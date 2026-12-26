package tui

import (
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
	"slices"
	"strings"
)

// Picker is UI-local, using the slash menu's selection window and styles.
const (
	advanceKeys = "Esc 戻る   Enter 進む"
	confirmKeys = "Esc 戻る   Enter 確定"
	topKeys     = "Esc 閉じる   Enter 決定"
)

type Picker struct {
	keys                string
	applied             int // One-based row of the saved setting. Zero means no setting.
	versionIndex        int
	localModels         bool
	Matrix              *purposeMatrix
	permissionSelection *permissionSelection
	Instructions        []string
	Footer              []string // secondary notes below the options
	Commands            []string // a command picker's full command per option
	Kind, Title, Hint   string
	Options             []string
	Selection, Offset   int
	Catalog             modelcatalog.Catalog
	Model               modelcatalog.Model
	Effort              llm.ReasoningEffort
	back                *Picker
	Revision            uint64
	Provider            string
	Providers           []modelcatalog.Provider
	Responses           []ResponseChoice
	Views               []ViewMode
	workRows            []sessionstore.Sequence
	ToolBridge          bool
	Messages            []MessageChoice
	Checked             map[int]bool
	CopyBefore          sessionstore.Sequence
	CopyThrough         sessionstore.Sequence
	CopyOlder           bool
}

func exportMenu() *Picker {
	return commandPicker("会話の書き出し", []string{"最新の応答", "会話全体（会話ID・利用統計などを含む）", "選択する..."}, []string{"/export last", "/export all", "/export pick"})
}

func responseExportPicker(choices []ResponseChoice) *Picker {
	menu := exportMenu()
	menu.Selection = 2
	p := &Picker{Kind: "response-export", Title: "応答一覧", Responses: choices, back: menu}
	for _, choice := range choices {
		label := fmt.Sprintf("第%d回", choice.TurnNumber)
		if choice.TurnNumber == 0 {
			label = fmt.Sprintf("応答 %d（回数不明）", choice.Sequence)
		}
		p.Options = append(p.Options, label+"  "+choice.Preview)
	}
	if len(choices) == 0 {
		p.Hint = "書き出せる応答はありません。"
	}
	return p
}

func providerPicker(providers []modelcatalog.Provider, current *sessionstore.RuntimeSelection) *Picker {
	p := &Picker{Kind: "provider", Title: "Provider", Providers: providers}
	if current != nil {
		p.Revision = current.Revision
	}
	for i, b := range providers {
		state := b.Availability
		switch state {
		case "available":
			state = ""
		case "auth required", "auth_required":
			state = "要ログイン"
		case "unavailable":
			state = "利用不可"
		}
		label := SafeText(b.Name)
		if state != "" {
			label += " · " + SafeText(state)
		}
		hint := ""
		if b.Reason != "" {
			hint = b.Reason.ProviderHint(b.ID)
		}
		if hint != "" {
			label += " · " + hint
		}
		p.Options = append(p.Options, label)
		if current != nil && b.ID == current.Provider {
			p.Selection = i
			p.applied = i + 1
		}
	}
	return p
}

// commandPicker lists a command's choices; choosing one runs that full
// command, as if typed.
func commandPicker(title string, options, commands []string) *Picker {
	return &Picker{Kind: "command", Title: title, Options: options, Commands: commands}
}

func analyzePicker(view string) *Picker {
	p := &Picker{Kind: "analyze", Title: "Analyze", Options: append([]string(nil), analysis.Views...)}
	for i, v := range p.Options {
		if strings.EqualFold(v, view) {
			p.Selection = i
		}
	}
	return p
}

func modelPicker(c modelcatalog.Catalog, current *sessionstore.RuntimeSelection, tools ...bool) *Picker {
	if current != nil && buildfeatures.Disabled(current.Provider) {
		return &Picker{Kind: "provider", Title: "Provider", Hint: buildfeatures.OpenCodeGoDisabledMessage, Revision: current.Revision}
	}
	p := &Picker{Kind: "model", Title: "Model", Catalog: c.Clone()}
	p.ToolBridge = len(tools) > 0 && tools[0]
	if !c.Available {
		p.Hint = "一覧を取得できないため、現在のモデルのみ表示しています。"
		if reason := modelcatalog.CodexProblemHint(c.ProblemCode); reason != "" {
			p.Hint += " " + reason
		}
	}
	if current != nil {
		p.Provider = current.Provider
		if current.Provider == "claude-code" {
			p.Hint = claudeModelHint(c, p.ToolBridge || len(tools) == 0 && sessionstore.ToolBridgeEnabledFromConfiguration([]byte(current.Binding)))
		}
		found := false
		for _, m := range p.Catalog.Models {
			if m.Matches(current.Model) {
				found = true
			}
		}
		if !found && c.Authoritative {
			p.Hint = "現在のモデルは利用できません。"
		} else if !found {
			if c.Available {
				p.Hint = "現在のモデルは、現在の Effort だけを選べます。"
			}
			p.Catalog.Models = append(p.Catalog.Models, modelcatalog.Model{ID: current.Model, Name: current.Name, Efforts: []llm.ReasoningEffort{current.Effort.Normalize()}, DefaultEffort: current.Effort.Normalize()})
		}
		p.Revision = current.Revision
	}
	selected := false
	for i, m := range p.Catalog.Models {
		p.Options = append(p.Options, SafeText(m.Name))
		if current != nil && (m.ID == current.Model || !selected && m.Matches(current.Model)) {
			p.Selection = i
			p.applied = i + 1
			selected = true
		}
	}
	if len(p.Options) == 0 {
		p.Hint = "モデル一覧を取得できません。/model refresh で再検出してください。"
		if reason := modelcatalog.CodexProblemHint(c.ProblemCode); reason != "" {
			p.Hint = "モデル一覧を取得できません。" + reason
		}
		if c.Authoritative {
			p.Hint = "選択できるモデルがありません。"
		}
	}
	return p
}

func claudeModelHint(c modelcatalog.Catalog, tools bool) string {
	if !c.Available {
		return "一覧を取得できないため、現在のモデルのみ表示しています。"
	}
	if !tools {
		return "Claude Code · テキストのみ"
	}
	return ""
}

func (p *Picker) capability(c modelcatalog.Capabilities) {
	if p.Provider != "claude-code" {
		return
	}
	if c.ToolBridge == "blocked_by_policy" {
		if p.Hint == "Claude Code · テキストのみ" {
			p.Hint = ""
		}
		p.Hint = strings.TrimSpace(p.Hint + " 管理ポリシーによりツールは使用できません。")
	} else if p.Hint == "" {
		p.Hint = claudeModelHint(p.Catalog, c.Tools)
	}
}
func (p *Picker) effort(current *sessionstore.RuntimeSelection) *Picker {
	m := p.Catalog.Models[p.Selection]
	m.Efforts = slices.DeleteFunc(slices.Clone(m.Efforts), func(e llm.ReasoningEffort) bool { return e == llm.ReasoningEffortUltra })
	m.DefaultEffort = m.RequestEffort(m.DefaultEffort)
	n := &Picker{Kind: "effort", Title: "Effort", Model: m, Catalog: p.Catalog, Revision: p.Revision, Hint: p.Hint, Provider: p.Provider, Providers: p.Providers, ToolBridge: p.ToolBridge}
	if m.SupportsEffort != nil && !*m.SupportsEffort {
		n.Options = []string{"Effort 非対応"}
		return n
	}
	if m.EffortUnknown {
		n.Options = []string{"Effort 未確認"}
		return n
	}
	if m.UnsupportedEfforts {
		n.Hint = "使用できる Effort のみ表示しています。"
	}
	for i, e := range m.Efforts {
		label := string(e)
		if label == "" {
			label = "指定なし"
		}
		n.Options = append(n.Options, label)
		if e == m.DefaultEffort {
			n.Selection = i
		}
	}
	if current != nil && current.Provider == p.Provider && m.Matches(current.Model) {
		for i, e := range m.Efforts {
			if e == current.Effort.Normalize() {
				n.Selection = i
				n.applied = i + 1
			}
		}
	}
	if len(n.Options) == 0 {
		n.Hint = "使用できる Effort はありません。"
	}
	return n
}

func (p *Picker) selectedEffort() llm.ReasoningEffort {
	if p.Model.EffortUnknown {
		return ""
	}
	if p.Model.SupportsEffort != nil && !*p.Model.SupportsEffort {
		return ""
	}
	return p.Model.Efforts[p.Selection]
}

func (p *Picker) fast(model modelcatalog.Model, effort llm.ReasoningEffort, current *sessionstore.RuntimeSelection) *Picker {
	n := &Picker{
		Kind: "fast", Title: "Fast",
		Options: []string{"Off", "On（利用量が増えます）"},
		Model:   model, Effort: effort, Provider: p.Provider, Revision: p.Revision, back: p,
	}
	if current != nil && current.Provider == p.Provider && model.Matches(current.Model) {
		if current.Fast {
			n.Selection = 1
		}
		n.applied = n.Selection + 1
	}
	return n
}

func (p *Picker) move(delta int) {
	p.Selection = min(max(0, p.Selection+delta), max(0, len(p.Options)-1))
}
func pickerRows(p *Picker, u UIState, l layout, budget int) ([]line, int) {
	if p == nil || budget <= 0 {
		return nil, 0
	}
	rows := []line{panelHeading(p, u.Theme, l.width, true)}
	options, offset := pickerOptions(p, u, l, budget-1)
	return append(rows, options...), offset
}

func pickerTitle(p *Picker, t Theme) string {
	if t.ASCII {
		return strings.ReplaceAll(p.Title, " · ", " / ")
	}
	return p.Title
}

// Dialog editors draw their own caret. Keep its surrounding graphemes in
// view when a URL or model name extends past the terminal edge.
func pickerText(p *Picker, value string, st style, width int) line {
	row := textLine(value, st)
	if (p.Kind == "login" || p.Kind == "display") && row.width() > width {
		if caret := slices.IndexFunc(row, func(g glyph) bool { return g.text == "▏" }); caret >= 0 {
			first, space := caret, width-row[caret].width
			for first > 0 && row[first-1].width <= space {
				first--
				space -= row[first].width
			}
			row = row[first:]
		}
	}
	return row.clip(width)
}

// In the chat dock the title occupies the separator. Full-screen views use
// pickerRows, which renders it on a line of its own.
func pickerOptions(p *Picker, u UIState, l layout, budget int) ([]line, int) {
	if budget <= 0 {
		return nil, 0
	}
	var rows []line
	for _, instruction := range p.Instructions {
		for _, wrapped := range wrapLine(textLine(instruction, warningStyle), l.text, true, 0) {
			if len(rows) < budget-2 {
				rows = append(rows, l.gutter("", "", wrapped))
			}
		}
	}
	if p.Hint != "" && len(rows) < budget-min(1, len(p.Options)) {
		rows = append(rows, l.gutter("", "", pickerText(p, p.Hint, warningStyle, l.text)))
	}
	limit := max(0, budget-len(rows))
	start, end := menuWindow(len(p.Options), p.Selection, p.Offset, limit)
	if start > 0 && limit > 1 {
		rows = append(rows, l.gutter("", "", textLine(u.Theme.symbol("↑", "^")+" 続き", meta)))
	}
	for i := start; i < end; i++ {
		label := p.Options[i]
		if p.applied == i+1 {
			suffix := " … 使用中"
			if u.Theme.ASCII {
				suffix = " ... 使用中"
			}
			label = tail(label, max(0, l.width-5-textLine(suffix, normal).width()), u.Theme) + suffix
		}
		if (p.Kind == "login" || p.Kind == "display") && strings.Contains(label, "▏") {
			rows = append(rows, l.gutter("", "", pickerText(p, label, normal, l.text)))
			continue
		}
		if p.Kind == "copy" {
			check := "[ ] "
			if p.Checked[i] {
				check = "[x] "
			}
			label = check + label
		}
		rows = append(rows, panelChoice(u.Theme, l.width, i == p.Selection, label, false))
	}
	if (end < len(p.Options) || p.CopyOlder) && len(rows) < budget {
		rows = append(rows, l.gutter("", "", textLine(u.Theme.symbol("↓", "v")+" 続き", meta)))
	}
	for _, note := range p.Footer {
		if p.Kind == "permission-once" && l.width >= textLine(pickerTitle(p, u.Theme)+"Esc 閉じる   Enter 確定", normal).width()+7 {
			note = strings.TrimPrefix(note, "Esc 閉じる　")
		}
		for _, wrapped := range wrapLine(textLine(note, meta), l.text, true, 0) {
			if len(rows) < budget {
				rows = append(rows, l.gutter("", "", wrapped))
			}
		}
	}
	return rows, start
}
