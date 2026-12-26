package agentrunner

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
)

func TestChildProvidersLocalOnly(t *testing.T) {
	profile := provider.Compatible{Name: "共有 Chat", BaseURL: "https://private.invalid/v1", Protocol: provider.ChatCompletions,
		Models: []string{"accounts/example/models/agent", "old-1", "old-2", "/private/path", "https://private.invalid", "C:/private/path", "sk-private1234567", "a;inject"}}
	chat, err := profile.Selection()
	if err != nil {
		t.Fatal(err)
	}
	profile.Name, profile.Protocol, profile.Models = "https://hidden.invalid/v1", provider.Responses, []string{"other"}
	responses, err := profile.Selection()
	if err != nil {
		t.Fatal(err)
	}
	reg, err := provider.New()
	if err != nil {
		t.Fatal(err)
	}
	versions := NewModelVersionFilter(filepath.Join(t.TempDir(), "model-versions.json"))
	versions.Apply(chat.Provider, modelcatalog.Catalog{Available: true, Models: []modelcatalog.Model{{ID: "unapproved"}}})
	c := RuntimeConfig{
		Identity:      RuntimeIdentity{Provider: chat},
		Backends:      map[string]ProviderRuntime{responses.Provider: {Provider: responses}},
		ModelVersions: versions,
		Providers: reg.WithCompatibleModels(func(id string) []string {
			if id == chat.Provider {
				return []string{"added"}
			}
			return nil
		}),
		Credentials: credential.ResolverFunc(func(context.Context, credential.Reference) (credential.Material, error) {
			t.Fatal("listing resolved credentials")
			return credential.Material{}, nil
		}),
		ModelCatalog: func(context.Context) (modelcatalog.Catalog, error) {
			t.Fatal("listing queried a provider")
			return modelcatalog.Catalog{}, nil
		},
	}
	got := c.DescribeChildProviders()
	for _, want := range []string{"provider=" + chat.Provider, "name=\"共有 Chat\"", "omit --effort", "accounts/example/models/agent, old-2, added", "provider=" + responses.Provider, "models: other"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	for _, leak := range []string{"private", "hidden.invalid", "inject", "unapproved", "old-1", "primary", "Bearer"} {
		if strings.Contains(got, leak) {
			t.Errorf("unexpected %q in %s", leak, got)
		}
	}
	if strings.Count(got, "omit --effort") != 1 {
		t.Fatal(got)
	}
	if cached, ok := c.LastCatalog(chat.Provider); !ok || cached.Models[0].ID != "unapproved" {
		t.Fatal("listing changed the catalog cache")
	}
	if _, err := versions.Set("all"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.DescribeChildProviders(), "old-1, old-2") {
		t.Fatal("did not respect model versions all")
	}
}

func TestChildProvidersDiscoveredAndUnavailable(t *testing.T) {
	registered := func(id, model string) ProviderRuntime {
		return ProviderRuntime{Provider: provider.Selection{Provider: id, Model: provider.Model{ID: model}, Source: "/private/source"}}
	}
	c := RuntimeConfig{
		Identity: RuntimeIdentity{Provider: registered("login-required", "placeholder").Provider},
		Backends: map[string]ProviderRuntime{
			"openai-codex": registered("openai-codex", "bootstrap"),
			"claude":       registered("claude", "opus"),
			"failed":       registered("failed", "unavailable"),
		},
		ModelVersions: NewModelVersionFilter(""),
		Discovered:    &DiscoveredBackends{},
	}
	c.Discovered.Register(DiscoveredBackend{
		Runtime: registered("openai-codex", "default"),
		Check:   func(context.Context) error { t.Fatal("listing checked health"); return nil },
		Catalog: func(context.Context, bool) (modelcatalog.Catalog, error) {
			t.Fatal("listing refreshed catalog")
			return modelcatalog.Catalog{}, nil
		},
	})
	c.Discovered.Fail("failed", modelcatalog.AuthRequired)
	c.ModelVersions.Apply("openai-codex", modelcatalog.Catalog{Available: true, Source: "/private/catalog", Models: []modelcatalog.Model{{ID: "cached", Name: "untrusted", Description: "untrusted"}}})
	got := c.DescribeChildProviders()
	if strings.Count(got, "provider=") != 2 || !strings.Contains(got, "models: opus") || !strings.Contains(got, "models: cached") {
		t.Fatal(got)
	}
	for _, leak := range []string{"login-required", "untrusted", "private", "default", "bootstrap", "failed"} {
		if strings.Contains(got, leak) {
			t.Fatal(got)
		}
	}
	c.Discovered.SetStatuses([]modelcatalog.Provider{{ID: "openai-codex", Availability: "auth required"}})
	if strings.Contains(c.DescribeChildProviders(), "cached") {
		t.Fatal("stale catalog exposed for unavailable provider")
	}
}
