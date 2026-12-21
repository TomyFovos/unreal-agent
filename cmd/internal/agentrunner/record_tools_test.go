package agentrunner

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/profile"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

type recordToolContext struct{}

func (recordToolContext) Submit(operation.Spec) operation.ID { return "record-test" }

// TestRuntimeRecordToolsAreScopedToTheirRoute pins that each CLI route exposes
// only its own record-only tool and no Unreal tool definitions, and that a
// text-only route exposes neither record tool.
func TestRuntimeRecordToolsAreScopedToTheirRoute(t *testing.T) {
	const textProvider = "text-only"
	textModel := provider.Model{ID: "text-model"}
	descriptors := provider.Defaults(map[string][]provider.Model{
		claudeagent.ProviderID: {{ID: "claude-model"}},
		agyagent.ProviderID:    {{ID: "gemini-4-neon-high"}},
	})
	for i := range descriptors {
		if descriptors[i].ID == claudeagent.ProviderID || descriptors[i].ID == agyagent.ProviderID {
			descriptors[i].New = func(provider.BuildConfig, credential.Material) (provider.Client, error) {
				return capabilityClient{}, nil
			}
		}
	}
	descriptors = append(descriptors, provider.Descriptor{ID: textProvider, Models: []provider.Model{textModel}, AuthMethods: []credential.Method{credential.None}, LocalProcess: true, New: func(provider.BuildConfig, credential.Material) (provider.Client, error) {
		return capabilityClient{}, nil
	}})
	registry, err := provider.New(descriptors...)
	if err != nil {
		t.Fatal(err)
	}
	agySelection := provider.Selection{Version: 1, Provider: agyagent.ProviderID, Model: provider.Model{ID: "gemini-4-neon-high"}, Auth: credential.Reference{Provider: agyagent.ProviderID, Method: credential.OAuth, ID: agyagent.ExternalAuthID}, MaxAttempts: 1, Source: "agy models"}
	claudeSelection := provider.Selection{Version: 1, Provider: claudeagent.ProviderID, Model: provider.Model{ID: "claude-model"}, Auth: credential.Reference{Provider: claudeagent.ProviderID, Method: credential.OAuth, ID: "external-claude-code"}, MaxAttempts: 1, Source: "test"}
	textSelection := provider.Selection{Version: 1, Provider: textProvider, Model: textModel, Auth: credential.Reference{Method: credential.None}, MaxAttempts: 1, Source: "test"}
	config := RuntimeConfig{
		Identity:         RuntimeIdentity{Version: 1, Workspace: t.TempDir(), SystemPrompt: "Answer the user.", Profile: profile.Default(), Provider: agySelection, Agy: &agyagent.Config{Binary: "/opt/antigravity/bin/agy"}},
		SessionDirectory: filepath.Join(t.TempDir(), "sessions"),
		Providers:        registry,
		Backends: map[string]ProviderRuntime{
			claudeagent.ProviderID: {Provider: claudeSelection, ReasoningEffort: "medium", Claude: &claudeagent.Config{Binary: "/usr/bin/claude"}},
			textProvider:           {Provider: textSelection, ReasoningEffort: "medium"},
		},
		Credentials: credential.ResolverFunc(func(context.Context, credential.Reference) (credential.Material, error) {
			return credential.Material{}, nil
		}),
	}
	factory, _, err := NewRuntimeFactory(config)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := factory(t.Context(), "record-tools")
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()

	if len(runtime.Tools.StaticDefinitions()) != 0 {
		t.Fatal("antigravity route advertised Unreal tool definitions")
	}
	translator, ok := runtime.Tools.Resolve(tool.AntigravityCLIName)
	if !ok {
		t.Fatal("antigravity route lacks the antigravity_cli record")
	}
	if status := translator.Translate(recordToolContext{}, llm.ToolCall{CallID: "missing", Arguments: `{"tool":"Bash"}`}); status.Error != "Antigravity CLI reported no result for this call" {
		t.Fatalf("antigravity_cli translator = %q", status.Error)
	}
	for _, name := range []string{tool.ClaudeCodeName, tool.BashName, tool.ViewImageName, tool.ReadName} {
		if _, ok := runtime.Tools.Resolve(name); ok {
			t.Fatalf("antigravity route exposed %q", name)
		}
	}

	choice, err := config.BindSelection(sessionstore.RuntimeSelection{Version: 1, Provider: claudeagent.ProviderID, Model: "claude-model", Effort: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.ApplySelection(choice); err != nil {
		t.Fatal(err)
	}
	translator, ok = runtime.Tools.Resolve(tool.ClaudeCodeName)
	if !ok {
		t.Fatal("claude route lacks the claude_code record")
	}
	if status := translator.Translate(recordToolContext{}, llm.ToolCall{CallID: "missing", Arguments: `{"tool":"Bash"}`}); status.Error != "Claude Code reported no result for this call" {
		t.Fatalf("claude_code translator = %q", status.Error)
	}
	if _, ok := runtime.Tools.Resolve(tool.AntigravityCLIName); ok {
		t.Fatal("claude route exposed antigravity_cli")
	}
	if _, ok := runtime.Tools.Resolve(tool.BashName); !ok {
		t.Fatal("claude route lost Bash")
	}
	if definitions := runtime.Tools.StaticDefinitions(); len(definitions) != 1 || definitions[0].Tool.Name != tool.BashName {
		t.Fatalf("claude route definitions = %+v", definitions)
	}

	choice, err = config.BindSelection(sessionstore.RuntimeSelection{Version: 1, Provider: textProvider, Model: textModel.ID, Effort: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.ApplySelection(choice); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{tool.ClaudeCodeName, tool.AntigravityCLIName} {
		if _, ok := runtime.Tools.Resolve(name); ok {
			t.Fatalf("text-only route exposed %q", name)
		}
	}
	if len(runtime.Tools.StaticDefinitions()) != 0 {
		t.Fatal("text-only route advertised tool definitions")
	}
}
