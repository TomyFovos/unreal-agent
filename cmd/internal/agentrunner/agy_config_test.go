package agentrunner

import (
	"context"
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/profile"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

// The shapes below are the pre-agy encodings. A backend or identity without an
// Antigravity executable must still marshal byte for byte as it did, so old
// Sessions resume without a configuration change.
type providerRuntimeWithoutAgy struct {
	Provider        provider.Selection
	ReasoningEffort llm.ReasoningEffort
	Claude          *claudeagent.Config `json:",omitzero"`
}

type runtimeIdentityWithoutAgy struct {
	Version                 int
	Provider                provider.Selection
	Profile                 profile.Selection
	Workspace, SystemPrompt string
	ReasoningEffort         llm.ReasoningEffort
	DisallowedTools         []string
	LanguageServers         string              `json:",omitempty"`
	DebugAdapters           string              `json:",omitempty"`
	Claude                  *claudeagent.Config `json:",omitzero"`
}

func TestAgyIsAbsentFromExistingBindings(t *testing.T) {
	selection := provider.Selection{Version: 1, Provider: claudeagent.ProviderID, Model: provider.Model{ID: "claude-model"}, Auth: credential.Reference{Provider: claudeagent.ProviderID, Method: credential.OAuth, ID: "external-claude-code"}, MaxAttempts: 1, Source: "operator configuration"}
	claude := &claudeagent.Config{Binary: "/usr/bin/claude", Directory: "/workspace"}
	backend := ProviderRuntime{Provider: selection, ReasoningEffort: "medium", Claude: claude}
	before := providerRuntimeWithoutAgy{Provider: selection, ReasoningEffort: "medium", Claude: claude}
	assertSameJSON(t, "backend", backend, before)

	identity := RuntimeIdentity{Version: 1, Provider: selection, Profile: profile.Default(), Workspace: "/workspace", SystemPrompt: "system", ReasoningEffort: llm.ReasoningEffortHigh, DisallowedTools: []string{"Bash"}, LanguageServers: "lsp", DebugAdapters: "dap", Claude: claude}
	identityBefore := runtimeIdentityWithoutAgy{Version: 1, Provider: selection, Profile: profile.Default(), Workspace: "/workspace", SystemPrompt: "system", ReasoningEffort: llm.ReasoningEffortHigh, DisallowedTools: []string{"Bash"}, LanguageServers: "lsp", DebugAdapters: "dap", Claude: claude}
	assertSameJSON(t, "identity", identity, identityBefore)

	empty := ProviderRuntime{Provider: selection, ReasoningEffort: "medium"}
	emptyBefore := providerRuntimeWithoutAgy{Provider: selection, ReasoningEffort: "medium"}
	assertSameJSON(t, "backend without a CLI", empty, emptyBefore)
}

func assertSameJSON(t *testing.T, name string, withAgy, withoutAgy any) {
	t.Helper()
	now, err := json.Marshal(withAgy)
	if err != nil {
		t.Fatal(err)
	}
	old, err := json.Marshal(withoutAgy)
	if err != nil {
		t.Fatal(err)
	}
	if string(now) != string(old) {
		t.Fatalf("%s encoding changed:\n now %s\n old %s", name, now, old)
	}
	if strings.Contains(string(now), "Agy") {
		t.Fatalf("%s encodes Agy when it is nil: %s", name, now)
	}
}

func TestProviderRuntimeRoundTripsAntigravity(t *testing.T) {
	selection := provider.Selection{Version: 1, Provider: agyagent.ProviderID, Model: provider.Model{ID: "gemini-4-neon-high"}, Auth: credential.Reference{Provider: agyagent.ProviderID, Method: credential.OAuth, ID: agyagent.ExternalAuthID}, MaxAttempts: 1, Source: "agy models"}
	backend := ProviderRuntime{Provider: selection, Agy: &agyagent.Config{Binary: "/opt/antigravity/bin/agy"}}
	var decoded ProviderRuntime
	if err := json.Unmarshal([]byte(backend.Binding()), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Agy == nil || decoded.Agy.Binary != "/opt/antigravity/bin/agy" || decoded.Provider.Provider != agyagent.ProviderID || decoded.Provider.Model.ID != "gemini-4-neon-high" || decoded.Provider.Auth.ID != agyagent.ExternalAuthID {
		t.Fatalf("round trip = %+v", decoded)
	}
	if decoded.Binding() != backend.Binding() {
		t.Fatal("binding changed across a round trip")
	}
	if decoded.ReasoningEffort != "" {
		t.Fatalf("antigravity invented an effort: %q", decoded.ReasoningEffort)
	}
}

func agyTestRegistry(t *testing.T) (*provider.Registry, provider.Selection) {
	t.Helper()
	model := provider.Model{ID: "gemini-4-neon-high"}
	registry, err := provider.New(provider.Defaults(map[string][]provider.Model{
		"ollama":            {{ID: "explicit-model", Family: "custom"}},
		agyagent.ProviderID: {model},
	})...)
	if err != nil {
		t.Fatal(err)
	}
	return registry, provider.Selection{Version: 1, Provider: agyagent.ProviderID, Model: model, Auth: credential.Reference{Provider: agyagent.ProviderID, Method: credential.OAuth, ID: agyagent.ExternalAuthID}, MaxAttempts: 1, Source: "agy models"}
}

func ollamaIdentity(t *testing.T) RuntimeIdentity {
	t.Helper()
	return RuntimeIdentity{Version: 1, Workspace: t.TempDir(), Profile: profile.Default(), Provider: provider.Selection{Version: 1, Provider: "ollama", Model: provider.Model{ID: "explicit-model", Family: "custom"}, Auth: credential.Reference{Method: credential.None}, MaxAttempts: 1, Source: "test"}, ReasoningEffort: "low"}
}

func TestRuntimeFactoryValidatesTheAntigravityExecutable(t *testing.T) {
	registry, selection := agyTestRegistry(t)
	absolute := &agyagent.Config{Binary: "/opt/antigravity/bin/agy"}
	factoryConfig := func(identity RuntimeIdentity, backends map[string]ProviderRuntime) RuntimeConfig {
		return RuntimeConfig{Identity: identity, SessionDirectory: filepath.Join(t.TempDir(), "sessions"), Providers: registry, Backends: backends}
	}
	// An identity-only agy Session needs no effort value and an absolute binary.
	identity := RuntimeIdentity{Version: 1, Workspace: t.TempDir(), Profile: profile.Default(), Provider: selection, Agy: absolute}
	if _, raw, err := NewRuntimeFactory(factoryConfig(identity, nil)); err != nil {
		t.Fatalf("effortless antigravity identity rejected: %v", err)
	} else if !strings.Contains(string(raw), `"Agy":{"Binary":"/opt/antigravity/bin/agy"}`) {
		t.Fatalf("creation identity lost the executable: %s", raw)
	}
	for name, config := range map[string]*agyagent.Config{"missing": nil, "relative": {Binary: "agy"}} {
		identity := RuntimeIdentity{Version: 1, Workspace: t.TempDir(), Profile: profile.Default(), Provider: selection, Agy: config}
		if _, _, err := NewRuntimeFactory(factoryConfig(identity, nil)); err == nil || err.Error() != "runtime: Antigravity executable configuration required" {
			t.Fatalf("%s identity = %v", name, err)
		}
	}
	// A backend carries the same requirement.
	owner := ollamaIdentity(t)
	for name, config := range map[string]*agyagent.Config{"absolute": absolute, "missing": nil, "relative": {Binary: "agy"}} {
		backends := map[string]ProviderRuntime{agyagent.ProviderID: {Provider: selection, Agy: config}}
		_, _, err := NewRuntimeFactory(factoryConfig(owner, backends))
		if name == "absolute" {
			if err != nil {
				t.Fatalf("antigravity backend rejected: %v", err)
			}
			continue
		}
		if err == nil || err.Error() != "runtime: Antigravity executable configuration required" {
			t.Fatalf("%s backend = %v", name, err)
		}
	}
}

func TestRuntimeFactoryRejectsAnAgyEffortValue(t *testing.T) {
	registry, selection := agyTestRegistry(t)
	absolute := &agyagent.Config{Binary: "/opt/antigravity/bin/agy"}
	for name, mutate := range map[string]func(*RuntimeConfig){
		"identity": func(c *RuntimeConfig) {
			c.Identity = RuntimeIdentity{Version: 1, Workspace: t.TempDir(), Profile: profile.Default(), Provider: selection, ReasoningEffort: "extreme", Agy: absolute}
		},
		"backend": func(c *RuntimeConfig) {
			c.Identity = ollamaIdentity(t)
			c.Backends = map[string]ProviderRuntime{agyagent.ProviderID: {Provider: selection, ReasoningEffort: "extreme", Agy: absolute}}
		},
	} {
		c := RuntimeConfig{Providers: registry, SessionDirectory: filepath.Join(t.TempDir(), "sessions")}
		mutate(&c)
		if _, _, err := NewRuntimeFactory(c); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Fatalf("%s effort accepted: %v", name, err)
		}
	}
}

func TestSelectionClientSetsTheAntigravityWorkspace(t *testing.T) {
	registry, selection := agyTestRegistry(t)
	var built provider.BuildConfig
	descriptors := provider.Defaults(map[string][]provider.Model{agyagent.ProviderID: {selection.Model}})
	for i := range descriptors {
		if descriptors[i].ID == agyagent.ProviderID {
			descriptors[i].New = func(build provider.BuildConfig, _ credential.Material) (provider.Client, error) {
				built = build
				return unavailableRuntimeClient{}, nil
			}
		}
	}
	registry, err := provider.New(descriptors...)
	if err != nil {
		t.Fatal(err)
	}
	for _, initial := range []bool{true, false} {
		backend := ProviderRuntime{Provider: selection, Agy: &agyagent.Config{Binary: "/opt/antigravity/bin/agy"}}
		models := func() claudeagent.SubagentModels {
			return claudeagent.SubagentModels{Family: "OpenCode Go", Lead: "deepseek-v4.1-flash"}
		}
		available := func(context.Context) bool { return true }
		config := RuntimeConfig{Providers: registry, ClaudeSubagents: claudeagent.SubagentCLI{
			Binary: "/usr/local/bin/unreal-agent", Socket: "/tmp/unreal-host.sock",
			Templates: []string{"lead", "worker-high"}, Models: models, Available: available,
		}}
		if initial {
			config.Identity = RuntimeIdentity{Provider: backend.Provider, Agy: backend.Agy}
		} else {
			config.Backends = map[string]ProviderRuntime{agyagent.ProviderID: backend}
		}
		workspace := t.TempDir()
		// A stored agy selection may carry no effort (an Orchestrator model
		// or an older full-slug selection); the store must accept it.
		choice := sessionstore.RuntimeSelection{Version: 1, Provider: agyagent.ProviderID, Model: "gemini-4-neon-high", Binding: backend.Binding()}
		results, agyResults := observed.NewResults(), observed.NewResults()
		client, err := selectionClient(config, choice, workspace, results, agyResults)
		if err != nil {
			t.Fatalf("initial=%t: %v", initial, err)
		}
		_, _ = client.Respond(t.Context(), llm.Request{Model: llm.Model{ID: "gemini-4-neon-high"}}, llm.RequestOptions{})
		client.Close()
		if built.AgyAgent.Binary != "/opt/antigravity/bin/agy" || built.AgyAgent.Directory != workspace {
			t.Fatalf("initial=%t agy config = %+v, want workspace %q", initial, built.AgyAgent, workspace)
		}
		if built.AgyAgent.Results != agyResults || built.AgyAgent.Results == results {
			t.Fatalf("initial=%t agy config uses the wrong results store", initial)
		}
		got := built.AgyAgent.Subagents
		if got.Binary != "/usr/local/bin/unreal-agent" || got.Socket != "/tmp/unreal-host.sock" ||
			strings.Join(got.Templates, ",") != "lead,worker-high" || got.Models == nil || got.Models().Lead != "deepseek-v4.1-flash" ||
			got.Available == nil || !got.Available(t.Context()) {
			t.Fatalf("initial=%t agy subagents = %+v, want the Host's CLI", initial, got)
		}
		if len(built.Selection.Model.Capabilities) != 0 || backend.Binding() != choice.Binding {
			t.Fatalf("initial=%t changed the binding or added capabilities", initial)
		}
	}
}
