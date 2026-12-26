package tui

import (
	"fmt"
	"strings"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
)

// Capture the draft and catalog labels only when the picker changes. Drawing
// and resizing must never edit a priority, even while a catalog is loading.
type purposeMatrix struct {
	rows                            []matrixRole
	row, column, roleWidth, columns int
	limits                          string
}

type matrixRole struct {
	name     string
	disabled bool
	cells    []matrixCell
}

type matrixCell struct {
	choice               orchestration.Choice
	label, route, status string
	inherited, launch    bool
}

func (e *purposeEditor) buildMatrix() *purposeMatrix {
	m := &purposeMatrix{row: e.index, column: e.column, roleWidth: 12, columns: 1}
	routes := map[string]string{}
	labels := map[[2]string]string{}
	for _, p := range e.providers {
		routes[p.ID] = p.Name
		if p.Availability == "available" && p.Catalog.Available {
			for _, model := range p.Catalog.Models {
				labels[[2]string{p.ID, model.ID}] = model.Name
			}
		}
	}
	for i, role := range e.draft.Purposes {
		if i == e.index {
			m.limits = purposeLimitsLabel(e.draft, role)
		}
		r := matrixRole{name: role.Name, disabled: role.Disabled}
		if role.Disabled {
			r.name = "停止 " + r.name
		}
		m.roleWidth = max(m.roleWidth, uniseg.StringWidth(r.name))
		for _, c := range role.Candidates {
			name, found := labels[[2]string{c.Provider, c.Model}]
			cell := matrixCell{choice: c, label: name, route: routes[c.Provider]}
			if e.pending[c.Provider] {
				cell.status = "取得中"
			} else if !found {
				cell.status = "利用不可"
			}
			r.cells = append(r.cells, cell)
		}
		// The first slot still opens the catalog when inheriting a role.
		if len(r.cells) == 0 {
			r.cells = []matrixCell{{choice: e.original.Inherited[role.Role], inherited: true, launch: e.defaults && role.Role == "main"}}
		} else {
			r.cells = append(r.cells, matrixCell{})
		}
		m.columns = max(m.columns, len(r.cells))
		m.rows = append(m.rows, r)
	}
	return m
}

func (c matrixCell) detail(width int) string {
	switch {
	case c.launch:
		return "起動時に選択したモデルを維持"
	case c.inherited:
		return "継承　" + formatChoice(c.choice)
	case c.choice.Model == "":
		return "+ 候補を追加"
	}
	info := formatChoice(c.choice)
	prefix := ""
	if c.status != "" {
		prefix = c.status + "　"
	}
	if c.choice.AllowFallback {
		prefix += "自動切替を許可　"
	}
	if uniseg.StringWidth(prefix+info) > width {
		if c.choice.AllowFallback {
			prefix = strings.Replace(prefix, "自動切替を許可", "自動", 1)
		}
		info = c.choice.Model + " / " + c.choice.Provider + "　" + choiceMode(c.choice)
	} else if c.route != "" && c.route != c.choice.Provider {
		info += "　" + c.route
	}
	return prefix + info
}

func (c matrixCell) labelFor(u UIState, width int) string {
	v := c.choice
	switch {
	case c.launch:
		return "起動時のモデル"
	case c.inherited && v.Model == "":
		return "継承"
	case v.Model == "":
		return "+ 追加"
	}
	name := modelAlias(u.displayNames, v.Model)
	if name == "" {
		name = c.label
	}
	if name == "" {
		name = v.Model
	}
	mark := u.displayRouteMarks[v.Provider]
	if mark == "" {
		switch v.Provider {
		case "openai-codex":
			mark = "GPT"
		case "claude-code", "claude":
			mark = "Claude"
		case "github-copilot":
			mark = "GC"
		case "opencode-go":
			mark = "Go"
		default:
			mark = c.route
			if mark == "" {
				mark = v.Provider
			}
			mark = tail(mark, min(10, width/4), u.Theme)
		}
		if strings.HasPrefix(strings.ToLower(name), strings.ToLower(mark)) {
			mark = ""
		}
		if mark != "" {
			mark += " "
		}
	}
	if c.inherited {
		mark = "継承 "
	} else if c.status == "利用不可" {
		mark = "! " + mark
	}
	mode := " " + choiceMode(v)
	if suffix := compatibleEffortSuffix(v.Provider, v.Effort); suffix != "" && modelAlias(u.displayNames, v.Model) != "" && !v.Fast {
		mode = suffix
	}
	if v.AllowFallback && !c.inherited {
		mode += " 自動"
	}
	// Shorten the label before dropping the effort or Fast indicator.
	room := width - uniseg.StringWidth(mark+mode)
	if room < 4 {
		mark = ""
		room = width - uniseg.StringWidth(mode)
	}
	if room < 3 {
		return middle(name, width, u.Theme)
	}
	// Prefer a full human-readable model name over a redundant route prefix.
	if u.displayRouteMarks[v.Provider] == "" && !c.inherited && c.status == "" && uniseg.StringWidth(name) > room {
		if v.Provider == "openai-codex" {
			name = strings.TrimPrefix(name, "GPT-")
		}
		if v.Provider == "claude" || v.Provider == "claude-code" {
			name = strings.TrimPrefix(name, "Claude ")
		}
		if uniseg.StringWidth(name+mode) <= width || room < 9 {
			mark = ""
			room = width - uniseg.StringWidth(mode)
		}
	}
	if strings.Contains(name, " ") && !strings.HasSuffix(name, " Free") {
		return mark + tail(name, room, u.Theme) + mode
	}
	return mark + middle(name, room, u.Theme) + mode
}

func renderPurposeMatrix(u UIState, l layout, view ViewMode) Frame {
	p := u.Picker
	m := p.Matrix
	f := Frame{Width: l.width, Height: l.height, View: view}
	if l.height == 0 || len(m.rows) == 0 {
		return f
	}
	selected := min(max(0, m.row), len(m.rows)-1)
	column := min(max(0, m.column), len(m.rows[selected].cells)-1)
	// Fix the role column. Move the rank headings and candidates together.
	roleWidth := min(m.roleWidth+1, 24, l.width/3)
	room := max(1, l.width-2-roleWidth)
	count := min(m.columns, max(1, room/20))
	cw := min(54, room/count)
	// The last rank can only contain the add control. Let real models use
	// the remaining space, especially on terminals around 100 columns.
	if count == m.columns && count > 1 {
		cw = min(54, (room-10)/(count-1))
	}
	first := max(0, column-count+1)
	add := func(row line) { f.Lines = append(f.Lines, row.clip(l.width).paint(u.Theme)) }
	note := func(s string, st style) { add(l.gutter("", "", textLine(tail(s, l.width-2, u.Theme), st))) }
	// Preserve the selected row even if the terminal is only a few lines tall.
	if l.height >= 3 {
		add(panelHeading(p, u.Theme, l.width, true))
	}
	if l.height >= 2 {
		heading := padCell("役割", roleWidth, meta)
		for j := first; j < first+count; j++ {
			label := fmt.Sprintf(" 第%d候補", j+1)
			if j == first && j > 0 {
				label = u.Theme.symbol("‹", "<") + label[1:]
			}
			if j == first+count-1 && j+1 < m.columns {
				label += u.Theme.symbol(" ›", " >")
			}
			st := meta
			if j == column {
				st = agentStyle
			}
			heading = append(heading, padCell(label, cw, st)...)
		}
		add(l.gutter("", "", heading))
	}
	bottom := l.height - len(f.Lines)
	// Keep the hint, instructions and controls outside the scrolling rows.
	footer := p.Footer
	if l.width < 68 {
		footer = []string{"←→ 候補　B 自動切替の許可・解除　S 保存", "L 親・並列数　R レビュー担当　P テンプレート　? 操作一覧"}
	}
	if l.width < 44 {
		footer = []string{"←→ 候補　S 保存", "L 親　R レビュー　B 自動　? 操作"}
	}
	footer = footer[:min(len(footer), max(0, bottom-3))]
	details := []string{m.rows[selected].cells[column].detail(l.width - 2)}
	details = append(details, p.Instructions...)
	if m.limits != "" {
		details = append(details, m.limits)
	}
	if p.Hint != "" {
		details = append(details, p.Hint)
	}
	details = details[:min(len(details), bottom-len(footer)-1)]
	visible := bottom - len(details) - len(footer)
	start := max(0, min(p.Offset, selected, len(m.rows)-visible), selected-visible+1)
	f.PickerOffset = start
	for i := start; i < min(start+visible, len(m.rows)); i++ {
		r := m.rows[i]
		mark, st := "", normal
		if r.disabled {
			st = meta
		}
		if i == selected {
			mark, st = u.Theme.symbol("›", "*"), strong
		}
		row := padCell(tail(r.name, roleWidth-1, u.Theme), roleWidth, st)
		for j := first; j < min(first+count, len(r.cells)); j++ {
			cell := r.cells[j]
			st := normal
			if r.disabled || cell.inherited || cell.choice.Model == "" {
				st = meta
			}
			if cell.status == "利用不可" {
				st = warningStyle
			}
			active := i == selected && j == column
			label := tail(cell.labelFor(u, cw-2), cw-2, u.Theme)
			if active {
				label, st = "["+label+"]", selectionStyle
			} else {
				label = " " + label
			}
			row = append(row, padCell(label, cw, st)...)
		}
		add(l.gutter("", mark, row))
	}
	for len(f.Lines) < l.height-len(details)-len(footer) {
		f.Lines = append(f.Lines, "")
	}
	for i, s := range details {
		st := meta
		if i == 0 {
			st = strong
		} else if i <= len(p.Instructions) {
			st = warningStyle
		}
		note(s, st)
	}
	for _, s := range footer {
		note(s, meta)
	}
	return f
}
