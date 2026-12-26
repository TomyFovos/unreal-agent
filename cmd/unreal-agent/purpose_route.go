package main

import (
	"context"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

// childPurposes keeps disabled IDs for explicit diagnostics only. A lead
// and its parent use the same scope, even via a CLI child's local gateway.
func (s subagentModelScope) childPurposes(ctx context.Context, id session.ID) ([]subagent.Purpose, error) {
	cfg, err := s.purposes(ctx, id)
	if err != nil {
		return nil, &subagent.RuntimeError{Code: "purposes_unreadable", Hint: "用途設定を読み取れません。/model で設定を確認してください"}
	}
	// Resolve names from the same revision as the role choices. Renaming a
	// participant must not break a saved team or freeze its previous name.
	var reviews map[string][]subagent.PurposeReview
	if len(cfg.Reviews) > 0 {
		names := make(map[string]string, len(cfg.Purposes))
		for _, def := range cfg.Purposes {
			names[def.ID] = def.Name
		}
		reviews = make(map[string][]subagent.PurposeReview)
		for _, review := range cfg.Reviews {
			group := subagent.PurposeReview{Name: review.Name}
			for _, member := range review.Members {
				group.Members = append(group.Members, subagent.ReviewMember{ID: member, Name: names[member]})
			}
			for _, member := range review.Members {
				reviews[member] = append(reviews[member], group)
			}
		}
	}
	// A legacy lead without a purpose cannot impersonate a named lead.
	parent := "main"
	if s.parent != "" {
		parent = s.parentPurpose
	}
	var result []subagent.Purpose
	for _, def := range cfg.Purposes {
		if def.Role == "main" {
			continue
		}
		if def.Disabled {
			result = append(result, subagent.Purpose{ID: def.ID, CallerPurpose: parent, Disabled: true})
			continue
		}
		p := subagent.Purpose{
			ID: def.ID, Name: def.Name, Role: def.Role, Description: def.Description,
			Revision: cfg.Revision, Reviews: reviews[def.ID], CallerPurpose: parent,
			Parents: def.Parents, MaxActive: def.MaxActive, MaxPerParent: def.MaxPerParent,
		}
		for i, c := range def.Candidates {
			selection := &subagent.PurposeCandidate{Provider: c.Provider, Model: c.Model, Effort: c.Effort, Fast: c.Fast}
			switch {
			case i == 0:
				p.First = selection
			case c.AllowFallback:
				p.Fallbacks = append(p.Fallbacks, *selection)
			case p.Next == nil:
				// The manual hint should not offer an already attempted fallback.
				p.Next = selection
			}
		}
		result = append(result, p)
	}
	return result, nil
}
