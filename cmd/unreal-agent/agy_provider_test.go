//go:build linux || darwin

package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/internal/testclaude"
)

// agyModelsListing is what `agy models` prints: a slug and its display name.
const agyModelsListing = "gemini-4-neon-high Gemini 4 Neon (High)\ngemini-4-neon-medium Gemini 4 Neon (Medium)\n"

// fakeAgyModels is a shell body that answers `agy models` with the listing.
func fakeAgyModels() string {
	var body strings.Builder
	for _, line := range strings.Split(strings.TrimSuffix(agyModelsListing, "\n"), "\n") {
		body.WriteString("echo \"" + line + "\"\n")
	}
	return body.String()
}

func writeFakeAgy(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "agy")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func agyGetenv(path, home string) func(string) string {
	return func(key string) string {
		switch key {
		case "PATH":
			return path
		case "HOME":
			return home
		}
		return ""
	}
}

func TestAgyBinaryLookupOrder(t *testing.T) {
	home := t.TempDir()
	homeBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(homeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	homeAgy := writeFakeAgy(t, homeBin, "exit 0\n")
	pathAgy := writeFakeAgy(t, t.TempDir(), "exit 0\n")
	pathDir := filepath.Dir(pathAgy)
	configured := filepath.Join(t.TempDir(), "configured-agy")
	if err := os.WriteFile(configured, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runtimeBinary := filepath.Join(t.TempDir(), "runtime-agy")
	agySelection := provider.Selection{Version: 1, Provider: agyagent.ProviderID, Model: provider.Model{ID: "gemini-4-neon-high"}}
	getenv := agyGetenv("relative-dir"+string(os.PathListSeparator)+pathDir, home)

	// A configured backend wins over the runtime and PATH.
	config := serveConfiguration{Providers: map[string]agentrunner.ProviderRuntime{agyagent.ProviderID: {Provider: agySelection, Agy: &agyagent.Config{Binary: configured}}},
		Runtime: agentrunner.RuntimeIdentity{Provider: agySelection, Agy: &agyagent.Config{Binary: runtimeBinary}}}
	if binary, err := agyBinary(config, getenv); err != nil || binary != configured {
		t.Fatalf("configured = %q, %v", binary, err)
	}
	// A configured initial runtime wins next.
	config = serveConfiguration{Runtime: agentrunner.RuntimeIdentity{Provider: agySelection, Agy: &agyagent.Config{Binary: runtimeBinary}}}
	if binary, err := agyBinary(config, getenv); err != nil || binary != runtimeBinary {
		t.Fatalf("runtime = %q, %v", binary, err)
	}
	// A runtime for another provider does not name the agy executable.
	other := provider.Selection{Version: 1, Provider: "openai-codex", Model: provider.Model{ID: "gpt"}}
	config = serveConfiguration{Runtime: agentrunner.RuntimeIdentity{Provider: other, Agy: &agyagent.Config{Binary: runtimeBinary}}}
	if binary, err := agyBinary(config, getenv); err != nil || binary != pathAgy {
		t.Fatalf("PATH = %q, %v", binary, err)
	}
	// Only absolute PATH entries are searched.
	if binary, err := agyBinary(serveConfiguration{}, agyGetenv("relative-dir", home)); err != nil || binary != homeAgy {
		t.Fatalf("HOME = %q, %v", binary, err)
	}
	// A non-executable agy earlier on PATH is skipped.
	nonExecDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonExecDir, "agy"), []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if binary, err := agyBinary(serveConfiguration{}, agyGetenv(nonExecDir+string(os.PathListSeparator)+pathDir, home)); err != nil || binary != pathAgy {
		t.Fatalf("non-executable PATH entry = %q, %v, want %q", binary, err, pathAgy)
	}
	missing := t.TempDir()
	_, err := agyBinary(serveConfiguration{}, agyGetenv(missing, t.TempDir()))
	var failure *agyagent.Error
	if !errors.As(err, &failure) || failure.Code != "cli_missing" || failure.Message != "install the Antigravity CLI and sign in by running agy" {
		t.Fatalf("missing = %v", err)
	}
}

func TestDiscoverAgyAgentRegistersTheCLIRoute(t *testing.T) {
	binary := writeFakeAgy(t, t.TempDir(), fakeAgyModels())
	config := serveConfiguration{Providers: map[string]agentrunner.ProviderRuntime{agyagent.ProviderID: {Agy: &agyagent.Config{Binary: binary}}}}
	runtime, err := discoverAgyAgent(t.Context(), config, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	want := provider.Selection{Version: 1, Provider: agyagent.ProviderID, Model: provider.Model{ID: "gemini-4-neon"}, Auth: credential.Reference{Provider: agyagent.ProviderID, Method: credential.OAuth, ID: agyagent.ExternalAuthID}, MaxAttempts: 1, Source: "agy models"}
	if runtime.Provider.Provider != want.Provider || runtime.Provider.Model.ID != want.Model.ID || runtime.Provider.Auth != want.Auth || runtime.Provider.MaxAttempts != want.MaxAttempts || runtime.Provider.Source != want.Source {
		t.Fatalf("selection = %+v", runtime.Provider)
	}
	if runtime.ReasoningEffort != "high" || runtime.Claude != nil {
		t.Fatalf("antigravity effort/Claude config = %+v", runtime)
	}
	if runtime.Agy == nil || runtime.Agy.Binary != binary || runtime.Agy.Directory != "" {
		t.Fatalf("agy config = %+v", runtime.Agy)
	}
	// agy's own sign-in message becomes the closed reauth code.
	signedOut := writeFakeAgy(t, t.TempDir(), "echo 'Please sign in to view available models.'\nexit 1\n")
	_, err = discoverAgyAgent(t.Context(), serveConfiguration{Providers: map[string]agentrunner.ProviderRuntime{agyagent.ProviderID: {Agy: &agyagent.Config{Binary: signedOut}}}}, func(string) string { return "" })
	var failure *agyagent.Error
	if !errors.As(err, &failure) || failure.Code != "external_reauth_required" {
		t.Fatalf("signed-out discovery = %v", err)
	}
}

func TestAgyCatalogCachesAndRefreshes(t *testing.T) {
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	binary := writeFakeAgy(t, dir, "echo run >> "+runs+"\n"+fakeAgyModels())
	catalog := &agyCatalog{binary: binary}
	launches := func() int {
		raw, err := os.ReadFile(runs)
		if err != nil {
			t.Fatal(err)
		}
		return len(strings.Fields(string(raw)))
	}
	for range 2 {
		got, err := catalog.read(t.Context(), false)
		if err != nil || len(got.Models) != 1 || got.Models[0].ID != "gemini-4-neon" || got.Models[0].Name != "Gemini 4 Neon" || !slices.Equal(got.Models[0].Efforts, []llm.ReasoningEffort{"medium", "high"}) || got.Models[0].DefaultEffort != "high" {
			t.Fatalf("read = %+v, %v", got, err)
		}
	}
	if err := catalog.check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if launches() != 1 {
		t.Fatalf("catalog read %d times inside the minute", launches())
	}
	// The cache expires after a minute.
	catalog.at = time.Now().Add(-2 * time.Minute)
	if _, err := catalog.read(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if launches() != 2 {
		t.Fatalf("stale catalog was not refreshed: %d launches", launches())
	}
	// /model refresh bypasses the cache.
	if _, err := catalog.read(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if launches() != 3 {
		t.Fatalf("explicit refresh did not reread: %d launches", launches())
	}
}

func TestModelProvidersIncludeAntigravityOnlyWhenAvailable(t *testing.T) {
	binary := writeFakeAgy(t, t.TempDir(), fakeAgyModels())
	agySelection := provider.Selection{Version: 1, Provider: agyagent.ProviderID, Model: provider.Model{ID: "gemini-4-neon-high"}, Auth: credential.Reference{Provider: agyagent.ProviderID, Method: credential.OAuth, ID: agyagent.ExternalAuthID}, MaxAttempts: 1, Source: "agy models"}
	codex := provider.Selection{Version: 1, Provider: "openai-codex", Model: provider.Model{ID: "gpt"}, Auth: credential.Reference{Provider: "openai-codex", Method: credential.OAuth, ID: "external-codex"}, MaxAttempts: 1, Source: "test"}
	find := func(providers []modelcatalog.Provider) *modelcatalog.Provider {
		for i := range providers {
			if providers[i].ID == agyagent.ProviderID {
				return &providers[i]
			}
		}
		return nil
	}
	ui := modelUI{runtime: agentrunner.RuntimeConfig{Identity: agentrunner.RuntimeIdentity{Version: 1, Provider: codex},
		Backends: map[string]agentrunner.ProviderRuntime{agyagent.ProviderID: {Provider: agySelection, Agy: &agyagent.Config{Binary: binary}}}}, agyAgent: &agyCatalog{binary: binary}}
	entry := find(ui.providers(t.Context()))
	if entry == nil {
		t.Fatal("antigravity missing from /model providers")
	}
	if entry.Name != "Antigravity CLI" || entry.Availability != "available" || entry.Tools || !entry.Catalog.Available {
		t.Fatalf("provider = %+v", entry)
	}
	// The two level rows group into one base model that carries its efforts
	// for the picker.
	for _, model := range entry.Catalog.Models {
		if model.ID != "gemini-4-neon" || model.Name != "Gemini 4 Neon" || model.SupportsEffort == nil || !*model.SupportsEffort || !slices.Equal(model.Efforts, []llm.ReasoningEffort{"medium", "high"}) || model.DefaultEffort != "high" || !model.AllowsEffort(llm.ReasoningEffortHigh) || model.AllowsEffort("") {
			t.Fatalf("agy model = %+v", model)
		}
	}
	// No backend and no live catalog: /model does not offer agy.
	bare := modelUI{runtime: agentrunner.RuntimeConfig{Identity: agentrunner.RuntimeIdentity{Version: 1, Provider: codex}}}
	if find(bare.providers(t.Context())) != nil {
		t.Fatal("antigravity offered without a binary")
	}
	// Discovery registered it without a live backend: the status entry is kept.
	discovered := modelUI{runtime: agentrunner.RuntimeConfig{Identity: agentrunner.RuntimeIdentity{Version: 1, Provider: codex}},
		supported: []modelcatalog.Provider{{ID: agyagent.ProviderID, Name: modelcatalog.ProviderName(agyagent.ProviderID), Availability: "available"}}}
	entry = find(discovered.providers(t.Context()))
	if entry == nil || entry.Name != "Antigravity CLI" {
		t.Fatalf("discovered provider = %+v", entry)
	}
}

func TestProviderFailureReasonMapsAgyCodes(t *testing.T) {
	for _, test := range []struct {
		err  error
		want modelcatalog.AvailabilityReason
	}{
		{&agyagent.Error{Code: "cli_missing"}, modelcatalog.CLIMissing},
		{agyagent.SignIn(), modelcatalog.AuthRequired},
		{&agyagent.Error{Code: "catalog_unavailable"}, modelcatalog.CatalogUnavailable},
		{&agyagent.Error{Code: "subprocess_failed"}, modelcatalog.ProviderCheckFailed},
	} {
		if got := providerFailureReason(test.err, false); got != test.want {
			t.Fatalf("%v = %q, want %q", test.err, got, test.want)
		}
	}
}

func TestBootstrapOmitsAnUninstalledAntigravity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("UNREAL_HARNESS_LLM_PROVIDER", "")
	t.Setenv("UNREAL_HARNESS_LLM_MODEL", "")
	o, err := parseLaunchOptions(nil, io.Discard, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	config, err := bootstrapRuntime(t.Context(), o, nil, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if config.Runtime.Provider.Provider != loginProvider || config.Runtime.Agy != nil {
		t.Fatalf("uninstalled bootstrap = %+v", config.Runtime.Provider)
	}
	// Codex and Claude keep their login guidance; an uninstalled agy adds nothing,
	// so the preflight stays the same as before it existed.
	if len(config.providerStatuses) != 2 {
		t.Fatalf("statuses = %+v", config.providerStatuses)
	}
	for _, status := range config.providerStatuses {
		if status.ID == agyagent.ProviderID {
			t.Fatal("an uninstalled Antigravity CLI became a /model provider")
		}
	}
}

func TestBootstrapNeverSelectsAntigravityAutomatically(t *testing.T) {
	cli := testclaude.New(t)
	cli.Set(t, testclaude.Config{Catalog: hostClaudeCatalog})
	binary := writeFakeAgy(t, t.TempDir(), fakeAgyModels())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", filepath.Dir(binary))
	t.Setenv("UNREAL_HARNESS_LLM_PROVIDER", "")
	t.Setenv("UNREAL_HARNESS_LLM_MODEL", "")
	refuse := func(ids []string) (string, error) {
		t.Fatalf("automatic initial choice from %v", ids)
		return "", nil
	}
	// An agy-only machine starts on login exactly as before; agy stays a backend.
	o, err := parseLaunchOptions(nil, io.Discard, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	config, err := bootstrapRuntime(t.Context(), o, refuse, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if config.Runtime.Provider.Provider != loginProvider || config.Runtime.Agy != nil {
		t.Fatalf("agy-only bootstrap = %+v", config.Runtime.Provider)
	}
	if backend, ok := config.Providers[agyagent.ProviderID]; !ok || backend.Agy == nil || backend.Agy.Binary != binary {
		t.Fatalf("agy backend = %+v", backend)
	}
	// With Claude also signed in, Claude remains the automatic first choice.
	withClaude, err := parseLaunchOptions([]string{"--bootstrap-claude-binary", cli.Binary}, io.Discard, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	config, err = bootstrapRuntime(t.Context(), withClaude, refuse, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if config.Runtime.Provider.Provider != claudeagent.ProviderID || config.Runtime.Claude == nil || config.Runtime.Agy != nil {
		t.Fatalf("Claude bootstrap = %+v", config.Runtime.Provider)
	}
	if _, ok := config.Providers[agyagent.ProviderID]; !ok {
		t.Fatal("antigravity backend lost when Claude is initial")
	}
	// The explicit environment override still starts on antigravity.
	t.Setenv("UNREAL_HARNESS_LLM_PROVIDER", agyagent.ProviderID)
	config, err = bootstrapRuntime(t.Context(), o, refuse, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if config.Runtime.Provider.Provider != agyagent.ProviderID || config.Runtime.Agy == nil || config.Runtime.Agy.Binary != binary || config.Runtime.ReasoningEffort != "high" {
		t.Fatalf("explicit antigravity = %+v", config.Runtime)
	}
	if config.Runtime.Provider.Model.ID != "gemini-4-neon" || config.Runtime.Provider.Source != "agy models" {
		t.Fatalf("explicit antigravity model = %+v", config.Runtime.Provider)
	}
	if _, ok := config.Providers[agyagent.ProviderID]; ok {
		t.Fatal("the initial provider is also registered as a backend")
	}
	// The explicit model override reads agy's own catalog and starts at the
	// grouped model's default effort.
	t.Setenv("UNREAL_HARNESS_LLM_MODEL", "gemini-4-neon")
	config, err = bootstrapRuntime(t.Context(), o, refuse, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if config.Runtime.Provider.Model.ID != "gemini-4-neon" || config.Runtime.ReasoningEffort != "high" {
		t.Fatalf("explicit model = %+v effort %q", config.Runtime.Provider.Model, config.Runtime.ReasoningEffort)
	}
}
