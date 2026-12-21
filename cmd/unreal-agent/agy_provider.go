package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
)

// agyBinary finds the Antigravity CLI the user signed in with: a configured
// path first, then PATH, then the native installer's location.
func agyBinary(config serveConfiguration, getenv func(string) string) (string, error) {
	if p, ok := config.Providers[agyagent.ProviderID]; ok && p.Agy != nil {
		return p.Agy.Binary, nil
	}
	if config.Runtime.Provider.Provider == agyagent.ProviderID && config.Runtime.Agy != nil {
		return config.Runtime.Agy.Binary, nil
	}
	candidates := []string{}
	for _, dir := range filepath.SplitList(getenv("PATH")) {
		if filepath.IsAbs(dir) {
			candidates = append(candidates, filepath.Join(dir, "agy"))
		}
	}
	if home := getenv("HOME"); filepath.IsAbs(home) {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "agy"))
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", &agyagent.Error{Code: "cli_missing", Message: "install the Antigravity CLI and sign in by running agy"}
}

// discoverAgyAgent registers the Antigravity route when the CLI is signed in
// with the user's Google login. Discovery runs `agy models` only; it starts no
// conversation and gives the route no Unreal tools.
func discoverAgyAgent(ctx context.Context, config serveConfiguration, getenv func(string) string) (agentrunner.ProviderRuntime, error) {
	binary, err := agyBinary(config, getenv)
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	catalog, err := agyagent.Discover(ctx, binary, nil)
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	model, err := initialCatalogModel(catalog, "")
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	return agentrunner.ProviderRuntime{Provider: provider.Selection{Version: 1, Provider: agyagent.ProviderID, Model: provider.Model{ID: model.ID}, Auth: credential.Reference{Provider: agyagent.ProviderID, Method: credential.OAuth, ID: agyagent.ExternalAuthID}, MaxAttempts: 1, Source: "agy models"}, ReasoningEffort: model.DefaultEffort, Agy: &agyagent.Config{Binary: binary}}, nil
}

// agyCatalog serves /model from `agy models`, read at most once a minute.
type agyCatalog struct {
	binary string
	mu     sync.Mutex
	at     time.Time
	result modelcatalog.Catalog
	err    error
}

func (c *agyCatalog) read(ctx context.Context, refresh bool) (modelcatalog.Catalog, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if refresh || c.at.IsZero() || time.Since(c.at) > time.Minute {
		catalog, err := agyagent.Discover(ctx, c.binary, nil)
		c.result, c.err, c.at = catalog, err, time.Now()
	}
	return c.result.Clone(), c.err
}

func (c *agyCatalog) check(ctx context.Context) error {
	_, err := c.read(ctx, false)
	return err
}
