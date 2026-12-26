package main

import (
	"context"
	"errors"
	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/opencodego"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
	"slices"
)

func registeredProviders(initial agentrunner.RuntimeIdentity, extra map[string]agentrunner.ProviderRuntime) (*provider.Registry, error) {
	catalog := map[string][]provider.Model{}
	add := func(p agentrunner.ProviderRuntime) {
		models := []provider.Model{p.Provider.Model}
		catalog[p.Provider.Provider] = models
	}
	add(agentrunner.ProviderRuntime{Provider: initial.Provider, ReasoningEffort: initial.ReasoningEffort, Claude: initial.Claude, Copilot: initial.Copilot, Agy: initial.Agy})
	for id, p := range extra {
		if id == initial.Provider.Provider || id != p.Provider.Provider {
			return nil, errors.New("invalid provider registration")
		}
		add(p)
	}
	descriptors := provider.Defaults(catalog)
	if initial.Provider.Provider == loginProvider {
		descriptors = append(descriptors, loginDescriptor())
	}
	registry, err := provider.New(descriptors...)
	if err != nil {
		return nil, err
	}
	return registry.WithCompatibleProfiles(), nil
}

func (h modelUI) catalog(ctx context.Context, id string, refresh bool) (modelcatalog.Catalog, error) {
	if err := buildfeatures.CheckProvider(id); err != nil {
		return modelcatalog.Catalog{}, err
	}
	var (
		catalog modelcatalog.Catalog
		err     error
	)
	if read := h.apiReads[id]; read != nil {
		catalog, err = read(ctx, refresh)
	} else if b, ok := h.runtime.Discovered.Lookup(id); ok && b.Catalog != nil {
		catalog, err = b.Catalog(ctx, refresh)
	} else if id == claudeagent.ProviderID && h.claudeAgent != nil {
		catalog, err = h.claudeAgent.read(ctx, refresh)
	} else if id == copilotagent.ProviderID && h.copilotAgent != nil {
		catalog, err = h.copilotAgent.read(ctx, refresh)
	} else if id == agyagent.ProviderID && h.agyAgent != nil {
		catalog, err = h.agyAgent.read(ctx, refresh)
	} else if id == "openai-codex" && h.codexRead != nil {
		catalog, err = h.codexRead(ctx, refresh)
	} else if id == opencodego.ProviderID && h.openCodeGo != nil {
		catalog, err = h.openCodeGo.read(ctx, refresh)
	} else {
		catalog = modelcatalog.Catalog{Problem: "catalog unavailable"}
	}
	// Job 4, section 3: every route's catalog leaves through the same
	// filter the child runtime uses, so superseded versions are rejected
	// by /model, subagent model set and child starts alike.
	applied := h.runtime.ModelVersionsFilter().Apply(id, catalog)
	if err != nil {
		return applied, err
	}
	return applied, nil
}
func (h modelUI) providers(ctx context.Context) []modelcatalog.Provider {
	supported := h.runtime.Discovered.Statuses()
	if supported == nil {
		supported = h.supported
	}
	failed := h.runtime.Discovered.Unavailable()
	ids := []string{h.runtime.Identity.Provider.Provider}
	for id := range h.runtime.Backends {
		ids = append(ids, id)
	}
	// A route discovered after the Host started (Copilot's background search,
	// /model's refresh) is listed like any other registration (U21).
	ids = append(ids, h.runtime.Discovered.IDs()...)
	// A route whose search failed is listed as well, with why it is unusable:
	// a connection the user cannot pick is still one /model must explain.
	for id := range failed {
		ids = append(ids, id)
	}
	for _, p := range supported {
		if !slices.Contains(ids, p.ID) {
			ids = append(ids, p.ID)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var out []modelcatalog.Provider
	for _, id := range ids {
		if id == loginProvider || buildfeatures.Disabled(id) || h.connections.missingProfile(id) {
			continue
		}
		if _, err := h.runtime.ProviderRuntime(id); err != nil {
			listed := false
			for _, p := range supported {
				if p.ID == id {
					out = append(out, p)
					listed = true
				}
			}
			// The route is absent because its search ended without it: list
			// the connection with the closed reason, never as a choice.
			if reason, ok := failed[id]; ok && !listed {
				connection := unavailableProvider(id, reason)
				if reason == modelcatalog.AuthRequired {
					connection.Availability = "auth required"
				}
				out = append(out, connection)
			}
			continue
		}
		e := h.runtime.CheckProvider(ctx, id)
		backend, _ := h.runtime.ProviderRuntime(id)
		var c modelcatalog.Catalog
		var catalogErr error
		if backend.Provider.Auth.Method == credential.APIKey {
			// A provider row is registration, not a Session's API selection.
			// Read its catalog only after the user opens that API connection.
			c = modelcatalog.Catalog{Available: e == nil, Source: "explicit API key (separate billing)"}
		} else {
			c, catalogErr = h.catalog(ctx, id, false)
		}
		if e == nil {
			e = catalogErr
		}
		reason := modelcatalog.AvailabilityReason("")
		if e == nil && len(supported) > 0 && !c.Available {
			reason = modelcatalog.CatalogUnavailable
			e = errors.New("catalog unavailable")
		}
		availability := "available"
		if e != nil {
			availability = "unavailable"
			if reason == "" {
				reason = providerFailureReason(e, false)
			}
			var ca *claudeagent.Error
			var pa *copilotagent.Error
			var aa *agyagent.Error
			var ae *credential.Error
			if errors.As(e, &ca) && ca.Code == "external_reauth_required" ||
				errors.As(e, &pa) && pa.Code == "external_reauth_required" ||
				errors.As(e, &aa) && aa.Code == "external_reauth_required" ||
				errors.As(e, &ae) && ae.Code == "external_reauth_required" {
				availability = "auth required"
			}
		}
		name := modelcatalog.ProviderName(id)
		if p, ok := h.runtime.Providers.CompatibleModels().Profile(backend.Provider); ok {
			name = p.Name
		}
		out = append(out, modelcatalog.Provider{ID: id, Name: name, Availability: availability, Reason: reason, Tools: h.runtime.ProviderSupportsTools(id), ToolBridge: h.runtime.Capabilities[id].ToolBridge, Catalog: c})
	}
	return out
}
