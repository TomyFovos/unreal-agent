//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

// A lead can change the backend of a worker without changing the worker's
// purpose. The saved parent and queue limits still apply to the explicit start.
func TestNestedPurposeExplicitModel(t *testing.T) {
	f := newVersionRewriteFixture(t, subagentModelChoice{Provider: parentProv, Model: parentModel})
	scope := f.scope()
	cfg, err := scope.purposes(t.Context(), f.parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range cfg.Purposes {
		p := &cfg.Purposes[i]
		if p.ID == "implementation" {
			p.Parents = []string{"implementation-lead"}
			p.MaxActive, p.MaxPerParent = 12, 3
			p.Candidates = []subagentModelChoice{
				{Provider: parentProv, Model: parentModel},
				{Provider: astraProv, Model: newAstra, AllowFallback: true},
			}
		}
	}
	cfg, err = scope.savePurposes(f.parent.ID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	base := f.template(t, "worker-low")
	base.Default = nil
	templates := map[string]subagent.Template{"worker-low": base}
	runtime := f.c
	configureWorkerModels(&runtime, f.modelFile, nil, subagent.ChildConfig{ParentID: f.parent.ID, PurposeID: "implementation-lead", Layer: "lead"})
	opts := subagent.StartOptions{PurposeID: "implementation", Purposes: runtime.ChildPurposes}
	name, tmpl, err := opts.ResolveStart(t.Context(), f.parent.ID, templates, "worker-low")
	if err != nil {
		t.Fatal(err)
	}
	req := &subagent.RuntimeRequest{Provider: astraProv, Model: newAstra, Effort: "high"}
	chosen, err := runtime.ResolveChildRuntime(t.Context(), f.parent, name, tmpl, req)
	if err != nil {
		t.Fatal(err)
	}
	sel := selectionOf(t, chosen)
	if sel.Provider != req.Provider || sel.Model != req.Model || sel.Effort != req.Effort || chosen.PurposeID != opts.PurposeID ||
		chosen.PurposeRevision != cfg.Revision || chosen.PurposeMaxActive != 12 || chosen.PurposeMaxPerParent != 3 ||
		chosen.PurposeChoice == nil || chosen.PurposeChoice.Model != parentModel {
		t.Fatalf("lost purpose or explicit selection: %+v, purpose %q, limits %d/%d", sel, chosen.PurposeID, chosen.PurposeMaxActive, chosen.PurposeMaxPerParent)
	}
	if err = runtime.ValidateChildTemplate(base, chosen); err != nil {
		t.Fatal(err)
	}
	// A failed explicit choice must not silently run an authorized alternative.
	calls := 0
	runtime.Health[astraProv] = func(context.Context) error { calls++; return nil }
	_, err = runtime.ResolveChildRuntime(t.Context(), f.parent, name, tmpl, &subagent.RuntimeRequest{Provider: parentProv, Model: "missing"})
	if err == nil || calls != 0 {
		t.Fatalf("unexpected fallback: calls=%d err=%v", calls, err)
	}
	reject := func(template, code string) {
		t.Helper()
		_, _, err := opts.ResolveStart(t.Context(), f.parent.ID, templates, template)
		var re *subagent.RuntimeError
		if !errors.As(err, &re) || re.Code != code {
			t.Fatalf("expected %s, got %v", code, err)
		}
	}
	reject("lead", "purpose_role_mismatch")
	configureWorkerModels(&runtime, f.modelFile, nil, subagent.ChildConfig{ParentID: f.parent.ID, PurposeID: "verification-lead", Layer: "lead"})
	opts.Purposes = runtime.ChildPurposes
	reject("worker-low", "purpose_parent_mismatch")
}
