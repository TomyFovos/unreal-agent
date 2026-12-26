package tui

import (
	"slices"
	"strconv"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
)

func limitText(n int) string {
	if n == 0 {
		return "既定"
	}
	return strconv.Itoa(n)
}

func purposeLimitsLabel(cfg orchestration.Config, role orchestration.Purpose) string {
	if role.Role == "main" {
		return ""
	}
	var names []string
	for _, p := range cfg.Purposes {
		if slices.Contains(role.Parents, p.ID) {
			names = append(names, p.Name)
		}
	}
	parents := "既定"
	if len(names) > 0 {
		parents = strings.Join(names, "・")
	}
	return SafeText("全体 " + limitText(role.MaxActive) + "　親別 " + limitText(role.MaxPerParent) + "　親 " + parents)
}

// One list supplies both the checkboxes and their stable IDs. Changing a
// display name or moving a role never changes which parents may use it.
func (e *purposeEditor) eligibleParents() []orchestration.Purpose {
	var choices []orchestration.Purpose
	for _, p := range e.draft.Purposes {
		if !p.Disabled && (p.Role == "main" || p.Role == "lead" && e.role().Role != "lead") {
			choices = append(choices, p)
		}
	}
	return choices
}

func (e *purposeEditor) drawLimits() {
	p, r := e.picker, e.role()
	p.Title = "親と並列数　·　" + SafeText(r.Name)
	p.Options = []string{"合計上限　" + limitText(r.MaxActive), "親ごとの上限　" + limitText(r.MaxPerParent)}
	for _, parent := range e.eligibleParents() {
		mark := "[ ] "
		if slices.Contains(r.Parents, parent.ID) {
			mark = "[x] "
		}
		p.Options = append(p.Options, mark+"親　"+SafeText(parent.Name))
	}
	switch p.Selection {
	case 0:
		p.Hint = "この役割を同時に実行できる合計数　0 で既定値を使用"
	case 1:
		p.Hint = "親エージェント1人あたりの同時実行数　0 で既定値を使用"
	default:
		p.Hint = "選択した親だけがこの役割に依頼できます。未選択で既定の範囲"
	}
	p.Footer = []string{"Space 親を選択・解除"}
}

func (e *purposeEditor) limitsKey(key string) {
	if key != " " && key != "enter" {
		return
	}
	r := e.role()
	if r.Role == "main" {
		return
	}
	switch i := e.picker.Selection; i {
	case 0, 1:
		field, n := "合計上限", r.MaxActive
		if i == 1 {
			field, n = "親ごとの上限", r.MaxPerParent
		}
		e.edit(field, strconv.Itoa(n))
		e.input.Apply(Key{Name: "selectall"})
	default:
		parents := e.eligibleParents()
		if i < 2 || i >= len(parents)+2 {
			return
		}
		id := parents[i-2].ID
		if j := slices.Index(r.Parents, id); j >= 0 {
			r.Parents = slices.Delete(r.Parents, j, j+1)
		} else {
			r.Parents = append(r.Parents, id)
		}
	}
}

func (e *purposeEditor) submitLimit(value string) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		e.message = "0以上の整数を入力してください"
		return
	}
	switch e.field {
	case "合計上限":
		e.role().MaxActive = n
	case "親ごとの上限":
		e.role().MaxPerParent = n
	default:
		return
	}
	e.field = ""
	e.input.Clear()
}
