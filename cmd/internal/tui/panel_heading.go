package tui

import (
	"strings"

	"github.com/rivo/uniseg"
)

func panelChoice(t Theme, width int, focus bool, label string, command bool) line {
	if !t.Plain && !t.NoColor && !t.ASCII && t.Depth != Color16 && width >= 10 {
		return reviewChoice(t, width, focus, label)
	}
	prefix := "  "
	if focus {
		prefix = t.symbol("› ", "* ")
		if command {
			prefix = t.symbol("▶ ", "* ")
		}
	}
	return textLine(prefix+tail(label, max(0, width-2), t), normal).clip(width)
}

func (p *Picker) actions() string {
	if p.keys != "" {
		return p.keys
	}
	switch p.Kind {
	case "permission-once":
		return "Esc 閉じる   Enter 確定"
	case "response-export":
		if len(p.Options) == 0 {
			return "Esc 戻る"
		}
		return confirmKeys
	case "file":
		if len(p.Options) > 0 {
			return "Esc 閉じる   Enter パスを挿入"
		}
	case "fast":
		return confirmKeys
	case "effort":
		if p.Model.AllowsFast(p.Provider) {
			return advanceKeys
		}
		return confirmKeys
	case "model":
		if p.back != nil {
			if p.Selection < len(p.Catalog.Models) {
				model := p.Catalog.Models[p.Selection]
				if (model.EffortUnknown || model.SupportsEffort != nil && !*model.SupportsEffort) && !model.AllowsFast(p.Provider) {
					return confirmKeys
				}
			}
			return advanceKeys
		}
	}
	if p.Kind == "command" && p.back == nil && len(p.Commands) > 0 && p.Commands[0] == "/export last" && p.Selection == 2 {
		return "Esc 閉じる   Enter 進む"
	}
	if len(p.Options) == 0 {
		return "Esc 閉じる"
	}
	if p.back != nil {
		return confirmKeys
	}
	return topKeys
}

func panelHeading(p *Picker, t Theme, width int, candidates bool) line {
	title, actions := "コマンド", "Esc 閉じる   Enter 開く"
	parent := ""
	if p == nil {
		if !candidates {
			actions = "Enter 実行"
		}
	} else {
		title, actions = pickerTitle(p, t), p.actions()
		switch p.Kind {
		case "model", "provider", "effort", "fast":
			parent = "/model"
		case "display":
			parent = "/display"
		case "login":
			parent = "/login"
		case "response-export":
			parent = "/export"
		case "command":
			if p.back != nil {
				parent = "/model"
			}
		}
	}
	if uniseg.StringWidth(actions)+min(12, uniseg.StringWidth(title))+6 > width {
		if strings.Contains(actions, "Enter") {
			actions = "Esc   Enter"
		} else {
			actions = "Esc"
		}
	}
	if uniseg.StringWidth(actions)+9 > width {
		actions = ""
	}
	limit := max(0, width-uniseg.StringWidth(actions)-5)
	if parent != "" && uniseg.StringWidth(parent+title)+3 <= limit {
		title = parent + t.symbol(" › ", " > ") + title
	}
	head := textLine("  "+tail(title, limit, t), strong)
	right := textLine(actions+"  ", normal)
	row := joined(head, textLine(strings.Repeat(" ", max(0, width-head.width()-right.width())), meta), right).clip(width)
	panelBackground([]line{row}, t, width)
	return row
}
