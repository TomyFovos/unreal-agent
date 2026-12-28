package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/delegation"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/opencodego"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

// Only built-in GPT defaults follow the parent's explicit connection choice.
// The caller resolves any consented alternative first. Explicit operator
// templates and recorded children retain their own selections.
func builtinGPTTemplate(c agentrunner.RuntimeConfig, template subagent.Template, id string) (subagent.Template, error) {
	// A named API connection has a closed model list. Do not bind temporary
	// GPT template IDs to that connection. boundChildRuntime will bind the
	// explicit choice after catalog validation, including for nested workers.
	if provider.IsCompatible(id) {
		return template, nil
	}
	if buildfeatures.Disabled(id) {
		return template, disabledChildError()
	}
	backend, err := c.ProviderRuntime(id)
	if err != nil {
		return template, &subagent.RuntimeError{Code: "provider_unavailable", Hint: childProviderHint(id, true, modelcatalog.AuthRequired)}
	}
	var identity agentrunner.RuntimeIdentity
	if err = json.Unmarshal(template.Runtime, &identity); err != nil {
		return template, err
	}
	model := identity.Provider.Model.ID
	identity.Provider = backend.Provider
	identity.Provider.Model.ID = model
	identity.Claude, identity.Copilot = backend.Claude, backend.Copilot
	registry, err := c.Providers.WithModel(identity.Provider)
	if err != nil {
		return template, err
	}
	_, raw, err := agentrunner.NewRuntimeFactory(agentrunner.RuntimeConfig{Identity: identity, Providers: registry, Credentials: c.Credentials, SessionDirectory: c.SessionDirectory})
	if err != nil {
		return template, err
	}
	template.Runtime = raw
	if template.Default != nil {
		choice := *template.Default
		choice.Provider = id
		template.Default = &choice
	}
	if len(template.Subagents) > 0 {
		workers := make(map[string]subagent.Template, len(template.Subagents))
		for name, worker := range template.Subagents {
			workers[name], err = builtinGPTTemplate(c, worker, id)
			if err != nil {
				return template, err
			}
		}
		template.Subagents = workers
	}
	return template, nil
}

func builtinGPTProvider(owner *host.Session) string {
	active, _ := owner.RuntimeSelection()
	if active != nil && active.Provider == "openai" {
		return "openai"
	}
	return "openai-codex"
}

// A lead keeps its own runtime, and each new worker uses its Session's
// current role choice. Provider registrations and catalog readers are
// process configuration, outside the lead's recorded runtime identity.
func configureWorkerModels(c *agentrunner.RuntimeConfig, modelFile string, sources map[string]credential.Source, parent subagent.ChildConfig) {
	if _, err := c.ProviderRuntime(opencodego.ProviderID); err == nil {
		models := &openCodeGoCatalog{url: openCodeGoModelsURL(serveConfiguration{Runtime: c.Identity, Providers: c.Backends})}
		c.Catalogs[opencodego.ProviderID] = func(ctx context.Context) (modelcatalog.Catalog, error) { return models.read(ctx, false) }
	}
	c.Health = map[string]func(context.Context) error{}
	if backend, err := c.ProviderRuntime(claudeagent.ProviderID); err == nil && backend.Claude != nil {
		models := &claudeCatalog{binary: backend.Claude.Binary}
		c.Health[claudeagent.ProviderID] = models.check
		c.Catalogs[claudeagent.ProviderID] = func(ctx context.Context) (modelcatalog.Catalog, error) { return models.read(ctx, false) }
	}
	if backend, err := c.ProviderRuntime(copilotagent.ProviderID); err == nil && backend.Copilot != nil {
		models := &copilotCatalog{binary: backend.Copilot.Binary}
		c.Health[copilotagent.ProviderID] = models.check
		c.Catalogs[copilotagent.ProviderID] = func(ctx context.Context) (modelcatalog.Catalog, error) { return models.read(ctx, false) }
	}
	backends := maps.Clone(c.Backends)
	if backends == nil {
		backends = map[string]agentrunner.ProviderRuntime{}
	}
	backends[c.Identity.Provider.Provider] = agentrunner.ProviderRuntime{Provider: c.Identity.Provider, ReasoningEffort: c.Identity.ReasoningEffort, Claude: c.Identity.Claude, Copilot: c.Identity.Copilot}
	for id, p := range backends {
		if b := apiBackendWithModels(p, sources[id], c.Providers.CompatibleModels()); b.Catalog != nil {
			c.Health[id] = b.Check
			c.Catalogs[id] = func(ctx context.Context) (modelcatalog.Catalog, error) { return b.Catalog(ctx, false) }
		}
	}
	parentLayer := parent.Layer
	if parentLayer == "" {
		parentLayer = subagent.RoleGroup(parent.Template)
	}
	models := subagentModelScope{defaultFile: modelFile, sessionDirectory: c.SessionDirectory, parent: parent.ParentID, parentPurpose: parent.PurposeID}
	c.ChildPurposes = models.childPurposes
	resolve := childRuntimeResolverForLayer(*c, models, parentLayer)
	c.ResolveChildRuntime = func(ctx context.Context, owner *host.Session, name string, template subagent.Template, requested *subagent.RuntimeRequest) (subagent.Template, error) {
		// Older leads recorded already bound templates with no Default. Supply
		// the built-in role default only while resolving, preserving their shape
		// for canonical replay and template validation.
		originalDefault := template.Default
		choice := subagent.RuntimeRequest{Provider: "openai-codex", Model: leadModel, Effort: llm.ReasoningEffort(strings.TrimPrefix(name, "worker-"))}
		if name == "collector" {
			choice.Model, choice.Effort = collectorModel, collectorEffort
		}
		template.Default = &choice
		chosen, err := resolve(ctx, owner, name, template, requested)
		chosen.Default = originalDefault
		return chosen, err
	}
	c.ValidateChildTemplate = childTemplateValidator(*c)
}

// childRuntimeResolver binds a child start to a registered backend. With
// role settings, a built-in template and its workers take their choices from
// the top-level Session that owns the start.
func childRuntimeResolver(c agentrunner.RuntimeConfig, modelFile string) subagent.RuntimeResolver {
	models := subagentModelScope{defaultFile: modelFile, sessionDirectory: c.SessionDirectory}
	return childRuntimeResolverForLayer(c, models, "main")
}

// childRuntimeResolverForLayer resolves a start's role from its own template
// and the parent's layer. A worker or collector the main Session starts keeps
// its own role's settings and the template's default model and effort; the
// resolved layer only records the ancestry and keeps deeper selections below
// a lead.
func childRuntimeResolverForLayer(c agentrunner.RuntimeConfig, models subagentModelScope, parentLayer string) subagent.RuntimeResolver {
	resolve := func(ctx context.Context, owner *host.Session, name string, template subagent.Template, requested *subagent.RuntimeRequest, automatic bool) (subagent.Template, error) {
		template.Layer = subagent.ResolveLayer(name, parentLayer)
		roleDefault := template.Default
		// The child follows the Session's mode; only its maximum bounds the start.
		ctx = owner.WithCapabilityPolicy(ctx)
		fail := func(code string) (subagent.Template, error) { return template, &subagent.RuntimeError{Code: code} }
		active, _ := owner.RuntimeSelection()
		if active == nil {
			return fail("selection_unavailable")
		}
		choice := *active
		if roleDefault != nil {
			choice = sessionstore.RuntimeSelection{Version: 1, Provider: roleDefault.Provider, Model: roleDefault.Model, Effort: roleDefault.Effort.Normalize()}
		}
		if c.BuiltinSubagents {
			choice.Provider = builtinGPTProvider(owner)
		}
		var saved subagentModel
		var roleChoice subagentModelChoice
		if models.defaultFile != "" && roleDefault != nil {
			m, e := models.read(ctx, owner.ID)
			if e != nil {
				return fail("subagent_model_unreadable")
			}
			saved, roleChoice = m, m.choice(name)
		}
		// A configured purpose outranks the legacy role. Leave saved intact:
		// a lead's purpose must never change its workers' role defaults.
		if first := template.PurposeChoice; first != nil {
			roleChoice = subagentModelChoice{Provider: first.Provider, Model: first.Model, Effort: first.Effort, Fast: first.Fast}
			choice.Effort = first.Effort
		}
		if roleChoice.Provider != "" {
			choice.Provider = roleChoice.Provider
		}
		if roleChoice.Model != "" {
			choice.Model = roleChoice.Model
		}
		choice.Fast = roleChoice.Fast
		// Which setting supplied this start's model (DESIGN 4-a): a role
		// setting beats the template default, which beats the inherited
		// parent selection. A worker bound below a lead carries its role
		// setting through the lead's saved roles.
		source := modelVersionSource(name, roleDefault, roleChoice, active != nil)
		if template.PurposeChoice != nil {
			source = "purpose " + template.PurposeID
		}
		if requested != nil && requested.Model != "" {
			source = "--model"
		}
		chosen := roleChoice.Model != "" || roleChoice.Effort != "" || roleChoice.Fast
		id := choice.Provider
		if requested != nil && (requested.Provider != "" || requested.Model != "") {
			id = requested.Provider
		}
		if buildfeatures.Disabled(id) {
			return template, disabledChildError()
		}
		// A route the Host is still looking for becomes usable when that search
		// ends: a child start naming it waits for that end instead of failing on
		// a route that is about to be registered (U21). A model named alone is
		// answered from every connection, so it waits for every running search.
		var waitErr error
		if id == "" {
			waitErr = c.AwaitDiscoveries(ctx)
		} else {
			waitErr = c.AwaitDiscovery(ctx, id)
		}
		if waitErr != nil {
			return fail("provider_unavailable")
		}
		policy := permission.FromContext(ctx)
		if policy.CheckTool("SubagentStart") != nil || policy.CheckProcess() != nil {
			return fail("permission_denied")
		}
		for _, name := range template.Policy.Tools {
			if policy.CheckTool(name) != nil {
				return fail("permission_denied")
			}
		}
		backend, model, versionOut, e := selectChildModelOutcome(ctx, c, &choice, requested, active)
		if err := ctx.Err(); err != nil {
			return template, err
		}
		if e != nil {
			var re *subagent.RuntimeError
			if !errors.As(e, &re) {
				return template, e
			}
			if re.Code == "invalid_model" && re.Hint != "" {
				re = &subagent.RuntimeError{Code: re.Code, Hint: fmt.Sprintf("%s の設定。%s", name, re.Hint)}
				e = re
			}
			if versionOut.Unavailable {
				return template, unavailableCandidate{re}
			}
			return template, e
		}
		// Same-family upgrades still apply to normal first choices. An automatic
		// alternative requires an exact grant and cannot inherit a replacement.
		if automatic && (versionOut.Rewritten || model.ID != roleChoice.Model || choice.Provider != roleChoice.Provider || roleChoice.Fast && !model.AllowsFast(choice.Provider)) {
			return template, unavailableCandidate{&subagent.RuntimeError{Code: "invalid_model"}}
		}
		if chosen && choice.Provider == roleChoice.Provider {
			// The saved role effort is what a rewrite carries over (and what
			// the record reports as "from"); record it before the newest
			// model re-checks it below.
			if versionOut.Rewritten && roleChoice.Effort != "" {
				versionOut.FromEffort = roleChoice.Effort
			}
			if template.PurposeChoice != nil || provider.IsCompatible(choice.Provider) {
				// Never carry Fast or reasoning defaults to a different model.
				// A compatible route must not inherit the built-in template's
				// effort just because the operator can now opt in to that level.
				if roleChoice.Effort == "" || requested != nil && requested.Model != "" && requested.Model != roleChoice.Model {
					choice.Effort = model.DefaultEffort
					roleChoice.Effort = ""
				}
				choice.Fast = choice.Fast && model.AllowsFast(choice.Provider) && (requested == nil || requested.Model == "" || requested.Model == roleChoice.Model)
			} else if choice.Provider == opencodego.ProviderID {
				choice.Effort = subagentEffort(name, model)
			} else if roleChoice.Effort == "" && !model.AllowsEffort(choice.Effort) {
				choice.Effort = model.DefaultEffort
			}
			if roleChoice.Effort != "" {
				choice.Effort = roleChoice.Effort
			}
		}
		if requested != nil {
			if requested.Effort != "" {
				choice.Effort = requested.Effort.Normalize()
			} else if requested.Model != "" && !model.AllowsEffort(choice.Effort) {
				choice.Effort = model.DefaultEffort
			}
			choice.Fast = choice.Fast && model.AllowsFast(choice.Provider)
		}
		if choice.Validate() != nil {
			return fail("invalid_selection")
		}
		if !model.AllowsEffort(choice.Effort) {
			// A rewritten start falls back to the newest model's default
			// effort instead of refusing (DESIGN 4-a); every other start
			// keeps refusing unsupported_effort.
			if versionOut.Rewritten {
				choice.Effort = model.DefaultEffort
				versionOut.RewrittenEffort = choice.Effort
			} else {
				hint := childModelProblem(name, choice.Provider, choice.Model, choice.Effort)
				if model.EffortUnknown && provider.IsCompatible(choice.Provider) {
					hint = omitChildEffort
				}
				return template, unavailableCandidate{&subagent.RuntimeError{Code: "unsupported_effort", Hint: hint}}
			}
		}
		if versionOut.Rewritten && !model.AllowsFast(choice.Provider) {
			choice.Fast = false
			versionOut.RewrittenFast = false
		}
		// Record the rewrite / kept-old-version on the parent Session. The
		// note also travels in the start Plan (sink) for the CLI output. A
		// record failure refuses the start: silently losing the notice would
		// misreport which model ran.
		if versionOut.Rewritten {
			note := subagent.ModelVersionNote{
				Kind: llm.ActivityModelVersionRewrite, Source: source, Provider: versionOut.Provider,
				FromModel: versionOut.FromModel, ToModel: versionOut.ToModel,
				FromEffort: string(versionOut.FromEffort), ToEffort: string(choice.Effort),
				FromFast: boolPtr(versionOut.FromFast), ToFast: boolPtr(choice.Fast),
				Template: name, Text: modelVersionRewriteLine(source, versionOut.Provider, versionOut.FromModel, versionOut.ToModel),
			}
			if rc, ok := subagent.ResolverContextFrom(ctx); ok {
				note.Handle = string(rc.Handle)
			}
			recordModelVersionNote(ctx, owner, note)
		} else if versionOut.AllOld {
			note := subagent.ModelVersionNote{
				Kind: llm.ActivityModelVersionOld, Source: source, Provider: versionOut.Provider,
				UsedID: versionOut.FromModel, LatestModel: versionOut.ToModel,
				Template: name, Text: modelVersionOldLine(source, versionOut.Provider, versionOut.FromModel, versionOut.ToModel),
			}
			if rc, ok := subagent.ResolverContextFrom(ctx); ok {
				note.Handle = string(rc.Handle)
			}
			recordModelVersionNote(ctx, owner, note)
		}
		if c.BuiltinSubagents {
			template, e = builtinGPTTemplate(c, template, choice.Provider)
			if e != nil {
				return template, e
			}
		}
		collector := subagentEffort("collector", model)
		retarget := chosen || c.BuiltinSubagents && requested != nil && (requested.Model != "" || requested.Provider != "")
		raw, e := boundChildRuntime(c, template.Runtime, backend, choice, retarget, collector)
		if e != nil {
			return template, e
		}
		template.Runtime = raw
		if (chosen || saved.Roles != nil || retarget) && len(template.Subagents) > 0 {
			workers := make(map[string]subagent.Template, len(template.Subagents))
			// A built-in lead resolves each saved role again in its own
			// process (configureWorkerModels). A retired default must not
			// prevent unrelated work. Keep fixed operator templates strict.
			warned := map[string]bool{}
			unavailable := func(worker, id, model string, effort llm.ReasoningEffort) error {
				role := subagent.RoleGroup(worker)
				hint := childModelProblem(name+" 配下の "+role, id, model, effort)
				if !c.BuiltinSubagents || models.defaultFile == "" || saved.choice(worker).Model == "" {
					code := "invalid_model"
					if effort != "" {
						code = "unsupported_effort"
					}
					return &subagent.RuntimeError{Code: code, Hint: hint}
				}
				if !warned[hint] {
					warned[hint] = true
					recordModelVersionNote(ctx, owner, subagent.ModelVersionNote{
						Kind: llm.ActivityChildModelUnavailable, Template: name, Source: "role " + role + " (lead)",
						Provider: id, FromModel: model, FromEffort: string(effort), Text: hint,
					})
				}
				return nil
			}
			for _, worker := range slices.Sorted(maps.Keys(template.Subagents)) {
				t := template.Subagents[worker]
				workers[worker] = t
				workerChoice := saved.choice(worker)
				id := workerChoice.Provider
				if id == "" {
					id = builtinGPTProvider(owner)
				}
				if buildfeatures.Disabled(id) {
					return template, disabledChildError()
				}
				workerBackend, err := c.ProviderRuntime(id)
				if err != nil {
					continue // report availability when this worker is requested
				}
				var identity agentrunner.RuntimeIdentity
				if json.Unmarshal(t.Runtime, &identity) != nil {
					return fail("invalid_template")
				}
				workerModel, workerEffort := identity.Provider.Model.ID, identity.ReasoningEffort.Normalize()
				if workerChoice.Model != "" {
					workerModel = workerChoice.Model
				}
				// The role effort (when the role sets one) is the setting a
				// rewrite carries over and reports as "from", so apply it
				// before the catalog checks below.
				if workerChoice.Effort != "" {
					workerEffort = workerChoice.Effort
				}
				if id == opencodego.ProviderID || workerChoice.Model != "" || workerChoice.Effort != "" || workerChoice.Fast {
					catalog, err := c.Catalog(ctx, id)
					if err != nil || !catalog.Available {
						continue
					}
					m, err := catalog.FindSelection(workerModel)
					workerRewritten := false
					var workerFromModel, workerToModel string
					workerFromEffort, workerFromFast := workerEffort, workerChoice.Fast
					if err != nil {
						// A superseded worker model rewrites to the newest
						// version instead of failing the lead start
						// (DESIGN 4-a). The settings file is not rewritten.
						if target, ok := supersededTarget(catalog, workerModel); ok {
							if nm, nerr := catalog.FindSelection(target); nerr == nil {
								workerFromModel, workerToModel = workerModel, target
								workerModel, m, err = target, nm, nil
								workerRewritten = true
								if !m.AllowsEffort(workerEffort) {
									workerEffort = m.DefaultEffort
								}
								if !m.AllowsFast(id) {
									workerChoice.Fast = false
								}
							}
						}
					}
					if err != nil {
						if problem := unavailable(worker, id, workerModel, ""); problem != nil {
							return template, problem
						}
						continue // saved choice remains authoritative when this worker is requested
					}
					if id == opencodego.ProviderID {
						workerEffort = subagentEffort(worker, m)
					} else if workerChoice.Effort == "" && (provider.IsCompatible(id) || !m.AllowsEffort(workerEffort)) {
						workerEffort = m.DefaultEffort
					}
					if workerChoice.Effort != "" {
						workerEffort = workerChoice.Effort
					}
					workerOld := false
					var workerLatest string
					if !workerRewritten {
						if target, ok := supersededTarget(catalog, workerModel); ok {
							workerOld, workerLatest = true, target
						}
					}
					if !m.AllowsEffort(workerEffort) {
						if workerRewritten {
							workerEffort = m.DefaultEffort
						} else {
							if problem := unavailable(worker, id, workerModel, workerEffort); problem != nil {
								return template, problem
							}
							continue
						}
					}
					if workerRewritten {
						wsource := "role " + subagent.RoleGroup(worker) + " (lead)"
						note := subagent.ModelVersionNote{
							Kind: llm.ActivityModelVersionRewrite, Source: wsource, Provider: id,
							FromModel: workerFromModel, ToModel: workerToModel,
							FromEffort: string(workerFromEffort), ToEffort: string(workerEffort),
							FromFast: boolPtr(workerFromFast), ToFast: boolPtr(workerChoice.Fast),
							Template: name, Text: modelVersionRewriteLine(wsource, id, workerFromModel, workerToModel),
						}
						if rc, ok := subagent.ResolverContextFrom(ctx); ok {
							note.Handle = string(rc.Handle)
						}
						recordModelVersionNote(ctx, owner, note)
					} else if workerOld {
						wsource := "role " + subagent.RoleGroup(worker) + " (lead)"
						note := subagent.ModelVersionNote{
							Kind: llm.ActivityModelVersionOld, Source: wsource, Provider: id,
							UsedID: workerModel, LatestModel: workerLatest,
							Template: name, Text: modelVersionOldLine(wsource, id, workerModel, workerLatest),
						}
						if rc, ok := subagent.ResolverContextFrom(ctx); ok {
							note.Handle = string(rc.Handle)
						}
						recordModelVersionNote(ctx, owner, note)
					}
				}
				choice := sessionstore.RuntimeSelection{Model: workerModel, Effort: workerEffort, Fast: workerChoice.Fast}
				if t.Runtime, e = boundChildRuntime(c, t.Runtime, workerBackend, choice, false, ""); e != nil {
					return template, e
				}
				workers[worker] = t
			}
			template.Subagents = workers
			if saved.Roles != nil {
				var collectorRuntime, leadRuntime agentrunner.RuntimeIdentity
				if t, ok := workers["collector"]; ok && json.Unmarshal(t.Runtime, &collectorRuntime) == nil && json.Unmarshal(template.Runtime, &leadRuntime) == nil {
					leadRuntime.SystemPrompt = subagentCollectorPrompt(leadRuntime.SystemPrompt, collectorRuntime)
					template.Runtime, e = json.Marshal(leadRuntime)
					if e != nil {
						return template, e
					}
				}
			}
		}
		return template, nil
	}
	return withPurposeAlternatives(resolve)
}

// Only the selection preflight may return this marker. A later failure (even
// an identical code from the lead's workers) must never re-run a binding.
type unavailableCandidate struct{ *subagent.RuntimeError }

type resolvePurposeCandidate func(ctx context.Context, owner *host.Session, name string, template subagent.Template, requested *subagent.RuntimeRequest, automatic bool) (subagent.Template, error)

func withPurposeAlternatives(resolve resolvePurposeCandidate) subagent.RuntimeResolver {
	return func(ctx context.Context, owner *host.Session, name string, template subagent.Template, requested *subagent.RuntimeRequest) (subagent.Template, error) {
		primary := template.PurposeChoice
		alternatives := template.PurposeFallbacks
		template.PurposeFallbacks = nil
		if requested != nil || template.PurposeID == "" || primary == nil {
			alternatives = nil
		}
		var firstFailure *subagent.RuntimeError
		for {
			if err := ctx.Err(); err != nil {
				return template, err
			}
			chosen, err := resolve(ctx, owner, name, template, requested, firstFailure != nil)
			blocked, ok := err.(unavailableCandidate)
			if !ok {
				if err != nil || firstFailure == nil {
					return chosen, err
				}
				// Preserve the user's first choice separately from the actual runtime.
				chosen.PurposeChoice = primary
				selected := sessionstore.SelectionFromConfiguration(chosen.Runtime)
				if selected == nil {
					return template, &subagent.RuntimeError{Code: "invalid_template"}
				}
				recordModelVersionNote(ctx, owner, subagent.ModelVersionNote{
					Kind: llm.ActivityChildModelUnavailable, Template: name, Source: "purpose " + template.PurposeID,
					Provider: primary.Provider, FromModel: primary.Model, FromEffort: string(primary.Effort),
					ToModel: selected.Model, ToEffort: string(selected.Effort),
					Text: fmt.Sprintf("用途 %s の第1候補 %s/%s は利用できないため、許可済みの %s/%s を選択しました", template.PurposeID, primary.Provider, primary.Model, selected.Provider, selected.Model),
				})
				return chosen, nil
			}
			if len(alternatives) == 0 {
				if firstFailure == nil {
					return chosen, blocked.RuntimeError
				}
				return chosen, &subagent.RuntimeError{Code: firstFailure.Code, Hint: firstFailure.Hint + "。許可済みの切替候補も利用できません"}
			}
			if firstFailure == nil {
				firstFailure = blocked.RuntimeError
			}
			template.PurposeChoice, alternatives = &alternatives[0], alternatives[1:]
		}
	}
}

func childModelProblem(role, provider, model string, effort llm.ReasoningEffort) string {
	if effort != "" {
		return fmt.Sprintf("%s の %s/%s は推論強度 %s に対応していません。役割の設定を確認してください。", role, provider, model, effort)
	}
	return fmt.Sprintf("%s の %s/%s はモデル一覧にありません。役割の設定を確認してください。", role, provider, model)
}

// --- Job 4, DESIGN sections 4-a/5: model-version rewrite at child start ---

// modelVersionSource names which setting supplied the model a child start
// resolves (DESIGN 4-a): a role setting ("role worker"), a template default
// ("template worker-high"), or the parent's inherited selection
// ("inherited"). A worker bound below a lead is "role worker (lead)".
func modelVersionSource(name string, roleDefault *subagent.RuntimeRequest, roleChoice subagentModelChoice, hasActive bool) string {
	if roleChoice.Model != "" {
		if roleDefault != nil {
			return "role " + subagent.RoleGroup(name)
		}
		return "role " + subagent.RoleGroup(name) + " (lead)"
	}
	if roleDefault != nil {
		return "template " + name
	}
	_ = hasActive
	return "inherited"
}

// supersededTarget reports the newest model ID a superseded model rewrites
// to in catalog, and whether id (or a model whose ResolvedModel/alias matches
// id) is superseded. Matching follows FindSelection: ID first, then a model
// whose ResolvedModel equals id. When no entry matches, ok is false.
func supersededTarget(catalog modelcatalog.Catalog, id string) (target string, ok bool) {
	if !catalog.Available || len(catalog.Superseded) == 0 || id == "" {
		return "", false
	}
	if t, hit := catalog.Superseded[id]; hit {
		return t, true
	}
	// ResolvedModel match: the saved ID is an alias's resolved wire ID, or a
	// catalog row matches it. Find the row by FindSelection semantics.
	for _, m := range catalog.Models {
		if m.ResolvedModel != "" && m.ResolvedModel == id {
			if t, hit := catalog.Superseded[m.ID]; hit {
				return t, true
			}
			return "", false
		}
	}
	return "", false
}

// supersededHintText is the invalid_model hint for an explicit --model that
// names a superseded version (DESIGN 4-a): the newest ID and how to keep the
// older version.
func supersededHintText(model, newest string) string {
	return fmt.Sprintf("model %q は古い版です。最新の版は %s です。古い版を使う場合は /model versions all にしてください", model, newest)
}

// modelVersionRewriteLine renders the one-line notice for a rewrite.
func modelVersionRewriteLine(source, provider, from, to string) string {
	if provider != "" {
		return fmt.Sprintf("モデルの版を読み替えました: %s の %s/%s → %s", source, provider, from, to)
	}
	return fmt.Sprintf("モデルの版を読み替えました: %s の %s → %s", source, from, to)
}

// modelVersionOldLine renders the one-line notice for a kept old version.
func modelVersionOldLine(source, provider, used, latest string) string {
	if provider != "" {
		return fmt.Sprintf("古い版のモデルを使います: %s の %s/%s（最新は %s）", source, provider, used, latest)
	}
	return fmt.Sprintf("古い版のモデルを使います: %s の %s（最新は %s）", source, used, latest)
}

func boolPtr(b bool) *bool { return &b }

// recordModelVersionNote writes one note to the parent Session and to the
// start's sink. The sink copy travels in the canonical start Plan (so the
// CLI start output shows the same line); the Session record is what the TUI
// conversation and the work-card mark read. A record failure is logged and
// the start goes on: the start output still carries the line.
func recordModelVersionNote(ctx context.Context, owner *host.Session, note subagent.ModelVersionNote) {
	if rc, ok := subagent.ResolverContextFrom(ctx); ok && note.Handle == "" {
		note.Handle = string(rc.Handle)
	}
	if sink, ok := subagent.VersionNotesFromContext(ctx); ok {
		sink.Add(note)
	}
	if owner == nil {
		return
	}
	var rec llm.ActivityRecord
	if note.Kind == llm.ActivityChildModelUnavailable {
		rec = llm.ActivityRecord{Kind: note.Kind, ID: note.Handle, Provider: note.Provider, Model: note.FromModel,
			Template: note.Template, Effort: note.FromEffort, Reason: note.Text}
	} else if note.Kind == llm.ActivityModelVersionOld {
		rec = note.VersionOldRecord()
	} else {
		rec = note.VersionRewriteRecord()
	}
	rec.StartedAt = time.Now().UTC()
	if err := owner.RecordActivity(ctx, rec); err != nil {
		slog.Warn("model version note not recorded", "kind", note.Kind, "source", note.Source, "error", err)
	}
}

// modelVersionOutcome is what selectChildModel found about the resolved
// model version (Job 4, DESIGN 4-a/5). The resolver turns a rewrite into a
// record, and an old version kept under "all" into a record plus the card
// mark; an explicit --model naming a superseded version never reaches here
// (it is refused with a hint in selectChildModel / childProviderForModel).
type modelVersionOutcome struct {
	Unavailable     bool   // positive evidence at preflight, before any binding or work
	Rewritten       bool   // the saved model was superseded and rewritten (latest mode)
	FromModel       string // original saved ID (also the used ID in all mode)
	ToModel         string // newest ID (rewrite target, or latest in all mode)
	Provider        string
	AllOld          bool // superseded model kept because the setting is "all"
	FromEffort      llm.ReasoningEffort
	FromFast        bool
	RewrittenEffort llm.ReasoningEffort // effort after the rewrite adjustment
	RewrittenFast   bool
}

// selectChildModel resolves only a model-only request across connections.
// An explicit or saved provider is checked directly.
func selectChildModelOutcome(ctx context.Context, c agentrunner.RuntimeConfig, choice *sessionstore.RuntimeSelection, requested *subagent.RuntimeRequest, active *sessionstore.RuntimeSelection) (agentrunner.ProviderRuntime, modelcatalog.Model, modelVersionOutcome, error) {
	originalProvider := choice.Provider
	if requested != nil {
		if requested.Provider != "" {
			choice.Provider = requested.Provider
		}
		if requested.Model != "" {
			choice.Model = requested.Model
			if requested.Provider == "" {
				id, model, err := childProviderForModel(ctx, c, choice.Model)
				if err != nil {
					return agentrunner.ProviderRuntime{}, model, modelVersionOutcome{}, err
				}
				backend, err := c.ProviderRuntime(id)
				if err != nil {
					return backend, model, modelVersionOutcome{}, err
				}
				if id != originalProvider {
					if backend.Provider.Auth.Method == credential.APIKey && id != opencodego.ProviderID {
						return backend, model, modelVersionOutcome{}, &subagent.RuntimeError{Code: "provider_required", Hint: fmt.Sprintf("select the API connection with --provider %s (SubagentStart provider)", id)}
					}
					choice.Provider, choice.Effort, choice.Fast = id, model.DefaultEffort, false
				}
				// Under "all" a model-only request may name a superseded
				// version; childProviderForModel just read that route's
				// catalog, so the held copy says whether it is old (DESIGN
				// section 5). Under latest it would not have been found.
				out := modelVersionOutcome{}
				if held, ok := c.LastCatalog(id); ok {
					if target, old := supersededTarget(held, model.ID); old {
						out = modelVersionOutcome{AllOld: true, FromModel: model.ID, ToModel: target, Provider: id}
					}
				}
				return backend, model, out, nil
			}
		}
	}
	backend, catalog, unavailable, err := childProviderCatalog(ctx, c, choice.Provider)
	if err != nil {
		return backend, modelcatalog.Model{}, modelVersionOutcome{Unavailable: unavailable}, err
	}
	if requested != nil && choice.Provider != originalProvider && requested.Model == "" {
		choice.Model = backend.Provider.Model.ID
	}
	explicitModel := requested != nil && requested.Model != ""
	savedModel := choice.Model
	savedEffort, savedFast := choice.Effort, choice.Fast
	model, ferr := catalog.FindSelection(choice.Model)
	if ferr != nil && !explicitModel {
		// The saved model is not in the (filtered) catalog. In latest mode it
		// may be a superseded version: rewrite it to the newest ID instead of
		// refusing (DESIGN 4-a). In all mode the catalog still lists it, so it
		// is found above and never reaches here.
		if target, ok := supersededTarget(catalog, choice.Model); ok {
			if nm, nerr := catalog.FindSelection(target); nerr == nil {
				choice.Model = target
				model = nm
				ferr = nil
				out := modelVersionOutcome{Rewritten: true, FromModel: savedModel, ToModel: target, Provider: choice.Provider, FromEffort: savedEffort, FromFast: savedFast}
				if !model.AllowsEffort(choice.Effort) {
					choice.Effort = model.DefaultEffort
				}
				if !model.AllowsFast(choice.Provider) {
					choice.Fast = false
				}
				out.RewrittenEffort, out.RewrittenFast = choice.Effort, choice.Fast
				if choice.Provider != originalProvider {
					choice.Effort, choice.Fast = model.DefaultEffort, false
				}
				return backend, model, out, nil
			}
		}
	}
	if ferr != nil && (requested == nil || requested.Model == "") && !catalog.Authoritative &&
		choice.Provider == active.Provider && choice.Model == active.Model && choice.Effort == active.Effort {
		// The parent's active-model escape hatch. It must not let a
		// superseded version through in latest mode (DESIGN 4-a): when the
		// catalog is available and names a replacement, the rewrite above
		// already handled it; here the catalog is non-authoritative or has
		// no replacement, so the escape hatch keeps its old meaning.
		if _, superseded := supersededTarget(catalog, choice.Model); !superseded {
			model.ID, model.Name, model.Efforts = active.Model, active.Name, []llm.ReasoningEffort{active.Effort}
			ferr = nil
		}
	}
	if ferr != nil {
		// An explicit --model naming a superseded version is refused without
		// rewriting, with a hint naming the newest ID (DESIGN 4-a).
		if explicitModel {
			if target, ok := supersededTarget(catalog, choice.Model); ok {
				return backend, model, modelVersionOutcome{}, &subagent.RuntimeError{Code: "invalid_model", Hint: supersededHintText(choice.Model, target)}
			}
		}
		return backend, model, modelVersionOutcome{Unavailable: true}, &subagent.RuntimeError{Code: "invalid_model", Hint: fmt.Sprintf("model %q is not in %s's catalog", choice.Model, choice.Provider)}
	}
	if choice.Provider != originalProvider {
		choice.Effort, choice.Fast = model.DefaultEffort, false
	}
	// Found in the catalog. Under "all" a superseded model stays listed and
	// is used as written; report it so the resolver can record the old mark
	// (DESIGN section 5). Under latest it cannot be listed, so this is inert.
	out := modelVersionOutcome{FromModel: savedModel, Provider: choice.Provider, FromEffort: savedEffort, FromFast: savedFast}
	if target, ok := supersededTarget(catalog, choice.Model); ok {
		out.AllOld = true
		out.ToModel = target
	}
	return backend, model, out, nil
}

// selectChildModel keeps the original signature for callers that do not need
// the version outcome.
func selectChildModel(ctx context.Context, c agentrunner.RuntimeConfig, choice *sessionstore.RuntimeSelection, requested *subagent.RuntimeRequest, active *sessionstore.RuntimeSelection) (agentrunner.ProviderRuntime, modelcatalog.Model, error) {
	backend, model, _, err := selectChildModelOutcome(ctx, c, choice, requested, active)
	return backend, model, err
}

// Only definitive account/availability failures authorize trying another
// consented choice. Do not infer failures from arbitrary provider text.
func unavailableChildProvider(err error) bool {
	if err == nil || permission.Failure(err) != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var limited llm.UsageLimitFailure
	if errors.As(err, &limited) {
		if _, exhausted := limited.UsageLimitReset(); exhausted {
			return true
		}
	}
	// A local storage or access failure is not proof that a credential
	// expired. Leave it to the user rather than trying another route.
	var auth *credential.Error
	if errors.As(err, &auth) {
		switch auth.Code {
		case "not_found", "reauth_required", "external_reauth_required", "api_key_missing_or_invalid", "api_key_source_unconfigured":
			return true
		}
		return false
	}
	switch providerFailureReason(err, false) {
	case modelcatalog.AuthRequired, modelcatalog.CLIMissing:
		return true
	}
	return false
}

const (
	unregisteredChildProvider = "指定した接続IDは未登録です。unreal subagent providers または SubagentStart（action=providers, template=*）で登録IDを確認してください。"
	omitChildEffort           = "この接続では推論強度を指定できません。--effort（SubagentStart では effort）を省いてください。"
)

// Discovery can leave a built-in login route unregistered. Only those known
// routes can use ProviderHint's CLI guidance, whose default is Codex.
func childProviderHint(id string, unregistered bool, reason modelcatalog.AvailabilityReason) string {
	switch id {
	case "openai-codex", claudeagent.ProviderID, claudeagent.APIProviderID, copilotagent.ProviderID, opencodego.ProviderID, "openai":
		if reason == modelcatalog.CatalogUnavailable {
			return providerGuidance(id, reason.ProviderHint(id), "。/login でログイン手順を確認してください")
		}
		return providerGuidance(id, reason.ProviderHint(id), "。ログイン後は /model refresh を実行してください")
	}
	if unregistered {
		return unregisteredChildProvider
	}
	if reason == modelcatalog.CatalogUnavailable {
		return "モデル一覧を読み取れません。/model で接続先とモデルの登録内容を確認してください。"
	}
	if provider.IsCompatible(id) {
		return "/login でこの接続の API キーと接続先を確認してください。"
	}
	return "/model で接続先と認証状態を確認してください。"
}

func childProviderCatalog(ctx context.Context, c agentrunner.RuntimeConfig, id string) (agentrunner.ProviderRuntime, modelcatalog.Catalog, bool, error) {
	backend, err := c.ProviderRuntime(id)
	if buildfeatures.Disabled(id) {
		return backend, modelcatalog.Catalog{}, false, disabledChildError()
	}
	unregistered := err != nil
	if !unregistered {
		err = c.CheckProvider(ctx, id)
	}
	if err != nil {
		return backend, modelcatalog.Catalog{}, unregistered || unavailableChildProvider(err), &subagent.RuntimeError{Code: "provider_unavailable", Hint: childProviderHint(id, unregistered, modelcatalog.AuthRequired)}
	}
	catalog, err := c.Catalog(ctx, id)
	if err != nil || !catalog.Available {
		return backend, catalog, unavailableChildProvider(err), &subagent.RuntimeError{Code: "provider_unavailable", Hint: childProviderHint(id, false, modelcatalog.CatalogUnavailable)}
	}
	return backend, catalog, false, nil
}

func childProviderForModel(ctx context.Context, c agentrunner.RuntimeConfig, id string) (string, modelcatalog.Model, error) {
	ids := append(slices.Collect(maps.Keys(c.Backends)), c.Discovered.IDs()...)
	ids = append(ids, c.Identity.Provider.Provider)
	slices.Sort(ids)
	var matches []string
	var model modelcatalog.Model
	var supersededTargetID string
	for _, providerID := range slices.Compact(ids) {
		if providerID == loginProvider {
			continue
		}
		_, catalog, _, err := childProviderCatalog(ctx, c, providerID)
		if err != nil {
			continue
		}
		if supersededTargetID == "" {
			if target, ok := supersededTarget(catalog, id); ok {
				supersededTargetID = target
			}
		}
		if found, err := catalog.FindSelection(id); err == nil {
			matches = append(matches, providerID)
			model = found
		}
	}
	switch len(matches) {
	case 0:
		// A superseded version named alone (no --provider) refuses with the
		// same newest-ID hint as the explicit-provider form (DESIGN 4-a).
		if supersededTargetID != "" {
			return "", model, &subagent.RuntimeError{Code: "invalid_model", Hint: supersededHintText(id, supersededTargetID)}
		}
		return "", model, &subagent.RuntimeError{Code: "invalid_model", Hint: fmt.Sprintf("model %q is not in any available provider catalog", id)}
	case 1:
		return matches[0], model, nil
	default:
		return "", model, &subagent.RuntimeError{Code: "ambiguous_model", Hint: fmt.Sprintf("model %q is offered by %s; specify --provider ID (SubagentStart provider)", id, strings.Join(matches, ", "))}
	}
}

// boundChildRuntime is a template's runtime on a registered backend, model
// and effort; chosen gives a built-in prompt for that model, whose lead names
// the collector's effort.
func boundChildRuntime(c agentrunner.RuntimeConfig, runtime jsontext.Value, backend agentrunner.ProviderRuntime, choice sessionstore.RuntimeSelection, chosen bool, collector llm.ReasoningEffort) (jsontext.Value, error) {
	var identity agentrunner.RuntimeIdentity
	if json.Unmarshal(runtime, &identity) != nil {
		return nil, &subagent.RuntimeError{Code: "invalid_template"}
	}
	identity.Provider = backend.Provider
	// Keep the exact requested/applied selection. A catalog row may match a
	// resolved version as well as its alias; inheritance must not silently
	// replace a pinned version with the alias (or break stable-ID retries).
	identity.Provider.Model.ID = choice.Model
	identity.ReasoningEffort = choice.Effort
	identity.Fast = choice.Fast
	identity.Claude, identity.Copilot = backend.Claude, backend.Copilot
	if chosen {
		identity.SystemPrompt = subagentPromptFor(identity.SystemPrompt, backend.Provider.Provider, choice.Model, collector)
	}
	registry, e := c.Providers.WithModel(identity.Provider)
	if e != nil {
		return nil, &subagent.RuntimeError{Code: "invalid_model"}
	}
	_, raw, e := agentrunner.NewRuntimeFactory(agentrunner.RuntimeConfig{Identity: identity, SessionDirectory: c.SessionDirectory, Providers: registry, Credentials: c.Credentials})
	if e != nil {
		return nil, &subagent.RuntimeError{Code: "incompatible_runtime"}
	}
	return raw, nil
}

// Recovery validates the recorded configuration, never re-inherits the parent's
// current selection or replaces the child's catalog choice.
func childTemplateValidator(c agentrunner.RuntimeConfig) func(subagent.Template, subagent.Template) error {
	return func(base, chosen subagent.Template) error {
		fail := func() error { return &subagent.RuntimeError{Code: "configuration_mismatch"} }
		var recorded agentrunner.RuntimeIdentity
		if json.Unmarshal(chosen.Runtime, &recorded) != nil {
			return fail()
		}
		if buildfeatures.Disabled(recorded.Provider.Provider) {
			return disabledChildError()
		}
		if c.BuiltinSubagents {
			var err error
			base, err = builtinGPTTemplate(c, base, recorded.Provider.Provider)
			if err != nil {
				return fail()
			}
		}
		// The lead's prompt names the collector's effort, recorded with it.
		var collector llm.ReasoningEffort
		var collectorRuntime agentrunner.RuntimeIdentity
		if worker, ok := chosen.Subagents["collector"]; ok {
			var identity agentrunner.RuntimeIdentity
			if json.Unmarshal(worker.Runtime, &identity) == nil {
				collector = identity.ReasoningEffort
				collectorRuntime = identity
			}
		}
		var baseIdentity agentrunner.RuntimeIdentity
		_ = json.Unmarshal(base.Runtime, &baseIdentity)
		if validChildRuntime(c, base.Runtime, chosen.Runtime, collector, subagentCollectorPrompt(baseIdentity.SystemPrompt, collectorRuntime)) != nil {
			return fail()
		}
		base.Runtime = chosen.Runtime
		// Layer is start metadata. Replay preserves the recorded resolution,
		// including legacy plans that predate explicit layer attribution.
		base.Layer = chosen.Layer
		// Purpose attribution is immutable start metadata. Never re-read
		// current purpose settings to validate a recorded child.
		base.PurposeID, base.PurposeRevision, base.PurposeChoice = chosen.PurposeID, chosen.PurposeRevision, chosen.PurposeChoice
		base.PurposeMaxActive, base.PurposeMaxPerParent = chosen.PurposeMaxActive, chosen.PurposeMaxPerParent
		// A start on the sub-agents' model binds the lead's workers too.
		if len(base.Subagents) > 0 && len(chosen.Subagents) == len(base.Subagents) {
			workers := maps.Clone(base.Subagents)
			for name, worker := range chosen.Subagents {
				if t, ok := workers[name]; ok && validChildRuntime(c, t.Runtime, worker.Runtime, collector) == nil {
					t.Runtime = worker.Runtime
					workers[name] = t
				}
			}
			base.Subagents = workers
		}
		// Stored plans come back canonicalized, nested worker runtimes too.
		old, _ := json.Marshal(base)
		now, _ := json.Marshal(chosen)
		was, is := jsontext.Value(old), jsontext.Value(now)
		if was.Canonicalize() != nil || is.Canonicalize() != nil || !bytes.Equal(was, is) {
			return fail()
		}
		return nil
	}
}

// validChildRuntime reports whether recorded is base bound to a registered
// backend, as the resolver binds it.
func validChildRuntime(c agentrunner.RuntimeConfig, base, recorded jsontext.Value, collector llm.ReasoningEffort, prompts ...string) error {
	mismatch := errors.New("child runtime mismatch")
	var a, b agentrunner.RuntimeIdentity
	if json.Unmarshal(base, &a) != nil || json.Unmarshal(recorded, &b) != nil {
		return mismatch
	}
	unchanged, expected := base.Clone(), recorded.Clone()
	if unchanged.Canonicalize() == nil && expected.Canonicalize() == nil && bytes.Equal(unchanged, expected) {
		return nil
	}
	backend, e := c.ProviderRuntime(b.Provider.Provider)
	if e != nil {
		return mismatch
	}
	registered := backend.Provider
	registered.Model.ID = b.Provider.Model.ID
	registry, e := c.Providers.WithModel(registered)
	if e != nil {
		return mismatch
	}
	registered, e = registry.Resolve(registered)
	if e != nil {
		return mismatch
	}
	expected, _ = json.Marshal(registered)
	actual, _ := json.Marshal(b.Provider)
	if !bytes.Equal(expected, actual) {
		return mismatch
	}
	a.Provider = registered
	a.Claude, a.Copilot = backend.Claude, backend.Copilot
	a.ReasoningEffort = b.ReasoningEffort
	a.Fast = b.Fast
	want := recorded.Clone()
	if want.Canonicalize() != nil {
		return mismatch
	}
	// The template's own prompt, or the built-in one for the sub-agents' model.
	for _, prompt := range append([]string{a.SystemPrompt, subagentPromptFor(a.SystemPrompt, registered.Provider, registered.Model.ID, collector)}, prompts...) {
		// Compare the previous built-in lead instructions with the same
		// collector binding. Only the expected prompt changes; the entire
		// recorded runtime still has to match and is never rewritten.
		if c.BuiltinSubagents && strings.Contains(b.SystemPrompt, delegation.GuidanceBeforeTaskTitles) {
			prompt = strings.Replace(prompt, delegation.Guidance, delegation.GuidanceBeforeTaskTitles, 1)
		}
		a.SystemPrompt = prompt
		// The same factory normalization used at creation fills catalog display
		// names and resolved operator defaults. It performs no auth/inference and
		// cannot add a permission or replace the recorded model on recovery.
		_, expectedRuntime, e := agentrunner.NewRuntimeFactory(agentrunner.RuntimeConfig{Identity: a, SessionDirectory: c.SessionDirectory, Providers: registry, Credentials: c.Credentials})
		if e == nil && expectedRuntime.Canonicalize() == nil && bytes.Equal(expectedRuntime, want) {
			return nil
		}
	}
	return mismatch
}

func disabledChildError() error {
	return &subagent.RuntimeError{Code: buildfeatures.OpenCodeGoDisabledCode, Hint: buildfeatures.OpenCodeGoChildDisabledMessage}
}
