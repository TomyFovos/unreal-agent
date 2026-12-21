package provider

import (
	"errors"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
)

// TestExternalAuthReferenceIsScopedToItsRoute pins that each external CLI
// accepts only the reference it owns and that any other reference is refused.
func TestExternalAuthReferenceIsScopedToItsRoute(t *testing.T) {
	catalog := map[string][]Model{
		claudeagent.ProviderID: {{ID: "claude-model"}},
		agyagent.ProviderID:    {{ID: "agy-model"}},
	}
	registry, err := New(Defaults(catalog)...)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		provider, model, reference string
		want                       bool
	}{
		{claudeagent.ProviderID, "claude-model", "external-claude-code", true},
		{agyagent.ProviderID, "agy-model", agyagent.ExternalAuthID, true},
		{claudeagent.ProviderID, "claude-model", agyagent.ExternalAuthID, false},
		{agyagent.ProviderID, "agy-model", "external-claude-code", false},
		{claudeagent.ProviderID, "claude-model", "external-something-else", false},
		{agyagent.ProviderID, "agy-model", "external-something-else", false},
	} {
		selection := Selection{Version: 1, Provider: test.provider, Model: Model{ID: test.model},
			Auth: credential.Reference{Provider: test.provider, Method: credential.OAuth, ID: test.reference}, MaxAttempts: 1, Source: "test"}
		_, err := registry.Resolve(selection)
		var refused *Error
		if test.want {
			if err != nil {
				t.Fatalf("%s/%q rejected: %v", test.provider, test.reference, err)
			}
			continue
		}
		if !errors.As(err, &refused) || refused.Code != "unsupported_auth_reference" {
			t.Fatalf("%s/%q = %v, want unsupported_auth_reference", test.provider, test.reference, err)
		}
	}
	// An absent reference is refused before the external-auth check.
	for _, id := range []string{claudeagent.ProviderID, agyagent.ProviderID} {
		model := "claude-model"
		if id == agyagent.ProviderID {
			model = "agy-model"
		}
		_, err := registry.Resolve(Selection{Version: 1, Provider: id, Model: Model{ID: model},
			Auth: credential.Reference{Provider: id, Method: credential.OAuth}, MaxAttempts: 1, Source: "test"})
		if err == nil {
			t.Fatalf("%s accepted an absent external reference", id)
		}
	}
}

// TestAgyDescriptorRequiresExecutableForRuntimeTools pins the registration: a
// local, external-auth process with its own catalog and no static model
// capabilities, which opts into record-only runtime tools only when an
// Antigravity executable is configured.
func TestAgyDescriptorRequiresExecutableForRuntimeTools(t *testing.T) {
	registry, err := New(Defaults(map[string][]Model{agyagent.ProviderID: {{ID: "gemini-4-neon-high"}}})...)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, ok := registry.entries[agyagent.ProviderID]
	if !ok {
		t.Fatal("antigravity not registered")
	}
	if !descriptor.LocalProcess || !descriptor.ExternalAuth || !descriptor.CatalogModels || descriptor.IdleMaintenance {
		t.Fatalf("registration = %+v", descriptor)
	}
	if len(descriptor.Capabilities) != 0 || descriptor.ToolCapability == nil {
		t.Fatalf("registration = %+v", descriptor)
	}
	if registry.WindowPrompt(agyagent.ProviderID) == nil {
		t.Fatal("antigravity has no window prompt")
	}
	selection, err := registry.Resolve(Selection{Version: 1, Provider: agyagent.ProviderID, Model: Model{ID: "gemini-4-neon-high"},
		Auth: credential.Reference{Provider: agyagent.ProviderID, Method: credential.OAuth, ID: agyagent.ExternalAuthID}, MaxAttempts: 1, Source: "agy models"})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Provider != agyagent.ProviderID || selection.Model.ID != "gemini-4-neon-high" {
		t.Fatalf("resolved selection = %+v", selection)
	}
	build := BuildConfig{Selection: selection, AgyAgent: agyagent.Config{Binary: "/opt/antigravity/bin/agy", Directory: t.TempDir()}}
	if registry.SupportsTools(selection) || !registry.SupportsRuntimeTools(build) {
		t.Fatal("configured antigravity executable did not opt into runtime tools")
	}
	withoutBinary := build
	withoutBinary.AgyAgent.Binary = ""
	if registry.SupportsRuntimeTools(withoutBinary) {
		t.Fatal("antigravity declared runtime tools without an executable")
	}
	client, err := descriptor.New(build, credential.Material{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := client.(*agyagent.Client); !ok {
		t.Fatalf("factory built %T, want *agyagent.Client", client)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	for _, config := range []agyagent.Config{
		{Binary: "agy", Directory: t.TempDir()},
		{Binary: "/opt/antigravity/bin/agy"},
	} {
		if _, err := descriptor.New(BuildConfig{AgyAgent: config}, credential.Material{}); err == nil {
			t.Fatalf("factory accepted %+v", config)
		}
	}
}

// TestNormalizeKeepsTheAgyReason pins that agy's own short reason reaches the
// user instead of the generic credential wording that wraps a reauth.
func TestNormalizeKeepsTheAgyReason(t *testing.T) {
	for _, err := range []*agyagent.Error{
		{Code: "cli_missing", Message: "install agy"},
		{Code: "external_reauth_required"},
	} {
		normalized := normalize(err)
		var got *agyagent.Error
		if !errors.As(normalized, &got) || got != err {
			t.Fatalf("normalize(%+v) = %v", err, normalized)
		}
	}
}
