package agentrunner

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/internal/secretguard"
)

// A model ID can contain a namespace (accounts/.../models/...). Keep URLs,
// paths, shell syntax and credential-shaped text out of agent-visible fields.
var childProviderIDPattern = regexp.MustCompile(`^[\pL\pN_][\pL\pN_.+@:-]*(/[\pL\pN_][\pL\pN_.+@:-]*)*$`)

func childProviderID(id string) bool {
	return len(id) <= 128 && childProviderIDPattern.MatchString(id) && !strings.Contains(id, ":/") && !secretguard.Sensitive(id)
}

// DescribeChildProviders is shared by the CLI and native SubagentStart.
// Never refresh catalogs, probe credentials, or send a binding to a child.
// Live availability and permissions are still checked by the start resolver.
func (c RuntimeConfig) DescribeChildProviders() string {
	ids := append(slices.Collect(maps.Keys(c.Backends)), c.Discovered.IDs()...)
	ids = append(ids, c.Identity.Provider.Provider)
	slices.Sort(ids)
	failed := c.Discovered.Unavailable()
	statuses := c.Discovered.Statuses()
	all := c.ModelVersionsFilter().State().Models == "all"
	var out strings.Builder
	for _, id := range slices.Compact(ids) {
		if id == "login-required" || !childProviderID(id) || strings.Contains(id, "/") || failed[id] != "" {
			continue
		}
		if slices.ContainsFunc(statuses, func(p modelcatalog.Provider) bool {
			return p.ID == id && p.Availability != "available"
		}) {
			continue
		}
		backend, err := c.ProviderRuntime(id)
		if err != nil || backend.Provider.Provider != id {
			continue
		}
		name, note := modelcatalog.ProviderName(id), ""
		var catalog modelcatalog.Catalog
		if provider.IsCompatible(id) {
			// Revalidate the immutable profile and include only explicit local
			// additions. The provider's raw model listing is not an approval.
			p, ok := c.Providers.CompatibleModels().Profile(backend.Provider)
			if !ok {
				continue
			}
			if !strings.ContainsAny(p.Name, "/\\") && !secretguard.Sensitive(p.Name) {
				name = p.Name
			}
			if p.Protocol == provider.ChatCompletions {
				note = " (Chat Completions, omit --effort in the CLI and effort in SubagentStart)"
			}
			catalog.Available = true
			for _, model := range p.ModelIDs() {
				catalog.Models = append(catalog.Models, modelcatalog.Model{ID: model})
			}
		} else if cached, ok := c.LastCatalog(id); ok {
			catalog = cached
		} else {
			// Without a cached list the registered model is all we know.
			catalog = modelcatalog.Catalog{Available: true, Models: []modelcatalog.Model{{ID: backend.Provider.Model.ID}}}
		}
		var models []string
		for _, m := range modelcatalog.ApplyModelVersions(catalog, all).Models {
			if childProviderID(m.ID) {
				models = append(models, m.ID)
			}
		}
		if len(models) == 0 {
			continue
		}
		if out.Len() == 0 {
			out.WriteString("Registered providers (local metadata only; availability checked at start). Use provider and model IDs (--provider and --model in the CLI).")
		}
		fmt.Fprintf(&out, "\nprovider=%s name=%q%s\n  models: %s", id, name, note, strings.Join(models, ", "))
	}
	if out.Len() == 0 {
		return "No registered provider/model IDs to show."
	}
	return out.String()
}
