package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/opencodego"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

// childRoleFixture holds a Host, a parent Session and role settings whose
// provider, model and effort differ per role, so a child's selection shows
// which role it took.
type childRoleFixture struct {
	c      agentrunner.RuntimeConfig
	scope  subagentModelScope
	parent *host.Session
	path   string
}

const (
	workerModel     = "worker-model"
	collectorModel2 = "collector-model"
)

// roleChoices are the fixture's role settings: lead on Codex, worker on
// OpenCode Go and collector on Ollama, each with its own model and effort.
func roleChoices() subagentModel {
	saved := subagentModel{Version: 1, Provider: "openai-codex"}
	saved.setRole("lead", subagentModelChoice{Provider: "openai-codex", Model: leadModel, Effort: "max"})
	saved.setRole("worker", subagentModelChoice{Provider: opencodego.ProviderID, Model: workerModel, Effort: "high"})
	saved.setRole("collector", subagentModelChoice{Provider: "ollama", Model: collectorModel2, Effort: "low"})
	return saved
}

// roleSelection is what a start of this template must record: its own role's
// settings, and the template's own effort when the role sets none.
func roleSelection(name string) sessionstore.RuntimeSelection {
	saved := roleChoices()
	group := subagent.RoleGroup(name)
	choice := saved.choice(group)
	return sessionstore.RuntimeSelection{Version: 1, Provider: choice.Provider, Model: choice.Model, Effort: choice.Effort}
}

func newChildRoleFixture(t *testing.T) *childRoleFixture {
	t.Helper()
	cfg := codexServeConfiguration(t.TempDir(), "https://codex.invalid")
	cfg.Providers = map[string]agentrunner.ProviderRuntime{
		opencodego.ProviderID: {Provider: openCodeGoRoute(workerModel)},
		"ollama": {Provider: provider.Selection{Version: 1, Provider: "ollama", Model: provider.Model{ID: collectorModel2}, Endpoint: "http://127.0.0.1:11434",
			Auth: credential.Reference{Method: credential.None}, Source: "test", MaxAttempts: 1}},
	}
	registry, err := registeredProviders(cfg.Runtime, cfg.Providers)
	if err != nil {
		t.Fatal(err)
	}
	c := agentrunner.RuntimeConfig{
		Identity: cfg.Runtime, Providers: registry, Backends: cfg.Providers, SessionDirectory: t.TempDir(), BuiltinSubagents: true,
		Credentials: credential.ResolverFunc(func(context.Context, credential.Reference) (credential.Material, error) {
			return credential.Material{}, nil
		}),
		Catalogs: map[string]func(context.Context) (modelcatalog.Catalog, error){},
	}
	for id, model := range map[string]string{"openai-codex": leadModel, opencodego.ProviderID: workerModel, "ollama": collectorModel2} {
		c.Catalogs[id] = func(context.Context) (modelcatalog.Catalog, error) {
			return modelcatalog.Catalog{Available: true, Authoritative: true, Models: []modelcatalog.Model{{ID: model, Efforts: []llm.ReasoningEffort{"low", "medium", "high", "max"}, DefaultEffort: "medium"}}}, nil
		}
	}
	build, raw, err := agentrunner.NewRuntimeFactory(c)
	if err != nil {
		t.Fatal(err)
	}
	h, err := host.New(t.Context(), host.Config{Directory: c.SessionDirectory, Build: build})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	parent, err := h.Create(t.Context(), host.Options{ID: "parent", Configuration: raw, Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "subagent-model.json")
	if err := writeSubagentModel(path, roleChoices()); err != nil {
		t.Fatal(err)
	}
	return &childRoleFixture{c: c, scope: subagentModelScope{defaultFile: path, sessionDirectory: c.SessionDirectory}, parent: parent, path: path}
}

// childTemplateForRole is a start's template as the Host passes it: the
// built-in template's own default model and effort.
func (f *childRoleFixture) childTemplateForRole(t *testing.T, name string) subagent.Template {
	t.Helper()
	identity := f.c.Identity
	identity.SystemPrompt = workerPrompt
	if name == "collector" {
		identity.SystemPrompt = collectorPrompt
	} else if name == "lead" {
		identity.SystemPrompt = leadPrompt
	}
	_, runtime, err := agentrunner.NewRuntimeFactory(agentrunner.RuntimeConfig{Identity: identity, Providers: f.c.Providers, SessionDirectory: f.c.SessionDirectory, Credentials: f.c.Credentials})
	if err != nil {
		t.Fatal(err)
	}
	model, effort := leadModel, leadEffort
	if name == "collector" {
		model, effort = collectorModel, collectorEffort
	}
	return subagent.Template{Workspace: identity.Workspace, Runtime: runtime, Policy: permission.Config{Tools: []string{"Finish"}},
		Default: &subagent.RuntimeRequest{Provider: "openai-codex", Model: model, Effort: effort}}
}

// A worker or collector the main Session starts takes its own role's provider,
// model and effort, while its layer still records the lead ancestry. A lead
// template, a worker below a lead, and a per-start request keep their rules.
func TestChildRoleSelectionFollowsResolvedLayer(t *testing.T) {
	f := newChildRoleFixture(t)
	for _, parentLayer := range []string{"main", "lead", "worker", "collector"} {
		for _, name := range []string{"lead", "worker-low", "worker-max", "collector"} {
			t.Run(parentLayer+"/"+name, func(t *testing.T) {
				base := f.childTemplateForRole(t, name)
				resolve := childRuntimeResolverForLayer(f.c, f.scope, parentLayer)
				chosen, err := resolve(t.Context(), f.parent, name, base, nil)
				if err != nil {
					t.Fatal(err)
				}
				wantLayer := subagent.RoleGroup(name)
				if parentLayer == "main" && wantLayer != "lead" {
					wantLayer = "lead"
				}
				want := roleSelection(name)
				selection := sessionstore.SelectionFromConfiguration(chosen.Runtime)
				if chosen.Layer != wantLayer || selection == nil || selection.Provider != want.Provider || selection.Model != want.Model || selection.Effort != want.Effort {
					t.Fatalf("layer=%q selection=%+v; want %s / %s / %s / %s", chosen.Layer, selection, wantLayer, want.Provider, want.Model, want.Effort)
				}
				// The lead's own template carries its workers; the others replay alone.
				if name != "lead" {
					if err := childTemplateValidator(f.c)(base, chosen); err != nil {
						t.Fatal("recorded layer/runtime rejected during replay", err)
					}
				}
				// Full per-start runtime requests keep their existing selection rules.
				explicit := &subagent.RuntimeRequest{Provider: opencodego.ProviderID, Model: workerModel, Effort: "low"}
				chosen, err = resolve(t.Context(), f.parent, name, base, explicit)
				selection = sessionstore.SelectionFromConfiguration(chosen.Runtime)
				if err != nil || chosen.Layer != wantLayer || selection == nil || selection.Provider != explicit.Provider || selection.Model != explicit.Model || selection.Effort != explicit.Effort {
					t.Fatalf("explicit request changed: %+v layer=%q err=%v", selection, chosen.Layer, err)
				}
				// The optional layer does not invalidate old recorded configurations.
				legacy := chosen
				legacy.Layer = ""
				if name != "lead" {
					if err := childTemplateValidator(f.c)(base, legacy); err != nil {
						t.Fatal("legacy start rejected", err)
					}
				}
				encoded, err := json.Marshal(chosen)
				if err != nil {
					t.Fatal(err)
				}
				var decoded subagent.Template
				if err := json.Unmarshal(encoded, &decoded); err != nil || decoded.Layer != wantLayer {
					t.Fatal("layer lost on persistence", err)
				}
			})
		}
	}
}

// An unavailable role route refuses the start instead of falling back to the
// lead's or another connection, whoever starts the child.
func TestChildRoleSelectionDoesNotFallBack(t *testing.T) {
	f := newChildRoleFixture(t)
	unavailable := f.c
	unavailable.Health = map[string]func(context.Context) error{opencodego.ProviderID: func(context.Context) error { return errors.New("worker disconnected") }}
	for _, parentLayer := range []string{"main", "lead"} {
		base := f.childTemplateForRole(t, "worker-low")
		_, err := childRuntimeResolverForLayer(unavailable, f.scope, parentLayer)(t.Context(), f.parent, "worker-low", base, nil)
		var refusal *subagent.RuntimeError
		if !errors.As(err, &refusal) || refusal.Code != "provider_unavailable" {
			t.Fatalf("%s: an unavailable role fell back: %v", parentLayer, err)
		}
	}
}

// A built-in child with no role settings file keeps the template's own default
// model and effort on the Session's connection.
func TestBuiltinChildWithoutRoleSettingsKeepsTemplateDefault(t *testing.T) {
	f := newChildRoleFixture(t)
	base := f.childTemplateForRole(t, "worker-medium")
	base.Default = &subagent.RuntimeRequest{Provider: "openai-codex", Model: leadModel, Effort: "medium"}
	chosen, err := childRuntimeResolverForLayer(f.c, subagentModelScope{}, "main")(t.Context(), f.parent, "worker-medium", base, nil)
	if err != nil {
		t.Fatal(err)
	}
	selection := sessionstore.SelectionFromConfiguration(chosen.Runtime)
	if selection == nil || selection.Provider != "openai-codex" || selection.Model != leadModel || selection.Effort != "medium" || chosen.Layer != "lead" {
		t.Fatalf("built-in default changed: layer=%q selection=%+v", chosen.Layer, selection)
	}
}

// A continue reuses the complete start plan, including the original lead
// instructions and the worker settings as they were at the time.
func TestBuiltinLeadReplaysBeforeTaskTitles(t *testing.T) {
	f := newChildRoleFixture(t)
	base := f.childTemplateForRole(t, "lead")
	base.Subagents = map[string]subagent.Template{
		"worker-low": f.childTemplateForRole(t, "worker-low"),
		"collector":  f.childTemplateForRole(t, "collector"),
	}
	validate := childTemplateValidator(f.c)
	resolve := childRuntimeResolverForLayer(f.c, f.scope, "main")
	for _, tc := range []struct {
		name    string
		request *subagent.RuntimeRequest
	}{
		{"saved roles", nil},
		{"provider override", &subagent.RuntimeRequest{Provider: opencodego.ProviderID, Model: workerModel, Effort: "low"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current, err := resolve(t.Context(), f.parent, "lead", base, tc.request)
			if err != nil {
				t.Fatal(err)
			}
			if err = validate(base, current); err != nil {
				t.Fatal("current lead", err)
			}
			var run agentrunner.RuntimeIdentity
			if err = json.Unmarshal(current.Runtime, &run); err != nil {
				t.Fatal(err)
			}
			const title = "- For a Japanese task, set its title to 4–8 kanji describing the target and action (e.g. 会話履歴復元). Reuse it on retries and keep full instructions in the task.\n"
			if !strings.Contains(run.SystemPrompt, title) {
				t.Fatal("new lead omitted task titles")
			}
			run.SystemPrompt = strings.Replace(run.SystemPrompt, title, "", 1)
			recorded := current
			recorded.Runtime, err = json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			before := string(recorded.Runtime)
			if err = validate(base, recorded); err != nil {
				t.Fatal("previous lead", err)
			}
			if string(recorded.Runtime) != before {
				t.Fatal("recorded prompt rewritten")
			}
			operator := f.c
			operator.BuiltinSubagents = false
			validateOperator := childTemplateValidator(operator)
			if err := validateOperator(current, current); err != nil {
				t.Fatal("exact operator instructions", err)
			}
			if validateOperator(current, recorded) == nil {
				t.Fatal("accepted change to operator instructions")
			}
			changed := recorded
			changed.Policy.NetworkUnrestricted = true
			if validate(base, changed) == nil {
				t.Fatal("accepted changed permissions")
			}
			for _, field := range []string{"endpoint", "instructions"} {
				modified := run
				switch field {
				case "endpoint":
					modified.Provider.Endpoint = "https://other.invalid"
				case "instructions":
					modified.SystemPrompt += "\nOther instructions."
				}
				changed = recorded
				changed.Runtime, err = json.Marshal(modified)
				if err != nil {
					t.Fatal(err)
				}
				if validate(base, changed) == nil {
					t.Fatalf("accepted changed %s", field)
				}
			}
		})
	}
}
