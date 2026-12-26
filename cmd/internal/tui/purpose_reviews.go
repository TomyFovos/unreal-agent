package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
)

func sameReview(a, b orchestration.Review) bool {
	return a.Name == b.Name && slices.Equal(a.Members, b.Members)
}
func (e *purposeEditor) changed() bool {
	return !slices.EqualFunc(e.draft.Purposes, e.original.Config.Purposes, samePurpose) || !slices.EqualFunc(e.draft.Reviews, e.original.Config.Reviews, sameReview)
}
func (e *purposeEditor) inReview(id string) bool {
	for _, r := range e.draft.Reviews {
		if slices.Contains(r.Members, id) {
			return true
		}
	}
	return false
}
func (e *purposeEditor) reviewChanges() {
	prev := e.original.Config.Reviews
	if slices.EqualFunc(e.draft.Reviews, prev, sameReview) {
		return
	}
	for i, r := range e.draft.Reviews {
		if i >= len(prev) || !sameReview(prev[i], r) {
			e.picker.Options = append(e.picker.Options, "レビュー　"+reviewLabel(e.draft, r))
		}
	}
	for _, r := range prev {
		if !slices.ContainsFunc(e.draft.Reviews, func(now orchestration.Review) bool { return now.Name == r.Name }) {
			e.picker.Options = append(e.picker.Options, "削除　"+reviewLabel(e.original.Config, r))
		}
	}
}
func reviewLabel(c orchestration.Config, r orchestration.Review) string {
	var names []string
	for _, member := range r.Members {
		for _, p := range c.Purposes {
			if member == p.ID {
				names = append(names, p.Name)
				break
			}
		}
	}
	return SafeText(r.Name + "　" + strings.Join(names, " ＋ "))
}
func (e *purposeEditor) editReviewName(name string) {
	if name == "" {
		e.message = "レビュー名を入力してください"
		return
	}
	for i, r := range e.draft.Reviews {
		if i != e.reviewIndex && strings.EqualFold(r.Name, name) {
			e.message = "同じ名前のレビューがあります"
			return
		}
	}
	e.reviewEdit.Name = name
	e.input.Clear()
	e.show("review-members", 0)
}
func (e *purposeEditor) reviewKey(key string) {
	i := e.picker.Selection
	switch e.page {
	case "permit":
		if key == "enter" {
			if i == 1 {
				e.role().Candidates[e.column].AllowFallback = true
			}
			e.show("roles", e.index)
		}
	case "pattern":
		if key == "enter" {
			if i > 0 {
				if err := e.usePattern(i); err != nil {
					e.message = err.Error()
					return
				}
				e.message = "下書きに追加しました。モデルを選んで S で保存"
				e.index, e.column = 0, 0
			}
			e.show("roles", e.index)
		}
	case "reviews":
		n := len(e.draft.Reviews)
		if key == "a" || key == "enter" && i == n {
			e.reviewIndex = n
			e.reviewEdit = orchestration.Review{}
			e.edit("レビュー名", "")
		} else if i < n {
			e.reviewIndex = i
			e.reviewEdit = e.draft.Reviews[i]
			e.reviewEdit.Members = slices.Clone(e.reviewEdit.Members)
			switch key {
			case "enter":
				e.show("review-members", 0)
			case "n":
				e.edit("レビュー名", e.reviewEdit.Name)
			case "x":
				e.show("review-delete", 0)
			}
		}
	case "review-delete":
		if key == "enter" {
			if i == 1 {
				e.draft.Reviews = slices.Delete(e.draft.Reviews, e.reviewIndex, e.reviewIndex+1)
			}
			e.show("reviews", e.reviewIndex)
		}
	case "review-members":
		switch key {
		case " ":
			p := e.draft.Purposes[i]
			if p.Disabled {
				e.message = "停止中の役割です"
				return
			}
			ids := e.reviewEdit.Members
			if j := slices.Index(ids, p.ID); j < 0 {
				ids = append(ids, p.ID)
			} else {
				ids = slices.Delete(ids, j, j+1)
			}
			e.reviewEdit.Members = ids
		case "enter":
			if len(e.reviewEdit.Members) == 0 {
				e.message = "1人以上の担当を選んでください"
				return
			}
			if e.reviewIndex < len(e.draft.Reviews) {
				e.draft.Reviews[e.reviewIndex] = e.reviewEdit
			} else {
				e.draft.Reviews = append(e.draft.Reviews, e.reviewEdit)
			}
			e.show("reviews", e.reviewIndex)
		}
	}
}
func (e *purposeEditor) drawReview() {
	p := e.picker
	switch e.page {
	case "permit":
		p.Title = "この候補への自動切替を許可しますか？"
		p.Instructions = []string{SafeText(e.role().Name + "　" + formatChoice(e.role().Candidates[e.column])),
			"上位候補が利用できない場合、この接続先に作業内容を送信します。利用枠の消費やAPI料金が発生する場合があります。"}
		p.Options = []string{"戻る", "この候補に限り許可"}
	case "pattern":
		p.Title = "役割と構成のテンプレート"
		p.Options = []string{"戻る", "難易度別の担当と独立レビュー（小・中・大）", "検証統括 最大4人 ＋ 各統括に作業者2人まで（全体8人）"}
		p.Hint = "既存の候補・利用枠は維持。新規の役割はモデル未指定"
	case "reviews":
		p.Title = "独立レビュー　·　担当の組み合わせ"
		for _, r := range e.draft.Reviews {
			p.Options = append(p.Options, reviewLabel(e.draft, r))
		}
		p.Options = append(p.Options, "＋ レビューを追加")
		p.Hint = "＋ は全員参加。エージェントが用途一覧から参照できます"
		p.Footer = []string{"A 追加　N 名前変更　X 削除"}
	case "review-members":
		p.Title = "担当を選択　·　" + SafeText(e.reviewEdit.Name)
		for _, role := range e.draft.Purposes {
			label := "[ ]"
			if role.Disabled {
				label = "停止中"
			} else if j := slices.Index(e.reviewEdit.Members, role.ID); j >= 0 {
				label = fmt.Sprintf("[%d]", j+1)
			}
			p.Options = append(p.Options, SafeText(label+"　"+role.Name))
		}
		p.Hint = reviewLabel(e.draft, e.reviewEdit)
		p.Footer = []string{"Space 参加・解除"}
	case "review-delete":
		p.Title = "このレビュー構成を削除しますか？"
		p.Hint = reviewLabel(e.draft, e.reviewEdit)
		p.Options = []string{"戻る", "構成を削除"}
	}
}

// Patterns seed editable roles and relationships, never endpoints or credentials.
// Keep user-defined names, choices and review membership on subsequent use.
func (e *purposeEditor) usePattern(index int) error {
	cfg := e.draft.Clone()
	add := func(p orchestration.Purpose) {
		if !slices.ContainsFunc(cfg.Purposes, func(x orchestration.Purpose) bool { return x.ID == p.ID }) {
			cfg.Purposes = append(cfg.Purposes, p)
		}
	}
	if index == 1 {
		for i, p := range cfg.Purposes {
			if p.ID == "main" && p.Name == "メイン統括" {
				cfg.Purposes[i].Name = "設計統括"
			}
			if p.ID == "implementation" && p.Name == "通常実装" {
				cfg.Purposes[i].Name = "通常作業者"
			}
		}
		add(orchestration.Purpose{ID: "implementation-lead", Name: "実装統括", Role: "lead"})
		add(orchestration.Purpose{ID: "implementation", Name: "通常作業者", Role: "worker"})
		for _, tier := range []struct{ id, label string }{{"specialist", "低〜中級"}, {"senior", "高級"}, {"expert", "超級"}} {
			add(orchestration.Purpose{ID: "difficulty-" + tier.id, Name: "難件・" + tier.label, Role: "worker", Description: "難件担当　" + tier.label})
		}
		// Keep the six rows together on first use. Reapplying the pattern must
		// preserve subsequent user ordering and the order of all remaining rows.
		if len(cfg.Purposes) > len(e.draft.Purposes) {
			first := map[string]int{"main": -6, "implementation-lead": -5, "implementation": -4, "difficulty-specialist": -3, "difficulty-senior": -2, "difficulty-expert": -1}
			slices.SortStableFunc(cfg.Purposes, func(a, b orchestration.Purpose) int { return first[a.ID] - first[b.ID] })
		}
		for _, r := range []orchestration.Review{
			{Name: "小（通常）", Members: []string{"implementation-lead"}},
			{Name: "中", Members: []string{"implementation-lead", "main", "difficulty-senior"}},
			{Name: "大", Members: []string{"implementation-lead", "main", "difficulty-expert"}},
		} {
			if !slices.ContainsFunc(cfg.Reviews, func(old orchestration.Review) bool { return old.Name == r.Name }) {
				cfg.Reviews = append(cfg.Reviews, r)
			}
		}
	} else {
		add(orchestration.Purpose{ID: "verification-lead", Name: "検証統括", Description: "配下の成果をまとめて検証し、重複する試験を集約して報告", Role: "lead", Parents: []string{"main"}, MaxActive: 4})
		add(orchestration.Purpose{ID: "team-worker", Name: "配下の実装担当", Description: "検証統括の担当範囲を実装し、検証統括に提出", Role: "worker", Parents: []string{"verification-lead"}, MaxActive: 8, MaxPerParent: 2})
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	e.draft = cfg
	return nil
}
