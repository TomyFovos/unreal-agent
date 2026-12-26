//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"time"
)

func TestCompatibleAddAndSelectWhileHostRunning(t *testing.T) {
	f, cli := normalFixture(t, true, true)
	profile := provider.Compatible{Name: "社内モデル", BaseURL: "https://assistant.invalid/v1", Protocol: provider.ChatCompletions, Models: []string{"team/a", "team/b"}}
	s, err := profile.Selection()
	if err != nil {
		t.Fatal(err)
	}
	l := launcher{start: f.start, attach: func(ctx context.Context, c *gateway.Client, id session.ID, _ string) error {
		d, ok := ctx.Value(launcherConnectionKey{}).(launcherConnections)
		if !ok || d.connectionDirectory == "" || d.scope.defaultFile == "" {
			t.Fatal("launch credentials missing")
		}
		if err := d.SaveKey(ctx, &profile, credential.NewSecret("sensitive-dummy-key")); err != nil {
			t.Fatal(err)
		}
		out, err := modelExchange(ctx, c.Extension, modelRequest{Action: "model.providers", ID: id, Refresh: true})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(out.Providers, func(b modelcatalog.Provider) bool {
			return b.ID == s.Provider && b.Name == profile.Name && b.Tools && b.Availability == "available"
		}) {
			t.Fatal(out.Providers)
		}
		if err := d.AddModels(ctx, profile, []string{"team/new"}); err != nil {
			t.Fatal(err)
		}
		// Do not trigger another provider rediscovery.
		current, err := modelExchange(ctx, c.Extension, modelRequest{Action: "model.catalog", ID: id, Provider: s.Provider})
		if err != nil || current.Catalog == nil {
			t.Fatal("catalog", err)
		}
		for _, name := range []string{"team/a", "team/b", "team/new"} {
			m, err := current.Catalog.Find(name)
			if err != nil || !m.EffortUnknown || !m.AllowsEffort("") || m.AllowsEffort(llm.ReasoningEffortMax) {
				t.Fatal(name, m, err)
			}
		}
		v, err := c.Inspect(ctx, id, 0, 128)
		if err != nil {
			t.Fatal(err)
		}
		if active := multiReport(t, v).Selection; active == nil || active.Provider == s.Provider {
			t.Fatal("switched without an explicit choice")
		}
		choice := sessionstore.RuntimeSelection{Version: 1, RequestID: "choice-test", Provider: s.Provider, Model: "team/b"}
		for _, action := range []string{"model.select", "subagent.select"} {
			reply, err := modelExchange(ctx, c.Extension, modelRequest{Action: action, ID: id, Generation: v.Generation, Selection: choice})
			if err != nil {
				t.Fatal(action, err)
			}
			if action == "subagent.select" {
				for _, name := range subagentRoleGroups {
					v := reply.SubagentRoles[name]
					if v.Provider != s.Provider || v.Model != "team/b" || v.Effort != "" {
						t.Fatal(name, v)
					}
				}
			}
		}
		return nil
	}}
	if err := l.run(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 0 || len(cli.Calls(t)) != 0 {
		t.Fatal("configuration triggered inference")
	}
	data, _ := os.ReadFile(f.o.config)
	assertNoCredentialLeak(t, string(data), "sensitive-dummy-key")
}

func TestCompatibleBindingAndKeyRotation(t *testing.T) {
	for _, protocol := range []string{provider.Responses, provider.ChatCompletions} {
		t.Run(protocol, func(t *testing.T) {
			received := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/"+protocol {
					t.Error("wrong protocol", r.URL.Path)
				}
				received <- r.Header.Get("Authorization")
				if protocol == provider.Responses {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-1","status":"completed","output":[],"usage":{}}}`+"\n\n")
				} else {
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"id":"chat-1","model":"team/b","choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens":30,"completion_tokens_details":{"reasoning_tokens":7}}}`)
				}
			}))
			defer server.Close()
			ctx := t.Context()
			d := connectionDirectory(filepath.Join(t.TempDir(), "credentials"))
			p := provider.Compatible{Name: "社内", BaseURL: server.URL + "/v1", Protocol: protocol, Models: []string{"team/a", "team/b"}}
			if err := d.SaveKey(ctx, &p, credential.NewSecret("first-key")); err != nil {
				t.Fatal(err)
			}
			profiles, err := d.Profiles()
			if err != nil || len(profiles) != 1 {
				t.Fatal(profiles, err)
			}
			s, err := profiles[0].Selection()
			if err != nil {
				t.Fatal(err)
			}
			public, err := os.ReadFile(filepath.Join(string(d), s.Provider+".profile"))
			if err != nil || strings.Contains(string(public), "first-key") {
				t.Fatal("unsafe profile")
			}
			registry, err := registeredProviders(agentrunner.RuntimeIdentity{Provider: s}, nil)
			if err != nil {
				t.Fatal(err)
			}
			resolver, err := childCredentials("", string(d), "")
			if err != nil {
				t.Fatal(err)
			}
			cfg := agentrunner.RuntimeConfig{Providers: registry, Credentials: resolver, Identity: agentrunner.RuntimeIdentity{Provider: s}}
			choice, err := cfg.BindSelection(sessionstore.RuntimeSelection{Version: 1, Provider: s.Provider, Model: "team/b"})
			if err != nil || strings.Contains(choice.Binding, "first-key") {
				t.Fatal("unsafe binding", err)
			}
			var raw agentrunner.ProviderRuntime
			if err := json.Unmarshal([]byte(choice.Binding), &raw); err != nil {
				t.Fatal(err)
			}
			restored := raw.Provider
			restored.Model.ID = choice.Model
			if _, err := registry.WithModel(restored); err != nil {
				t.Fatal(err)
			}
			client, _, err := registry.Build(provider.BuildConfig{Resolver: resolver, Selection: restored})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			for _, key := range []string{"first-key", "replacement-key"} {
				if key == "replacement-key" {
					if err := d.SaveKey(ctx, &p, credential.NewSecret(key)); err != nil {
						t.Fatal(err)
					}
				}
				r, err := client.Respond(ctx, llm.Request{Model: llm.Model{ID: choice.Model}, Input: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleUser, Text: "hello"}}}}, llm.RequestOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if protocol == provider.ChatCompletions && (r.Usage.InputTokens != 120 || r.Usage.CachedInputTokens != 100 || r.Usage.OutputTokens != 30 || r.Usage.ReasoningTokens != 7) {
					t.Fatal(r.Usage)
				}
				if <-received != "Bearer "+key {
					t.Fatal("credential not refreshed")
				}
			}
			restored.Endpoint = "https://other.invalid/v1"
			if _, _, err := registry.Build(provider.BuildConfig{Resolver: resolver, Selection: restored}); err == nil {
				t.Fatal("key accepted for a changed endpoint")
			}
		})
	}
}

func TestSubagentProvidersCLI(t *testing.T) {
	h := prepareAPIChildren(t, true, false)
	p := provider.Compatible{Name: "Named Chat", BaseURL: h.cfg.Providers["opencode-go"].Provider.Endpoint, Protocol: provider.ChatCompletions, Models: []string{"accounts/team/models/worker-1"}}
	delete(h.cfg.Providers, "opencode-go")
	d := connectionDirectory(h.store)
	const dummy = "private-test-key"
	if err := d.SaveKey(t.Context(), &p, credential.NewSecret(dummy)); err != nil {
		t.Fatal(err)
	}
	s, err := p.Selection()
	if err != nil {
		t.Fatal(err)
	}
	h.cfg.Providers[s.Provider] = agentrunner.ProviderRuntime{Provider: s}
	h.start(t)
	h.designer(t)
	before := h.mustCLI(t, "", "model", "show")
	if err := d.AddModels(t.Context(), p, []string{"team/worker-2"}); err != nil {
		t.Fatal(err)
	}
	listing := h.mustCLI(t, "", "providers")
	for _, want := range []string{p.Name, s.Provider, p.Models[0], "team/worker-2", "--effort"} {
		if !strings.Contains(listing, want) {
			t.Errorf("missing %q in provider list", want)
		}
	}
	for _, private := range []string{dummy, p.BaseURL, h.store} {
		if strings.Contains(listing, private) {
			t.Fatal("provider list contains connection material")
		}
	}
	if _, err := h.cli(t, "", "providers", "extra"); err == nil {
		t.Fatal("unexpected providers argument accepted")
	}
	// Neither a guessed provider nor an unsupported effort should reach
	// inference or suggest signing into an unrelated subscription.
	for _, tc := range []struct{ id, want string }{
		{"fireworks-ai", "subagent providers"},
		{s.Provider, "省いて"},
	} {
		out, err := h.cli(t, "Check the connection", "start", "--template", "worker-max", "--provider", tc.id, "--model", p.Models[0], "--effort", "max")
		if err == nil || !strings.Contains(out, tc.want) || strings.Contains(out, "codex login") {
			t.Fatalf("unexpected start guidance for %s: %v %s", tc.id, err, out)
		}
	}
	if after := h.mustCLI(t, "", "model", "show"); after != before {
		t.Fatal("provider lookup changed the selected roles")
	}
	h.server.mu.Lock()
	defer h.server.mu.Unlock()
	if len(h.server.models) != 0 || h.codexCalls.Load() != 0 {
		t.Fatal("provider lookup started inference")
	}
}

func TestCompatibleLeadWorkerAndReopen(t *testing.T) {
	checkCompatibleLeadWorkerAndReopen(t, false, "")
}

func TestCompatibleAddedModelLeadWorkerAndReopen(t *testing.T) {
	checkCompatibleLeadWorkerAndReopen(t, true, "")
}

func TestCompatibleResponsesExplicitEffort(t *testing.T) {
	checkCompatibleLeadWorkerAndReopen(t, true, llm.ReasoningEffortMax)
}

func checkCompatibleLeadWorkerAndReopen(t *testing.T, addAfterStartup bool, effort llm.ReasoningEffort) {
	t.Helper()
	h := prepareAPIChildren(t, true, false)
	h.gpt.mu.Lock()
	h.gpt.routingOnly = true
	h.gpt.mu.Unlock()
	p := provider.Compatible{Name: "Custom", BaseURL: h.cfg.Providers["opencode-go"].Provider.Endpoint, Protocol: provider.Responses, Models: []string{"other-model", "team-worker"}}
	delete(h.cfg.Providers, "opencode-go")
	if addAfterStartup {
		p.Models = p.Models[:1]
	}
	if err := connectionDirectory(h.store).SaveKey(t.Context(), &p, credential.NewSecret("dummy-custom-key")); err != nil {
		t.Fatal(err)
	}
	s, err := p.Selection()
	if err != nil {
		t.Fatal(err)
	}
	h.cfg.Providers[s.Provider] = agentrunner.ProviderRuntime{Provider: s}
	h.start(t)
	view := h.designer(t)
	if addAfterStartup {
		if err := connectionDirectory(h.store).AddModels(t.Context(), p, []string{"team-worker"}); err != nil {
			t.Fatal(err)
		}
	}
	choice := sessionstore.RuntimeSelection{Provider: s.Provider, Model: "team-worker", Effort: effort}
	if _, err := modelExchange(t.Context(), h.client.Extension, modelRequest{Action: "subagent.select", ID: "designer", Selection: choice}); err != nil {
		t.Fatal(err)
	}
	input := inbox.ID("compat-lead")
	if _, err := modelExchange(t.Context(), h.client.Extension, modelRequest{Action: "child.start", ID: "designer", Generation: view.Generation, InputID: input, Template: "lead", Task: "Implement the feature.\nVerify it."}); err != nil {
		t.Fatal(err)
	}
	handle := subagent.StartOperationID("designer", input)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	_, completed, err := waitSubscribedOperation(ctx, h.client, "designer", handle, operation.StatusCompleted, operation.StatusFailed, operation.StatusCanceled)
	if err != nil || completed.Status != operation.StatusCompleted {
		t.Fatal("lead did not complete", err, completed.Status)
	}
	h.mustCLI(t, "re-review the feature", "continue", string(handle))
	h.waitReport(t, string(handle), "re-reviewed")
	h.gpt.mu.Lock()
	defer h.gpt.mu.Unlock()
	if len(h.gpt.workerEffort) == 0 || len(h.gpt.leadEfforts) == 0 || h.codexCalls.Load() != 0 {
		t.Fatal("unexpected child routing")
	}
	for _, actual := range slices.Concat(h.gpt.leadEfforts, h.gpt.workerEffort) {
		if actual != string(effort) {
			t.Fatalf("Responses wire effort = %q, want %q", actual, effort)
		}
	}
	h.server.mu.Lock()
	defer h.server.mu.Unlock()
	if len(h.server.models) == 0 {
		t.Fatal("no model requests")
	}
	for i, model := range h.server.models {
		if model != "team-worker" || h.server.keys[i] != "Bearer dummy-custom-key" {
			t.Fatal("incorrect profile for lead/worker/reopen")
		}
	}
}

func TestDamagedProfileDoesNotDisableHealthyRoutes(t *testing.T) {
	d := connectionDirectory(filepath.Join(t.TempDir(), "connections"))
	bad := provider.Compatible{Name: "repair", Protocol: provider.Responses, BaseURL: "https://one.invalid/v1", Models: []string{"a"}}
	good := provider.Compatible{Name: "healthy", Protocol: provider.ChatCompletions, BaseURL: "https://two.invalid/v1", Models: []string{"b"}}
	save := func(p provider.Compatible) {
		t.Helper()
		if err := d.SaveKey(t.Context(), &p, credential.NewSecret("dummy-only")); err != nil {
			t.Fatal(err)
		}
	}
	save(bad)
	save(good)
	selected, _ := bad.Selection()
	path := filepath.Join(string(d), selected.Provider+".profile")
	if err := os.WriteFile(path, []byte("corrupt-private-content"), 0600); err != nil {
		t.Fatal(err)
	}
	profiles, err := d.Profiles()
	if err == nil || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), selected.Provider[:15]) || len(profiles) != 1 || profiles[0].Name != good.Name {
		t.Fatalf("diagnostic %v, valid profiles %d", err, len(profiles))
	}
	save(good)
	config := serveConfiguration{Providers: map[string]agentrunner.ProviderRuntime{}}
	registerCompatible(&config, string(d))
	if len(config.Providers) != 1 || len(config.providerDiagnostics) != 1 {
		t.Fatal("expected healthy connection + single warning")
	}
	save(bad)
	if profiles, err := d.Profiles(); err != nil || len(profiles) != 2 {
		t.Fatalf("repair %v %d", err, len(profiles))
	}
}
