package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/openaicodex"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/opencodego"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/profile"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
	"github.com/unreallabsai/unreal-agent/internal/privateexport"
)

// Normal discovery adds registrations, never replaces Runtime or permissions.
type normalLauncherConfig struct {
	APIKeys           map[string]credential.Source `json:",omitzero"`
	Version           int
	DiscoverProviders *bool `json:",omitzero"`
	// ClaudeBinary is an explicit Claude Code executable (--bootstrap-claude-binary).
	ClaudeBinary string `json:",omitzero"`
	// Native auto detection validates routing and the source; environment labels
	// or proxy strings alone cannot authorize Docker or credential fallback.
	CodexDisabled           bool `json:",omitzero"`
	ClaudeDisabled          bool `json:",omitzero"`
	CodexDockerSandboxOAuth bool `json:",omitzero"`
	CodexAuto               bool `json:",omitzero"`
}

type normalRuntimeError struct {
	Code        string
	Provider    string
	Diagnostics []string
	Providers   []modelcatalog.Provider
}

func (e *normalRuntimeError) Error() string {
	if len(e.Providers) > 0 {
		text := "利用できる接続先がありません。"
		for _, p := range e.Providers {
			text += "\n" + modelcatalog.ProviderName(p.ID) + ": " + p.Reason.ProviderHint(p.ID)
		}
		return text + "\n済んだら unreal を起動してください。"
	}
	switch e.Code {
	case "providers_unavailable":
		return "利用できる接続先がありません。Codex: codex login。Claude: claude を起動して /login。ログイン後に unreal を起動してください。"
	case "initial_provider_unavailable":
		return modelcatalog.ProviderName(e.Provider) + " を利用できません。" + modelcatalog.AuthRequired.ProviderHint(e.Provider) + "。ログイン後に unreal を起動してください。"
	case "catalog_unavailable":
		if e.Provider == opencodego.ProviderID {
			return "OpenCode Go のモデル一覧を読み取れません。通信を確認してから unreal を起動してください。"
		}
		return "モデル一覧を読み取れません。CLI の起動・ログイン状態を確認してから unreal を起動してください。"
	default:
		return "起動設定を読み込めませんでした。設定を確認してから unreal を起動してください。"
	}
}

func discoverCodex(ctx context.Context, option string, getenv func(string) string) (agentrunner.ProviderRuntime, error) {
	return discoverCodexSource(ctx, option, getenv, false)
}

func discoverCodexSource(ctx context.Context, option string, getenv func(string) string, sandbox bool) (agentrunner.ProviderRuntime, error) {
	path, err := externalCodexAuthFile(option, getenv)
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	ref := credential.Reference{Provider: "openai-codex", Method: credential.OAuth, ID: "external-codex"}
	var resolver credential.Resolver = provider.ExternalCodex(openaicodex.Config{AuthFile: path})
	if sandbox {
		ref = credential.Reference{Provider: "openai-codex", Method: credential.DockerSandboxOAuth, ID: "docker-sandbox-oauth"}
		resolver = provider.DockerSandboxCodex(openaicodex.DockerSandboxSource{AuthFile: path, Getenv: getenv})
	} else {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return agentrunner.ProviderRuntime{}, &credential.Error{Code: "external_reauth_required"}
		}
	}
	// Resolve with the existing external owner, then discard the material. It is
	// never imported, copied to config, logged or retained by discovery.
	if _, err = resolver.Resolve(ctx, ref); err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	if sandbox {
		if _, err = openaicodex.DockerSandboxProxyURL(getenv); err != nil {
			return agentrunner.ProviderRuntime{}, err
		}
	}
	catalog, _ := codexCatalogReader(path, sandbox, getenv)(ctx, false)
	model, err := initialCatalogModel(catalog, "")
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	return agentrunner.ProviderRuntime{Provider: provider.Selection{Version: 1, Provider: "openai-codex", Model: provider.Model{ID: model.ID}, Endpoint: openaicodex.BaseURL, Auth: ref, MaxAttempts: openaicodex.DefaultMaxAttempts, MaxStreamAttempts: openaicodex.DefaultMaxStreamAttempts, Source: "external CLI catalog / local bootstrap"}, ReasoningEffort: model.DefaultEffort}, nil
}

func discoverCodexAuto(ctx context.Context, option string, getenv func(string) string) (agentrunner.ProviderRuntime, error) {
	path, err := externalCodexAuthFile(option, getenv)
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	sandbox, err := (openaicodex.DockerSandboxSource{AuthFile: path, Getenv: getenv}).DetectRoute()
	if err != nil {
		return agentrunner.ProviderRuntime{}, err
	}
	return discoverCodexSource(ctx, option, getenv, sandbox)
}

func initialCatalogModel(c modelcatalog.Catalog, id string) (modelcatalog.Model, error) {
	for _, m := range c.Models {
		if id != "" && !m.Matches(id) {
			continue
		}
		if m.SupportsEffort != nil && !*m.SupportsEffort {
			m.DefaultEffort = ""
			return m, nil
		}
		if m.AllowsEffort(m.DefaultEffort) {
			return m, nil
		}
		if len(m.Efforts) > 0 {
			m.DefaultEffort = m.Efforts[0]
			return m, nil
		}
	}
	return modelcatalog.Model{}, &normalRuntimeError{Code: "catalog_unavailable"}
}

// credentials is the managed store OpenCode Go's key is read from; empty skips
// OpenCode Go.
func registerNormalProviders(ctx context.Context, config serveConfiguration, codexFile, credentials string, getenv func(string) string) (serveConfiguration, error) {
	return registerProviders(ctx, config, codexFile, credentials, getenv,
		"openai-codex", claudeagent.ProviderID, opencodego.ProviderID, copilotagent.ProviderID, agyagent.ProviderID)
}

// Only discover the routes in this caller's contract. Explicit API profiles
// still come from the launcher, independently of optional CLI discovery.
func registerProviders(ctx context.Context, config serveConfiguration, codexFile, credentials string, getenv func(string) string, discoverIDs ...string) (serveConfiguration, error) {
	discover := true
	if config.Launcher != nil {
		if config.Launcher.Version != 1 {
			return config, &normalRuntimeError{Code: "unsupported_launcher_version"}
		}
		if config.Launcher.CodexAuto && (config.Launcher.CodexDockerSandboxOAuth || config.Launcher.CodexDisabled) {
			return config, &normalRuntimeError{Code: "conflicting_codex_route"}
		}
		if config.Launcher.DiscoverProviders != nil && !*config.Launcher.DiscoverProviders {
			discover = false
		}
	}
	config.Providers = cloneBackends(config.Providers)
	config.providerStatuses = nil
	config.providerDiagnostics = nil

	var apiErr error
	config, apiErr = registerAPIProviders(ctx, config, getenv)
	if apiErr != nil {
		return config, apiErr
	}
	if !discover {
		return config, nil
	}
	registerCompatible(&config, credentials)
	// Fixed traversal only controls registration order, never initial selection.
	// Claude is the Claude Code route (U21); the older claude-code route is
	// no longer discovered.
	for _, id := range discoverIDs {
		if buildfeatures.Disabled(id) {
			continue
		}
		if config.Runtime.Provider.Provider == id || config.Providers[id].Provider.Provider != "" {
			config.providerStatuses = append(config.providerStatuses, modelcatalog.Provider{ID: id, Name: modelcatalog.ProviderName(id), Availability: "available"})
			continue
		}
		if config.Launcher != nil && (id == "openai-codex" && config.Launcher.CodexDisabled || id == claudeagent.ProviderID && config.Launcher.ClaudeDisabled) {
			config.providerStatuses = append(config.providerStatuses, unavailableProvider(id, modelcatalog.ProviderDisabled))
			continue
		}
		var p agentrunner.ProviderRuntime
		var err error
		if id == opencodego.ProviderID {
			// Only with its key stored: otherwise nothing remote is read and no
			// status is shown, as before OpenCode Go (docs/opencode-go.md).
			var stored bool
			if stored, err = openCodeGoKeyStored(ctx, credentials); err == nil && !stored {
				continue
			}
			if err == nil {
				p, err = discoverOpenCodeGo(ctx)
			}
		} else if id == "openai-codex" {
			if config.Launcher != nil && config.Launcher.CodexAuto {
				p, err = discoverCodexAuto(ctx, codexFile, getenv)
			} else {
				p, err = discoverCodexSource(ctx, codexFile, getenv, config.Launcher != nil && config.Launcher.CodexDockerSandboxOAuth)
			}
		} else if id == copilotagent.ProviderID {
			// Starting never runs the Copilot CLI: its login and model list
			// are read beside the serving Host (discoverCopilotInBackground)
			// or when the user asks for it with /model refresh
			// (normalRediscovery). As before, the route adds no status row,
			// so the other routes' status shapes stay as they were, and a
			// recorded route keeps the row it already gets (U15, U21, U32).
			continue
		} else if id == agyagent.ProviderID {
			p, err = discoverAgyAgent(ctx, config, getenv)
		} else {
			p, err = discoverClaudeAgent(ctx, config, getenv)
		}
		if ctx.Err() != nil {
			return config, ctx.Err()
		}
		if err == nil {
			config.Providers[id] = p
			config.providerStatuses = append(config.providerStatuses, modelcatalog.Provider{ID: id, Name: modelcatalog.ProviderName(id), Availability: "available"})
		} else {
			if id == agyagent.ProviderID {
				// Not installed: /model and the first-run preflight stay exactly as
				// they were until the CLI exists. An installed but signed-out CLI is
				// still shown with its reason below.
				if _, missing := agyBinary(config, getenv); missing != nil {
					continue
				}
			}
			config.providerDiagnostics = append(config.providerDiagnostics, id+": "+gateway.SafeReason(err.Error()))
			reason := providerFailureReason(err, id == "openai-codex" && config.Launcher != nil && config.Launcher.CodexDockerSandboxOAuth)
			if id == "openai-codex" && !codexCLIExists(getenv) && (reason == modelcatalog.AuthRequired || reason == modelcatalog.CatalogUnavailable) {
				reason = modelcatalog.CLIMissing
			}
			config.providerStatuses = append(config.providerStatuses, unavailableProvider(id, reason))
		}
	}
	return config, nil
}

func cloneBackends(in map[string]agentrunner.ProviderRuntime) map[string]agentrunner.ProviderRuntime {
	out := make(map[string]agentrunner.ProviderRuntime, len(in))
	for id, p := range in {
		out[id] = p
	}
	return out
}

type initialProviderChooser func([]string) (string, error)

// chooseInitialProvider starts a new instance with Claude, the designer (U25),
// when it is available. /model switches at any time, so nothing is asked (U8).
func chooseInitialProvider(out io.Writer) initialProviderChooser {
	return func(ids []string) (string, error) {
		id := ids[0]
		if slices.Contains(ids, claudeagent.ProviderID) {
			id = claudeagent.ProviderID
		}
		fmt.Fprintf(out, "Starting with %s; /model switches provider, model and effort.\n", modelcatalog.ProviderName(id))
		return id, nil
	}
}

func bootstrapRuntime(ctx context.Context, o launchOptions, choose initialProviderChooser, getenv func(string) string) (serveConfiguration, error) {
	config := bootstrapDiscovery(o)
	if o.bootstrapMaxActiveChildren < 0 {
		return config, fmt.Errorf("MaxActiveChildren must be nonnegative")
	}
	config.MaxActiveChildren = o.bootstrapMaxActiveChildren
	config, err := registerNormalProviders(ctx, config, o.codexFile, openCodeGoStore(o.credentials, o.defaultCredentials), getenv)
	if err != nil {
		return config, err
	}
	ids := make([]string, 0, len(config.Providers))
	for id, p := range config.Providers {
		// The Copilot CLI route is used only when the user chooses it: it
		// never becomes the initial provider of a Session (U2, U8).
		if p.Provider.Auth.Method != credential.APIKey && id != copilotagent.ProviderID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	id := getenv("UNREAL_HARNESS_LLM_PROVIDER")
	if err := buildfeatures.CheckProvider(id); err != nil {
		return config, err
	}
	if id == "" {
		// Antigravity is never an automatic first choice: /model offers it once
		// the CLI is signed in, and an explicit UNREAL_HARNESS_LLM_PROVIDER still
		// selects it. An agy-only machine therefore starts on login as before.
		candidates := slices.DeleteFunc(slices.Clone(ids), func(candidate string) bool { return candidate == agyagent.ProviderID })
		if len(candidates) == 0 {
			id = loginProvider
			config.Providers[id] = loginRuntime()
		} else if len(candidates) == 1 {
			id = candidates[0]
		} else {
			id, err = choose(candidates)
			if err != nil {
				return config, err
			}
		}
	}
	p, ok := config.Providers[id]
	if !ok {
		return config, &normalRuntimeError{Code: "initial_provider_unavailable", Provider: id}
	}
	if requested := getenv("UNREAL_HARNESS_LLM_MODEL"); requested != "" {
		var catalog modelcatalog.Catalog
		models := connectionDirectory(openCodeGoStore(o.credentials, o.defaultCredentials))
		if profile, ok := provider.CompatibleModels(models.additionalModels).Profile(p.Provider); ok {
			catalog = compatibleCatalog(profile)
		} else if id == claudeagent.ProviderID {
			catalog, _, err = claudeagent.Discover(ctx, p.Claude.Binary, nil)
		} else if id == copilotagent.ProviderID {
			catalog, _, err = copilotagent.Discover(ctx, p.Copilot.Binary, nil)
		} else if id == "openai" || id == claudeagent.APIProviderID {
			catalog, err = apiBackend(p, config.apiKeySources()[id]).Catalog(ctx, false)
		} else if id == "openai-codex" {
			path, _ := externalCodexAuthFile(o.codexFile, getenv)
			catalog, err = codexCatalogReader(path, isDockerSandboxCodex(p.Provider.Auth), getenv)(ctx, false)
		} else if id == opencodego.ProviderID {
			catalog = readOpenCodeGoModels(ctx)
		} else if id == agyagent.ProviderID {
			catalog, err = agyagent.Discover(ctx, p.Agy.Binary, nil)
		}
		m, e := initialCatalogModel(catalog, requested)
		if err != nil || e != nil {
			return config, &normalRuntimeError{Code: "catalog_unavailable"}
		}
		p.Provider.Model.ID, p.ReasoningEffort = m.ID, m.DefaultEffort
	}
	workspace, err := os.Getwd()
	if err != nil {
		return config, err
	}
	config.Runtime = agentrunner.RuntimeIdentity{Version: 1, Provider: p.Provider, Profile: profile.Default(), Workspace: workspace, SystemPrompt: "Help with this workspace. Use observed evidence, respect the configured permissions, and report uncertainty explicitly.", ReasoningEffort: p.ReasoningEffort, Claude: p.Claude, Copilot: p.Copilot, Agy: p.Agy}
	delete(config.Providers, id)
	// The conservative normal profile permits only native workspace inspection.
	// No shell sandbox is supplied by the existing permission engine.
	nativeOrigins := append([]string(nil), config.Permissions.NetworkOrigins...)
	config.Permissions = permission.Config{NetworkOrigins: nativeOrigins}
	if bootstrapWorkspaceReadable(workspace, o, getenv) {
		config.Permissions.Tools = []string{"read", "grep", "glob"}
		config.Permissions.ReadRoots = []string{workspace}
	}
	if u, e := url.Parse(openaicodex.BaseURL); e == nil {
		config.Permissions.NetworkOrigins = append(config.Permissions.NetworkOrigins, u.Scheme+"://"+u.Host)
	}
	if config.Runtime.Provider.Provider == "openai" || config.Providers["openai"].Provider.Provider == "openai" {
		config.Permissions.NetworkOrigins = append(config.Permissions.NetworkOrigins, "https://api.openai.com")
	}
	maximum := permission.Config{Tools: tool.StaticNames(), FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted}
	config.PermissionModes = &permission.ModesConfig{Enabled: true, Maximum: &maximum}
	return config, nil
}

// Automatic inspection never covers the user's home or known private provider/
// Host storage. Operators can review explicit policies; bootstrap grants none
// when a workspace overlaps these sources. This reads path metadata only.
func bootstrapWorkspaceReadable(workspace string, o launchOptions, getenv func(string) string) bool {
	canonical := func(path string) string {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			return real
		}
		return filepath.Clean(path)
	}
	contains := func(root, path string) bool {
		rel, err := filepath.Rel(canonical(root), canonical(path))
		return err != nil || rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
	}
	home := getenv("HOME")
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return false
		}
	}
	if contains(workspace, home) {
		return false
	}
	protected := []string{filepath.Join(home, ".claude"), o.state, filepath.Dir(o.config), o.sessions, o.credentials, getenv("CLAUDE_CONFIG_DIR")}
	if codex, err := externalCodexAuthFile(o.codexFile, getenv); err == nil {
		protected = append(protected, filepath.Dir(codex))
	} else {
		return false
	}
	for _, path := range protected {
		if path != "" && (contains(workspace, path) || contains(path, workspace)) {
			return false
		}
	}
	return true
}

func resolveLauncherConfig(ctx context.Context, o launchOptions, choose initialProviderChooser) (serveConfiguration, error) {
	config, err := readServeConfiguration(o.config)
	if !errors.Is(err, fs.ErrNotExist) || !o.normal {
		return config, err
	}
	if choose == nil {
		choose = chooseInitialProvider(io.Discard)
	}
	config, err = bootstrapRuntime(ctx, o, choose, os.Getenv)
	if err != nil {
		return config, err
	}
	data, err := json.Marshal(config, jsontext.WithIndent("  "))
	if err != nil {
		return config, err
	}
	err = privateexport.CreateRuntimeConfig(ctx, o.config, append(data, '\n'))
	if errors.Is(err, fs.ErrExist) {
		// Another launcher/config editor won. Consume its configuration unchanged.
		return readServeConfiguration(o.config)
	}
	return config, err
}

// normalRediscovery repeats the same explicit discovery policy as startup.
// Published registrations are shared with existing runtime factories; executing
// clients keep their own configuration until the next turn boundary.
// keyStore is looked up on each refresh, so OpenCode Go's key saved after the
// Host started is found without a restart.
func normalRediscovery(config serveConfiguration, codexFile string, keyStore func() string, live *agentrunner.DiscoveredBackends, getenv func(string) string, diagnostics io.Writer) func(context.Context) error {
	return func(ctx context.Context) error {
		fresh := config
		fresh.Providers = nil
		fresh.Runtime.Provider.Provider = ""
		fresh, err := registerNormalProviders(ctx, fresh, codexFile, keyStore(), getenv)
		if err != nil {
			return err
		}
		// The user asked for this refresh, so waiting for the Copilot CLI is
		// fine here (starting never waits for it). A recorded route keeps its
		// own registration and is not looked for again. The search is marked
		// while it runs, so a child start or a selection arriving meanwhile
		// waits for its end, and a failed search leaves its reason for /model.
		var searched func()
		if !copilotRecorded(config) {
			searched = live.BeginSearch(copilotagent.ProviderID)
			defer func() {
				if searched != nil {
					searched()
				}
			}()
			runtime, e := discoverCopilotAgent(ctx, config, getenv)
			if e == nil {
				fresh.Providers[copilotagent.ProviderID] = runtime
			} else {
				if ctx.Err() == nil {
					live.Fail(copilotagent.ProviderID, providerFailureReason(e, false))
				}
				fresh.providerDiagnostics = append(fresh.providerDiagnostics, copilotagent.ProviderID+": "+gateway.SafeReason(e.Error()))
			}
		}
		if diagnostics != nil {
			for _, diagnostic := range fresh.providerDiagnostics {
				fmt.Fprintln(diagnostics, diagnostic)
			}
		}
		for id, runtime := range fresh.Providers {
			// Refresh health/catalogs without changing a recorded binding.
			if id == config.Runtime.Provider.Provider {
				runtime = agentrunner.ProviderRuntime{Provider: config.Runtime.Provider, ReasoningEffort: config.Runtime.ReasoningEffort, Claude: config.Runtime.Claude, Copilot: config.Runtime.Copilot, Agy: config.Runtime.Agy}
			} else if configured, ok := config.Providers[id]; ok {
				runtime = configured
			} else if registered, ok := live.Lookup(id); ok {
				runtime = registered.Runtime
			}
			b := apiBackendWithModels(runtime, config.apiKeySources()[id], connectionDirectory(keyStore()).additionalModels)
			if id == claudeagent.ProviderID {
				catalog := &claudeCatalog{binary: runtime.Claude.Binary}
				b.Catalog, b.Check = catalog.read, catalog.check
			} else if id == copilotagent.ProviderID {
				catalog := &copilotCatalog{binary: runtime.Copilot.Binary}
				b.Catalog, b.Check = catalog.read, catalog.check
			} else if id == agyagent.ProviderID {
				catalog := &agyCatalog{binary: runtime.Agy.Binary}
				b.Catalog, b.Check = catalog.read, catalog.check
			} else if id == "openai-codex" {
				path, err := externalCodexAuthFile(codexFile, getenv)
				if err != nil {
					return err
				}
				b.Catalog = codexCatalogReader(path, isDockerSandboxCodex(runtime.Provider.Auth), getenv)
			} else if id == opencodego.ProviderID {
				b.Catalog = (&openCodeGoCatalog{}).read
			}
			live.Register(b)
		}
		live.SetStatuses(fresh.providerStatuses)
		return nil
	}
}

func codexCLIExists(getenv func(string) string) bool {
	for _, dir := range filepath.SplitList(getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, "codex")); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return true
		}
	}
	return false
}
