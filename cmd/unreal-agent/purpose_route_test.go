//go:build linux || darwin

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

// A root starts two separate leads via the CLI. Each lead discovers and
// delegates to a new purpose through a real child process and native tool.
// All catalog and model responses come from loopback test fixtures.
func TestPurposeRoutingAcrossCLIAndNativeStarts(t *testing.T) {
	t.Parallel()
	// In a distribution without this connection, the stored route must
	// stop at the distribution boundary even if a second choice was granted.
	if !buildfeatures.OpenCodeGoEnabled {
		f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: newAstra})
		base := f.template(t, "worker-low")
		base.PurposeID = "perf-review"
		base.PurposeChoice = &subagent.PurposeCandidate{Provider: "opencode-go", Model: "deepseek-v4.1-flash"}
		base.PurposeFallbacks = []subagent.PurposeCandidate{{Provider: astraProv, Model: newAstra}}
		_, notes, err := f.resolve(t, "worker-low", base, nil)
		if err == nil || !strings.Contains(err.Error(), buildfeatures.OpenCodeGoDisabledCode) || len(notes) != 0 {
			t.Fatalf("disabled route switched or was accepted: %v %+v", err, notes)
		}
		return
	}
	h := startOpenCodeGoChildren(t, true, false, true)
	h.designer(t)
	h.gpt.mu.Lock()
	h.gpt.routingOnly, h.gpt.leadChildTemplate, h.gpt.leadChildPurpose = true, "*", "perf-review"
	h.gpt.mu.Unlock()
	dir := filepath.Join(h.directory, "sessions")
	scope := subagentModelScope{defaultFile: h.modelFile, sessionDirectory: dir}
	cfg, err := scope.purposes(t.Context(), "designer")
	if err != nil {
		t.Fatal(err)
	}
	lead := subagentModelChoice{Provider: astraProv, Model: leadModel, Effort: "max"}
	review := subagentModelChoice{Provider: "opencode-go", Model: "deepseek-v4.1-flash", Effort: "max"}
	cfg.Purposes[1].Candidates = []subagentModelChoice{lead}
	cfg.Purposes[2].Disabled = true
	cfg.Purposes = append(cfg.Purposes, purposeDefinition{ID: "perf-review", Name: "性能検証", Role: "worker", Candidates: []subagentModelChoice{review, lead}})
	cfg, err = scope.savePurposes("designer", cfg)
	if err != nil {
		t.Fatal(err)
	}
	list := h.mustCLI(t, "", "purposes")
	if !strings.Contains(list, "perf-review") || !strings.Contains(list, "性能検証") || strings.Contains(list, `"main"`) || strings.Contains(list, `"implementation"`) || strings.Contains(list, "deepseek") {
		t.Fatalf("unexpected purpose list %s", list)
	}
	diagnostic := h.mustCLI(t, "", "purposes", "--all", "--count", "6")
	if !strings.Contains(diagnostic, `"caller_purpose":"main"`) || !strings.Contains(diagnostic, `"planned_count":6`) || !strings.Contains(diagnostic, `"purpose_id":"implementation","reason":"disabled"`) || strings.Contains(diagnostic, "deepseek") {
		t.Fatal("unexpected purpose diagnostics", diagnostic)
	}
	for _, invalid := range [][]string{{"purposes", "--count", "0"}, {"purposes", "--count", "-1"}, {"providers", "--all"}} {
		if _, err := h.cli(t, "", invalid...); err == nil {
			t.Fatalf("accepted invalid discovery args %v", invalid)
		}
	}
	for _, tc := range []struct{ id, template, code string }{
		{"implementation", "worker-low", "unknown_purpose"},
		{"not-registered", "worker-low", "unknown_purpose"},
		{"perf-review", "lead", "purpose_role_mismatch"},
	} {
		out, err := h.cli(t, "must not start", "start", "--purpose-id", tc.id, "--template", tc.template)
		if err == nil || !strings.Contains(out, tc.code) {
			t.Fatalf("unexpected %s: %v", out, err)
		}
	}
	var handles []string
	for _, work := range []string{"A", "B"} {
		started := h.mustCLI(t, "Start independent review.", "start", "--purpose-id", "implementation-lead", "--purpose", "keep this brief", "--work-id", work)
		matches := childHandle.FindStringSubmatch(started)
		if len(matches) != 2 {
			t.Fatal(started)
		}
		handles = append(handles, matches[1])
	}
	if handles[0] == handles[1] {
		t.Fatal("shared handle")
	}
	for _, handle := range handles {
		leadID := subagent.ChildID("designer", operation.ID(handle))
		waitInteractiveContext(t, func(ctx context.Context) bool {
			view, err := subagent.ReadChildSnapshot(ctx, dir, leadID)
			if err != nil || view.Configuration == nil {
				return false
			}
			if view.Configuration.PurposeID != "implementation-lead" || view.Configuration.PurposeRevision != cfg.Revision {
				t.Fatalf("lead lost settings %s@%d", view.Configuration.PurposeID, view.Configuration.PurposeRevision)
			}
			for _, item := range view.View.History.Items {
				if status, ok := item.Data.(sessionstore.ToolCallStatus); ok && status.Status.Error != "" {
					t.Fatalf("%s: %s", status.CallID, status.Status.Error)
				}
			}
			discovered, delegated := false, false
			for _, op := range view.View.Operations {
				if op.ToolName != "SubagentStart" {
					continue
				}
				plan, err := subagent.DecodePlan(op)
				if err != nil {
					t.Fatal(err)
				}
				if plan.Action == "purposes" {
					state, err := operation.DecodeRemoteJobState(op)
					if err != nil {
						t.Fatal(err)
					}
					discovered = strings.Contains(state.TerminalResult, "perf-review") && !strings.Contains(state.TerminalResult, "implementation-lead")
					continue
				}
				if plan.WorkID != "nested-test" || plan.Configuration.PurposeID != "perf-review" || plan.Configuration.PurposeRevision != cfg.Revision {
					t.Fatalf("lost purpose or work link %q %q@%d", plan.WorkID, plan.Configuration.PurposeID, plan.Configuration.PurposeRevision)
				}
				child, err := subagent.ReadChildSnapshot(ctx, dir, subagent.ChildID(leadID, op.ID))
				if err != nil || child.Configuration == nil {
					return false
				}
				selected := sessionstore.SelectionFromConfiguration(child.Configuration.Runtime)
				if selected == nil || selected.Provider != review.Provider || selected.Model != review.Model || selected.Effort != review.Effort || child.Configuration.PurposeID != "perf-review" || child.Configuration.Layer != "worker" {
					t.Fatalf("wrong nested worker: %+v %s %s", selected, child.Configuration.PurposeID, child.Configuration.Layer)
				}
				delegated = true
			}
			return discovered && delegated
		})
		h.waitReport(t, handle, "lead done")
	}
	h.server.check(t)
}

func TestPurposeChoicePrecedenceAndUpgrade(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{Provider: astraProv, Model: newAstra, Effort: "high"})
	scope := f.scope()
	cfg, err := scope.purposes(t.Context(), f.parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Purposes[3].Candidates = []subagentModelChoice{{Provider: astraProv, Model: oldAstra, Effort: "low", Fast: true}, {Provider: "backup", Model: "choice-two"}}
	cfg, err = scope.savePurposes(f.parent.ID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	opts := subagent.StartOptions{PurposeID: "review", Purposes: scope.childPurposes}
	templates := map[string]subagent.Template{"worker-low": f.template(t, "worker-low")}
	name, base, err := opts.ResolveStart(t.Context(), f.parent.ID, templates, "*")
	if err != nil {
		t.Fatal(err)
	}
	chosen, notes, err := f.resolve(t, name, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sel := selectionOf(t, chosen); sel.Model != newAstra || sel.Effort != "low" || sel.Fast || len(notes) != 1 || notes[0].Source != "purpose review" || chosen.PurposeChoice.Model != oldAstra {
		t.Fatalf("selected %+v notes %+v", sel, notes)
	}
	explicit, _, err := f.resolve(t, name, base, &subagent.RuntimeRequest{Provider: astraProv, Model: newAstra, Effort: "high"})
	if err != nil || selectionOf(t, explicit).Effort != "high" {
		t.Fatalf("explicit selection %v", err)
	}
	cfg.Purposes[3].Candidates[0].Model = "unavailable"
	if _, err = scope.savePurposes(f.parent.ID, cfg); err != nil {
		t.Fatal(err)
	}
	if err = childTemplateValidator(f.c)(templates[name], chosen); err != nil {
		t.Fatalf("frozen runtime failed replay: %v", err)
	}
	_, base, err = opts.ResolveStart(t.Context(), f.parent.ID, templates, name)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = f.resolve(t, name, base, nil)
	if err == nil || !strings.Contains(base.PurposeError(err, nil).Error(), "backup/choice-two") || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("should refuse and name next choice: %v", base.PurposeError(err, nil))
	}
}
