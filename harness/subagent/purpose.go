package subagent

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// PurposeSource reads the invoking Session's settings. Leads bind it to their
// root Session, while the allowed templates always belong to the caller.
type PurposeSource func(context.Context, session.ID) ([]Purpose, error)

type Purpose struct {
	ID, Name, Role, Description string
	Disabled                    bool
	Revision                    uint64
	First, Next                 *PurposeCandidate
	Reviews                     []PurposeReview
	Parents                     []string
	CallerPurpose               string // identity assigned to the caller at its own startup
	MaxActive, MaxPerParent     int
	Fallbacks                   []PurposeCandidate
}

func (p Purpose) allowsParent() bool {
	return len(p.Parents) == 0 || slices.Contains(p.Parents, p.CallerPurpose)
}

// Review membership is advisory. Only top-level entries in the discovery
// response can be selected by the caller for a new delegation.
type PurposeReview struct {
	Name    string         `json:"name"`
	Members []ReviewMember `json:"members"`
}

type ReviewMember struct {
	ID   string `json:"purpose_id"`
	Name string `json:"name"`
}

type PurposeCandidate struct {
	Provider, Model string
	Effort          llm.ReasoningEffort
	Fast            bool
}

// UnscopedStartNotice applies to direct delegation. Tree admission is still enforced.
const UnscopedStartNotice = "No purpose ID: purpose parent and concurrency rules do not apply. Session tree limits still apply."

// StartOptions adds attribution to the usual child start. WorkID is an
// optional correlation key across different attempts at the same assignment.
type StartOptions struct {
	WorkID, PurposeID string
	Purposes          PurposeSource
}

// templateForPurpose may only choose existing templates. In particular,
// selecting a lead purpose cannot give a worker a new delegation level.
func templateForPurpose(templates map[string]Template, role string) string {
	if role != "worker" && role != "lead" && role != "collector" {
		return ""
	}
	if _, ok := templates[role]; ok {
		return role
	}
	if role == "worker" {
		if _, ok := templates["worker-medium"]; ok {
			return "worker-medium"
		}
		// A reduced catalog still uses one of the caller's existing workers.
		for _, name := range slices.Sorted(maps.Keys(templates)) {
			if RoleGroup(name) == role {
				return name
			}
		}
	}
	return ""
}

// DescribePurposes is evaluated only upon explicit discovery. Keep the
// changing catalog and full model preferences out of each model's prompt.
func (source PurposeSource) DescribePurposes(ctx context.Context, owner session.ID, templates map[string]Template) (string, error) {
	return source.InspectPurposes(ctx, owner, templates, false, 0)
}

// InspectPurposes explains hidden choices and compares a planned batch with
// configured limits. It does not resolve runtimes, reserve slots or start work.
func (source PurposeSource) InspectPurposes(ctx context.Context, owner session.ID, templates map[string]Template, all bool, plannedCount int) (string, error) {
	if plannedCount < 0 {
		return "", &RuntimeError{Code: "invalid_planned_count"}
	}
	if source == nil {
		return "", &RuntimeError{Code: "purposes_unavailable"}
	}
	entries, err := source(ctx, owner)
	if err != nil {
		return "", err
	}
	type summary struct {
		ID           string          `json:"purpose_id"`
		Role         string          `json:"role"`
		Name         string          `json:"name"`
		Description  string          `json:"description,omitzero"`
		Reviews      []PurposeReview `json:"reviews,omitempty"`
		Parents      []string        `json:"parents,omitempty"`
		MaxActive    int             `json:"max_active,omitzero"`
		MaxPerParent int             `json:"max_per_parent,omitzero"`
		Exceeds      []string        `json:"exceeds,omitempty"`
	}
	var list []summary
	type unavailable struct {
		ID           string   `json:"purpose_id"`
		Reason       string   `json:"reason"`
		Parents      []string `json:"parents,omitempty"`
		MaxActive    int      `json:"max_active,omitzero"`
		MaxPerParent int      `json:"max_per_parent,omitzero"`
		Exceeds      []string `json:"exceeds,omitempty"`
	}
	var report struct {
		Caller      string        `json:"caller_purpose"`
		Count       int           `json:"planned_count,omitzero"`
		Available   []summary     `json:"available"`
		Unavailable []unavailable `json:"unavailable"`
	}
	for _, p := range entries {
		report.Caller = p.CallerPurpose
		var reason string
		switch {
		case p.Disabled:
			reason = "disabled"
		case !p.allowsParent():
			reason = "purpose_parent_mismatch"
		case templateForPurpose(templates, p.Role) == "":
			reason = "purpose_role_unavailable"
		}
		if reason != "" {
			if all || plannedCount > 0 {
				u := unavailable{ID: p.ID, Reason: reason}
				if !p.Disabled {
					u.Parents, u.MaxActive, u.MaxPerParent = p.Parents, p.MaxActive, p.MaxPerParent
					u.Exceeds = p.exceededLimits(plannedCount)
				}
				report.Unavailable = append(report.Unavailable, u)
			}
			continue
		}
		list = append(list, summary{ID: p.ID, Role: p.Role, Name: p.Name, Description: p.Description, Reviews: p.Reviews,
			Parents: p.Parents, MaxActive: p.MaxActive, MaxPerParent: p.MaxPerParent, Exceeds: p.exceededLimits(plannedCount)})
	}
	// Preserve the selectable-only array for existing clients.
	var result any = list
	if all || plannedCount > 0 {
		report.Available, report.Count = list, plannedCount
		result = report
	}
	data, err := json.Marshal(result)
	return string(data), err
}

// The request is for a single parent. Configured caps are not a promise of
// free slots. Actual admission stays in the tree queue.
func (p Purpose) exceededLimits(n int) []string {
	var out []string
	if p.MaxPerParent > 0 && n > p.MaxPerParent {
		out = append(out, "max_per_parent")
	}
	if p.MaxActive > 0 && n > p.MaxActive {
		out = append(out, "max_active")
	}
	return out
}

// ResolveStart snapshots a purpose once, before runtime binding and queue
// admission. Neither recovery nor replay needs the original settings file.
func (o StartOptions) ResolveStart(ctx context.Context, owner session.ID, templates map[string]Template, name string) (string, Template, error) {
	fail := func(code, hint string) (string, Template, error) {
		return "", Template{}, &RuntimeError{Code: code, Hint: hint}
	}
	var match Purpose
	if o.PurposeID != "" {
		if o.Purposes == nil {
			return fail("purposes_unavailable", "用途設定が利用できません")
		}
		entries, err := o.Purposes(ctx, owner)
		if err != nil {
			return "", Template{}, err
		}
		for _, p := range entries {
			if p.ID == o.PurposeID && !p.Disabled {
				match = p
				break
			}
		}
		if match.ID == "" {
			return fail("unknown_purpose", fmt.Sprintf("用途 %q は未登録または無効です", o.PurposeID))
		}
		if !match.allowsParent() {
			hint := "指定された統括の配下で起動してください"
			if len(match.Parents) == 1 && match.Parents[0] == "main" {
				hint = "メイン統括から直接起動してください"
			} else if match.CallerPurpose == "" {
				hint = "親の用途が未指定です。指定された用途で統括を起動してください"
			}
			caller := match.CallerPurpose
			if caller == "" {
				caller = "未指定"
			}
			return fail("purpose_parent_mismatch", fmt.Sprintf("「%s」は現在の親（%s）から起動できません。指定可能な親は %s です。%s", match.Name, caller, strings.Join(match.Parents, ", "), hint))
		}
		if name == "" || name == "*" || name == match.Role {
			name = templateForPurpose(templates, match.Role)
			if name == "" {
				return fail("purpose_role_unavailable", fmt.Sprintf("用途 %q の実行種類 %q はこの階層で利用できません", match.ID, match.Role))
			}
		} else if RoleGroup(name) != match.Role {
			return fail("purpose_role_mismatch", fmt.Sprintf("用途 %q の実行種類 %q とテンプレート %q が一致しません", match.ID, match.Role, name))
		}
	}
	base, ok := templates[name]
	if !ok {
		return fail("invalid_template", "")
	}
	if match.ID != "" {
		base.PurposeID, base.PurposeRevision = match.ID, match.Revision
		base.PurposeChoice = match.First
		base.PurposeMaxActive, base.PurposeMaxPerParent = match.MaxActive, match.MaxPerParent
		base.PurposeFallbacks = slices.Clone(match.Fallbacks)
		base.nextChoice = match.Next
	}
	return name, base, nil
}

// PurposeError adds a next-choice hint without authorizing any fallback.
func (t Template) PurposeError(err error, requested *RuntimeRequest) error {
	if err == nil || t.PurposeID == "" {
		return err
	}
	r, ok := err.(*RuntimeError)
	if !ok || r.Code == "permission_denied" {
		return err
	}
	hint := fmt.Sprintf("用途 %q", t.PurposeID)
	explicit := requested != nil && (requested.Provider != "" || requested.Model != "")
	if explicit {
		hint += fmt.Sprintf(" の起動時指定（接続 %q、モデル %q）", requested.Provider, requested.Model)
	} else if first := t.PurposeChoice; first != nil {
		hint += fmt.Sprintf(" の第1候補 %s/%s", first.Provider, first.Model)
	}
	if r.Hint != "" {
		hint += "。" + r.Hint
	}
	if next := t.nextChoice; !explicit && next != nil {
		hint += fmt.Sprintf("。手動切替の候補は %s/%s です。/model の用途設定で変更できます", next.Provider, next.Model)
	}
	return &RuntimeError{Code: r.Code, Hint: hint}
}
