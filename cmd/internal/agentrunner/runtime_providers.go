package agentrunner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

// ProviderRuntime is operator-owned, nonsecret backend configuration. The
// creation identity stays unchanged when additional backends are registered.
// A selection of another backend binds this configuration in canonical history.
type ProviderRuntime struct {
	Provider        provider.Selection
	ReasoningEffort llm.ReasoningEffort
	// Claude names the CLI the Claude route runs (U21).
	Claude *claudeagent.Config `json:",omitzero"`
	// Copilot names the CLI the Copilot CLI route runs (U21, U32).
	Copilot *copilotagent.Config `json:",omitzero"`
	// Agy names the Antigravity CLI the agy route runs.
	Agy *agyagent.Config `json:",omitzero"`
}

func (c RuntimeConfig) ProviderSupportsTools(id string) bool {
	if buildfeatures.Disabled(id) {
		return false
	}
	if observed, ok := c.Capabilities[id]; ok {
		return observed.Tools
	}
	p, err := c.ProviderRuntime(id)
	if err != nil || c.Providers == nil {
		return false
	}
	build := provider.BuildConfig{Selection: p.Provider}
	if p.Claude != nil {
		build.ClaudeAgent = *p.Claude
	}
	if p.Copilot != nil {
		build.CopilotAgent = *p.Copilot
	}
	if p.Agy != nil {
		build.AgyAgent = *p.Agy
	}
	return c.Providers.SupportsRuntimeTools(build)
}

func (c RuntimeConfig) CheckProvider(ctx context.Context, id string) error {
	p, e := c.ProviderRuntime(id)
	if e != nil {
		return e
	}
	if b, ok := c.Discovered.Lookup(id); ok && b.Check != nil {
		return b.Check(ctx)
	}
	if check := c.Health[id]; check != nil {
		return check(ctx)
	}
	if c.Providers != nil && c.Providers.RequiresResolver(p.Provider) {
		if c.Credentials == nil {
			return &credential.Error{Code: "store_required"}
		}
		_, e = c.Credentials.Resolve(ctx, p.Provider.Auth)
	}
	return e
}

func (c RuntimeConfig) ProviderRuntime(id string) (ProviderRuntime, error) {
	if err := buildfeatures.CheckProvider(id); err != nil {
		return ProviderRuntime{}, err
	}
	if b, ok := c.Discovered.Lookup(id); ok {
		return b.Runtime, nil
	}
	if id == c.Identity.Provider.Provider {
		return ProviderRuntime{Provider: c.Identity.Provider, ReasoningEffort: c.Identity.ReasoningEffort, Claude: c.Identity.Claude, Copilot: c.Identity.Copilot, Agy: c.Identity.Agy}, nil
	}
	p, ok := c.Backends[id]
	if !ok {
		return p, &provider.Error{Code: "provider_unregistered"}
	}
	return p, nil
}
func (p ProviderRuntime) Binding() string { b, _ := json.Marshal(p); return string(b) }

// BindSelection validates the registered backend without performing inference.
// Catalog/health authorization is performed by the Host before this is called.
func (c RuntimeConfig) BindSelection(s sessionstore.RuntimeSelection) (sessionstore.RuntimeSelection, error) {
	p, e := c.ProviderRuntime(s.Provider)
	if e != nil {
		return s, e
	}
	if s.Validate() != nil {
		return s, errors.New("invalid runtime selection")
	}
	binding := p.Binding()
	if s.Binding != "" && s.Binding != binding {
		return s, errors.New("runtime provider configuration mismatch")
	}
	s.Binding = binding
	return s, nil
}
func (c RuntimeConfig) Catalog(ctx context.Context, id string) (modelcatalog.Catalog, error) {
	if err := buildfeatures.CheckProvider(id); err != nil {
		return modelcatalog.Catalog{}, err
	}
	var (
		catalog modelcatalog.Catalog
		err     error
	)
	// The filter below is applied whatever read produced the catalog (or
	// its unavailable fallback), but an error keeps the old return shape.
	filter := func(catalog modelcatalog.Catalog) modelcatalog.Catalog {
		return c.ModelVersionsFilter().Apply(id, catalog)
	}
	if b, ok := c.Discovered.Lookup(id); ok && b.Catalog != nil {
		catalog, err = b.Catalog(ctx, false)
	} else if read := c.Catalogs[id]; read != nil {
		catalog, err = read(ctx)
	} else if id == c.Identity.Provider.Provider && c.ModelCatalog != nil {
		catalog, err = c.ModelCatalog(ctx)
	} else {
		if _, e := c.ProviderRuntime(id); e != nil {
			return modelcatalog.Catalog{}, e
		}
		return filter(modelcatalog.Catalog{Problem: "catalog unavailable"}), nil
	}
	if err != nil {
		return filter(catalog), err
	}
	return filter(catalog), nil
}

// ModelVersionsFilter returns the configured filter, installing the shared
// process-wide one (latest mode, no file) when none was set.
func (c RuntimeConfig) ModelVersionsFilter() *ModelVersionFilter {
	if c.ModelVersions != nil {
		return c.ModelVersions
	}
	return sharedModelVersionFilter
}

var sharedModelVersionFilter = NewModelVersionFilter("")

// LastCatalog returns the last filtered catalog this runtime handed out for
// id, without reading a fresh one (Job 4, DESIGN section 4-b).
func (c RuntimeConfig) LastCatalog(id string) (modelcatalog.Catalog, bool) {
	return c.ModelVersionsFilter().LastCatalog(id)
}
