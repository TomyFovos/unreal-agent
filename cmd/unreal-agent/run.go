package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/authflow"
	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/dap"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/opencodego"
	"github.com/unreallabsai/unreal-agent/harness/lsp"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

type serveConfiguration struct {
	providerStatuses    []modelcatalog.Provider
	providerDiagnostics []string
	// Launcher is nonsecret local discovery policy, outside Session identity.
	Launcher          *normalLauncherConfig `json:",omitzero"`
	Context           contextengine.Config  `json:",omitzero"`
	Runtime           agentrunner.RuntimeIdentity
	Permissions       permission.Config
	PermissionModes   *permission.ModesConfig `json:",omitzero"`
	LanguageServers   []lsp.ServerConfig
	DebugAdapters     []dap.AdapterConfig
	Subagents         map[string]childTemplate
	MaxActiveChildren int `json:",omitzero"`
	// Additional registered backends. Runtime.Provider remains the initial
	// provider, preserving existing single-provider configuration identities.
	Providers        map[string]agentrunner.ProviderRuntime `json:",omitzero"`
	SubagentDefaults *subagentDefaults                      `json:",omitzero"`
	DisableSubagents bool                                   `json:",omitzero"`
	// ReplyPath enables the forked reply path (答える道); off (default) keeps
	// the current behaviour exactly.
	ReplyPath bool `json:",omitzero"`
}

func run(ctx context.Context, args []string, output io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: unreal-agent serve|attach (see docs/architecture.md)")
	}
	flags := flag.NewFlagSet("unreal-agent "+args[0], flag.ContinueOnError)
	flags.SetOutput(output)
	socket := flags.String("socket", "", "absolute private Unix socket path")
	switch args[0] {
	case "archive":
		return runArchive(ctx, args[1:], output)
	case "providers":
		return runProviderPreflight(ctx, args[1:], output)
	case "folders":
		return runFolders(ctx, args[1:], output)
	case "mobile":
		return runMobile(ctx, args[1:], output)
	case "serve", "exec":
		normal := flags.Bool("normal-runtime", false, "enable normal launcher provider discovery (internal launcher option)")
		path := flags.String("config", "", "nonsecret runtime/policy JSON configuration")
		directory := flags.String("session-directory", "", "canonical session directory")
		credentials := flags.String("credential-directory", "", "private credential store; optional for unauthenticated providers")
		defaultCredentials := flags.String("default-credential-directory", "", "store OpenCode Go's key is read from without --credential-directory, when it exists; never created (internal launcher option)")
		codexFile := flags.String("codex-auth-file", "", "existing private Codex auth file path; defaults to Codex environment discovery")
		promptFile := flags.String("prompt-file", "", "exec: UTF-8 task input file")
		sessionID := flags.String("session", "", "exec: new Session ID")
		mode := flags.String("permission-mode", "full_access", "exec: permission mode selected by the operator")
		subagentModelFile := flags.String("subagent-model-file", "", "shared initial default for Session role selections (internal launcher option)")
		modelVersionsFile := flags.String("model-versions-file", "", "latest/all switch for older model versions, model-versions.json (internal launcher option)")
		subscriptionUsageFile := flags.String("subscription-usage-file", "", "shared latest live subscription usage file (internal launcher option)")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *path == "" || *directory == "" || *socket == "" || flags.NArg() != 0 {
			return errors.New("serve requires --config, --session-directory and --socket")
		}
		if args[0] == "serve" {
			configureHostMemory(ctx)
		}
		if args[0] == "exec" && (*promptFile == "" || *sessionID == "" || !permission.Mode(*mode).Valid()) {
			return errors.New("exec requires --prompt-file, --session and a valid --permission-mode")
		}
		// Registered before the Host's Close defer, so LIFO shutdown closes the
		// Host first (flushing pending observations) and only then the store.
		subscriptionUsagePath := absolutePath(*subscriptionUsageFile)
		subscriptionStore := newSubscriptionUsageStore(subscriptionUsagePath)
		defer subscriptionStore.Close()
		setHeapProfileSource(ctx, heapRoleHost, nil)
		config, err := readServeConfiguration(*path)
		if err != nil {
			return err
		}
		contextFile, err := contextengine.NewConfigFile(*path, config.Context)
		if err != nil {
			return err
		}
		normalMode := *normal || config.Launcher != nil
		keyStore := func() string { return openCodeGoStore(*credentials, *defaultCredentials) }
		if normalMode {
			config, err = registerNormalProviders(ctx, config, *codexFile, keyStore(), os.Getenv)
			if err != nil {
				return err
			}
			config = withOpenCodeGoOrigin(config)
		}
		openCodeGo := usesOpenCodeGo(config)
		// Built-in subagents are derived per Host, not part of a Session's
		// recorded identity, so Sessions from before them still resume. Only
		// they follow subagent model; an operator's templates stay as configured.
		builtinSubagents := false
		subagentModelPath := ""
		if len(config.Subagents) == 0 {
			if config.SubagentDefaults == nil {
				subagentModelPath = absolutePath(*subagentModelFile)
			}
			// An unreadable choice counts as Codex here; each start then
			// reports it rather than running another model.
			chosen, _ := readSubagentModel(subagentModelPath)
			if defaults := defaultSubagents(config, chosen, subagentModelPath != ""); defaults != nil {
				maximum := withChildTools(*config.PermissionModes.Maximum)
				config.PermissionModes.Maximum = &maximum
				config.Subagents, builtinSubagents = defaults, config.SubagentDefaults == nil
			}
		}
		policy, err := permission.New(agentrunner.WithCLIRecords(config.Permissions))
		if err != nil {
			return err
		}
		defer policy.Close()
		capabilityPolicy := policy
		var modeMaximum *permission.Policy
		if config.PermissionModes != nil {
			if err = config.PermissionModes.Validate(); err != nil {
				return err
			}
			if config.PermissionModes.Enabled {
				modeMaximum, err = permission.New(agentrunner.WithCLIRecords(*config.PermissionModes.Maximum))
				if err != nil {
					return err
				}
				defer modeMaximum.Close()
				capabilityPolicy = modeMaximum
			}
		}
		var resolver credential.Resolver
		var auth *authflow.Service
		if *credentials != "" {
			store, e := credential.OpenLocal(*credentials)
			if e != nil {
				return e
			}
			manager := credential.NewManager(store)
			resolver = manager
			auth = authflow.New(manager)
		} else if normalMode && *defaultCredentials != "" {
			resolver = withDefaultOpenCodeGoStore(nil, *defaultCredentials)
		}
		var codexPath string
		credentialConfig := config
		if builtinSubagents {
			credentialConfig.Subagents = nil
		} // defaults resolve the Session's chosen connection at start
		if *codexFile != "" || needsExternalCodex(credentialConfig) {
			codexPath, err = externalCodexAuthFile(*codexFile, os.Getenv)
			if err != nil {
				return err
			}
			resolver = withExternalCodexCredentials(resolver, codexPath)
		}
		resolver = credential.WithSources(resolver, config.apiKeySources(), os.Getenv)
		if normalMode && codexPath == "" {
			resolver = withCodexDiscoveryCredentials(resolver, *codexFile, os.Getenv)
		}
		for _, diagnostic := range config.providerDiagnostics {
			fmt.Fprintln(output, diagnostic)
		}
		registry, err := registeredProviders(config.Runtime, config.Providers)
		if err != nil {
			return err
		}
		connections := connectionDirectory(*credentials)
		if connections == "" && normalMode {
			connections = connectionDirectory(*defaultCredentials)
		}
		registry = registry.WithCompatibleModels(connections.additionalModels)
		codexRead := codexCatalogReader(codexPath, isDockerSandboxCodex(config.Runtime.Provider.Auth) || isDockerSandboxCodex(config.Providers["openai-codex"].Provider.Auth), os.Getenv)
		health := map[string]func(context.Context) error{}
		var claudeAgent *claudeCatalog
		if binary, e := claudeBinary(config, os.Getenv); e == nil && (config.Runtime.Provider.Provider == claudeagent.ProviderID || config.Providers[claudeagent.ProviderID].Provider.Provider != "") {
			claudeAgent = &claudeCatalog{binary: binary}
			health[claudeagent.ProviderID] = claudeAgent.check
		}
		var agyAgent *agyCatalog
		if binary, e := agyBinary(config, os.Getenv); e == nil && (config.Runtime.Provider.Provider == agyagent.ProviderID || config.Providers[agyagent.ProviderID].Provider.Provider != "") {
			agyAgent = &agyCatalog{binary: binary}
			health[agyagent.ProviderID] = agyAgent.check
		}
		var copilotAgent *copilotCatalog
		if binary, e := copilotBinary(config, os.Getenv); e == nil && (config.Runtime.Provider.Provider == copilotagent.ProviderID || config.Providers[copilotagent.ProviderID].Provider.Provider != "") {
			copilotAgent = &copilotCatalog{binary: binary}
			health[copilotagent.ProviderID] = copilotAgent.check
		}
		languageTools, err := agentrunner.NewLanguageTools(permission.WithPolicy(ctx, policy), config.Runtime.Workspace, config.LanguageServers)
		if err != nil {
			return err
		}
		defer languageTools.Close()
		catalogs := map[string]func(context.Context) (modelcatalog.Catalog, error){"openai-codex": func(readCtx context.Context) (modelcatalog.Catalog, error) {
			return codexRead(readCtx, false)
		}}
		if claudeAgent != nil {
			catalogs[claudeagent.ProviderID] = func(readCtx context.Context) (modelcatalog.Catalog, error) { return claudeAgent.read(readCtx, false) }
		}
		if agyAgent != nil {
			catalogs[agyagent.ProviderID] = func(readCtx context.Context) (modelcatalog.Catalog, error) { return agyAgent.read(readCtx, false) }
		}
		if copilotAgent != nil {
			catalogs[copilotagent.ProviderID] = func(readCtx context.Context) (modelcatalog.Catalog, error) { return copilotAgent.read(readCtx, false) }
		}
		var openCodeGoModels *openCodeGoCatalog
		if openCodeGo {
			openCodeGoModels = &openCodeGoCatalog{url: openCodeGoModelsURL(config)}
			catalogs[opencodego.ProviderID] = func(readCtx context.Context) (modelcatalog.Catalog, error) {
				return openCodeGoModels.read(readCtx, false)
			}
		}
		apiReads := map[string]func(context.Context, bool) (modelcatalog.Catalog, error){}
		apiRuntimes := cloneBackends(config.Providers)
		apiRuntimes[config.Runtime.Provider.Provider] = agentrunner.ProviderRuntime{Provider: config.Runtime.Provider, ReasoningEffort: config.Runtime.ReasoningEffort, Claude: config.Runtime.Claude, Copilot: config.Runtime.Copilot, Agy: config.Runtime.Agy}
		for id, p := range apiRuntimes {
			if b := apiBackendWithModels(p, config.apiKeySources()[id], registry.CompatibleModels()); b.Catalog != nil {
				apiReads[id], health[id] = b.Catalog, b.Check
				catalogs[id] = func(ctx context.Context) (modelcatalog.Catalog, error) { return b.Catalog(ctx, false) }
			}
		}
		childDefaultCredentials := ""
		var discovered *agentrunner.DiscoveredBackends
		if normalMode {
			childDefaultCredentials = *defaultCredentials
			discovered = &agentrunner.DiscoveredBackends{}
		}
		modelVersionsPath := absolutePath(*modelVersionsFile)
		runtimeConfig, templates, err := withParentSubagents(agentrunner.RuntimeConfig{ModelVersions: agentrunner.NewModelVersionFilter(modelVersionsPath), CredentialSources: config.apiKeySources(), BuiltinSubagents: builtinSubagents, ReplyPath: config.ReplyPath, Context: config.Context, ContextFile: contextFile, MaxActiveChildren: config.MaxActiveChildren, Identity: config.Runtime, SessionDirectory: *directory, Providers: registry, Credentials: resolver, LanguageTools: languageTools, DebugAdapters: config.DebugAdapters, Backends: config.Providers, Health: health, Catalogs: catalogs, Discovered: discovered, SubscriptionUsageFile: subscriptionUsagePath, OnSubscriptionUsage: subscriptionStore.Observe, SharedSubscription: subscriptionStore.Read}, config.Subagents, capabilityPolicy, *credentials, childDefaultCredentials, codexPath, subagentModelPath, modelVersionsPath)
		if err != nil {
			return err
		}
		if runtimeConfig.ClaudeSubagents, err = claudeSubagents(templates, *socket, subagentModelPath); err != nil {
			return err
		}
		if runtimeConfig.ChildPurposes != nil {
			runtimeConfig.ClaudeSubagents.PurposeCommand = runtimeConfig.ClaudeSubagents.Binary
		}
		roleModels := subagentModelScope{defaultFile: subagentModelPath, sessionDirectory: *directory}
		if subagentModelPath != "" {
			runtimeConfig.ClaudeSubagents.Roles = subagentRoles(runtimeConfig, roleModels, templates)
		} else if config.SubagentDefaults != nil && claudeagent.IsProvider(config.SubagentDefaults.Provider) {
			runtimeConfig.ClaudeSubagents.Roles = subagentRoles(runtimeConfig, roleModels, templates)
		}
		// Advertise children only while their configured connection is available.
		runtimeConfig.ClaudeSubagents.Available = func(ctx context.Context) bool {
			chosen, err := roleModels.read(ctx, "")
			if err != nil {
				return false
			}
			if chosen.Provider == "" && config.SubagentDefaults != nil {
				return providerAvailable(ctx, runtimeConfig, config.SubagentDefaults.Provider)
			}
			return subagentsAvailable(ctx, runtimeConfig, chosen)
		}
		if normalMode {
			runtimeConfig.ProviderProcess = true
			runtimeConfig.ToolFilter = func(id, name string) bool {
				if modeMaximum != nil {
					return capabilityPolicy.CheckTool(name) == nil
				}
				return true
			}
		}
		if modeMaximum != nil {
			runtimeConfig.ProviderProcess = true
			runtimeConfig.ToolFilter = func(_, name string) bool { return capabilityPolicy.CheckTool(name) == nil }
		}
		var rediscover func(context.Context) error
		if normalMode {
			rediscover = normalRediscovery(config, *codexFile, keyStore, runtimeConfig.Discovered, os.Getenv, output)
		}
		factory, identity, err := agentrunner.NewRuntimeFactory(runtimeConfig)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(identity, &runtimeConfig.Identity); err != nil {
			return err
		}
		catalogUI := modelUI{apiReads: apiReads, rediscover: rediscover, supported: config.providerStatuses, runtime: runtimeConfig, templates: templates, policy: policy, codexRead: codexRead, claudeAgent: claudeAgent, copilotAgent: copilotAgent, agyAgent: agyAgent, openCodeGo: openCodeGoModels, subagentModel: roleModels}
		if normalMode && (config.Launcher == nil || config.Launcher.DiscoverProviders == nil || *config.Launcher.DiscoverProviders) {
			catalogUI.connections = connections
		}
		if subagentModelPath != "" {
			build := factory
			factory = func(ctx context.Context, id session.ID) (host.Runtime, error) {
				runtime, err := build(ctx, id)
				if err == nil {
					// Seed new and pre-upgrade Sessions on open. Role commands
					// report a read error without preventing the main Session.
					_ = roleModels.seedPurposes(id)
					_, _ = roleModels.read(ctx, id)
				}
				return runtime, err
			}
		}
		if normalMode {
			build := factory
			factory = func(ctx context.Context, id session.ID) (host.Runtime, error) {
				runtime, err := build(ctx, id)
				if err == nil {
					runtime.LLM = availabilityAdapter{Adapter: runtime.LLM, runtime: runtimeConfig, id: config.Runtime.Provider.Provider, quota: &catalogUI}
				}
				return runtime, err
			}
		}
		if !builtinSubagents {
			identity, err = withSubagentIdentity(identity, templates)
			if err != nil {
				return err
			}
		}
		var failureLog sync.Mutex
		owner, err := host.New(ctx, host.Config{Directory: *directory, Build: factory, PermissionMaximum: modeMaximum, OnSubscriptionUsage: subscriptionStore.Observe, OnFailure: func(id session.ID, cause error) {
			failureLog.Lock()
			defer failureLog.Unlock()
			fmt.Fprintln(output, gateway.SafeReason(fmt.Sprintf("session %s: %v", id, cause)))
		}})
		if err != nil {
			return err
		}
		defer owner.Close()
		setHeapProfileSource(ctx, heapRoleHost, func(out *heapProfileSidecar) {
			snapshot := owner.MemorySnapshot()
			usage := subagent.UsageMemorySnapshot()
			out.Host = &heapHostStats{MemorySnapshot: snapshot, Gateway: gateway.FrameMemorySnapshot(), Usage: usage}
			out.LongestLockNS = max(snapshot.LongestLockNS, usage.LongestLockNS)
		})
		defer setHeapProfileSource(ctx, heapRoleHost, nil)
		fmt.Fprintln(output, "Local Host starting; attach clients may disconnect without stopping sessions.")
		workspace, err := filepath.Abs(config.Runtime.Workspace)
		if err != nil {
			return err
		}
		gatewayConfig := withViewer(gateway.Config{Host: owner, Policy: policy, Configuration: identity, Auth: auth, Workspace: workspace, ReplyPath: config.ReplyPath}, *directory, subscriptionStore.Read)
		binding := launcherHostBinding{Configuration: absolutePath(*path), Sessions: absolutePath(*directory), Credentials: absolutePath(*credentials), CodexFile: absolutePath(*codexFile), Normal: *normal, OpenCodeGoDisabled: !buildfeatures.OpenCodeGoEnabled}
		models := catalogUI
		models.binding, models.owner, models.next = &binding, owner, gatewayConfig.Extension
		gatewayConfig.Extension = models
		if args[0] == "exec" {
			return executeHeadless(ctx, *socket, gatewayConfig, session.ID(*sessionID), *promptFile, permission.Mode(*mode))
		}
		serving, stopServing := context.WithCancel(ctx)
		// A normal Host looks for the Copilot CLI beside its serving loop, so
		// starting never waits for that CLI's login and model list (U15, U21).
		// Stopping the Host cancels the search and then joins it, leaving
		// neither a goroutine nor a CLI behind.
		waitCopilot := func() {}
		if normalMode {
			if wait := discoverCopilotInBackground(serving, config, runtimeConfig.Discovered, os.Getenv, output); wait != nil {
				waitCopilot = wait
			}
		}
		defer func() { stopServing(); waitCopilot() }()
		gatewayConfig.Restart = func() {
			// Keep the socket ownership lock until the Session writers are
			// released. The replacement can then resume them immediately.
			_ = owner.Close()
			stopServing()
		}
		return gateway.ListenAndServe(serving, *socket, gatewayConfig)
	case "attach":
		id := flags.String("session", "", "session ID; optional with --mode create")
		mode := flags.String("mode", "attach", "attach, create, or resume")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *socket == "" || flags.NArg() != 0 {
			return errors.New("attach requires --socket")
		}
		client := gateway.NewClient(*socket)
		defer client.Close()
		profileTUIClient(ctx, client)
		var view host.View
		var err error
		switch *mode {
		case "attach":
			if *id == "" {
				return errors.New("attach requires --session")
			}
			view, err = client.Inspect(ctx, session.ID(*id), 0, 128)
		case "create", "resume":
			if *mode == "resume" && *id == "" {
				return errors.New("resume requires --session")
			}
			view, err = client.Open(ctx, host.Mode(*mode), session.ID(*id))
		default:
			return errors.New("mode must be attach, create or resume")
		}
		if err != nil {
			return err
		}
		return attachViewer(ctx, client, view.Session.Session.ID, "")
	case "child":
		return runChild(ctx, args[1:], output)
	default:
		return errors.New("unsupported command: expected serve or attach")
	}
}
