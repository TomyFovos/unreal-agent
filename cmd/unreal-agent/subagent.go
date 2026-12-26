package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/mutation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

// childTemplate is operator configuration. Model arguments contain only a
// template name and task, never process arguments, runtime JSON or capabilities.
type childTemplate struct {
	Runtime     agentrunner.RuntimeIdentity
	Permissions permission.Config
	// Baseline is what the child may do in Read Only and without approval in
	// Ask; Permissions is its ceiling (see subagent.Template).
	Baseline *permission.Config `json:",omitzero"`
	// Pinned starts the child with Runtime's own selection when the start
	// names none, instead of the parent's current one.
	Pinned bool `json:",omitzero"`
	// Workers are the templates this child may start itself.
	Workers map[string]childTemplate `json:",omitzero"`
}

func runtimeProviders(identity agentrunner.RuntimeIdentity) (*provider.Registry, error) {
	selected := identity.Provider
	models := []provider.Model{selected.Model}
	registry, err := provider.New(provider.Defaults(map[string][]provider.Model{selected.Provider: models})...)
	if err != nil {
		return nil, err
	}
	return registry.WithCompatibleProfiles(), nil
}

// withParentSubagents gives the Host's Sessions the templates. Children read
// the same credential sources as the Host; defaultCredentialDirectory is the
// launcher's store for OpenCode Go's key. subagentModelFile supplies initial
// role defaults for built-in templates.
func withParentSubagents(c agentrunner.RuntimeConfig, configured map[string]childTemplate, parentPolicy *permission.Policy, credentialDirectory, defaultCredentialDirectory, codexAuthFile, subagentModelFile string, modelVersionsFiles ...string) (agentrunner.RuntimeConfig, map[string]subagent.Template, error) {
	if len(configured) == 0 {
		return c, nil, nil
	}
	// Canonical templates stay unchanged; additional provider bindings live in
	// selected child configurations, so old children retain their exact identity.
	c.Identity.Provider, _ = c.Providers.Resolve(c.Identity.Provider)
	for id, p := range c.Backends {
		var e error
		p.Provider, e = c.Providers.Resolve(p.Provider)
		if e != nil {
			return c, nil, e
		}
		c.Backends[id] = p
	}
	templates := map[string]subagent.Template{}
	for name, source := range configured {
		workers := map[string]subagent.Template{}
		for worker, nested := range source.Workers {
			if len(nested.Workers) != 0 {
				return c, nil, fmt.Errorf("subagent template %q: workers cannot start children", name)
			}
			// Nested templates retain their recorded shape. Built-in workers
			// resolve saved role choices separately at each new start.
			nested.Pinned = false
			converted, err := childTemplateFor(c, worker, nested, parentPolicy)
			if err != nil {
				return c, nil, err
			}
			workers[worker] = converted
		}
		template, err := childTemplateFor(c, name, source, parentPolicy)
		if err != nil {
			return c, nil, err
		}
		if len(workers) > 0 {
			template.Subagents = workers
			if err = subagent.ValidateWorkers(workers); err != nil {
				return c, nil, fmt.Errorf("subagent template %q: %w", name, err)
			}
		}
		templates[name] = template
	}
	directory, err := filepath.Abs(c.SessionDirectory)
	if err != nil {
		return c, nil, err
	}
	binary, err := os.Executable()
	if err != nil {
		return c, nil, err
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return c, nil, err
	}
	arguments := []string{"child", "--stdio"}
	if c.ContextFile == nil {
		contextConfig, err := json.Marshal(c.Context)
		if err != nil {
			return c, nil, err
		}
		if string(contextConfig) != "{}" {
			arguments = append(arguments, "--context-config", string(contextConfig))
		}
	}
	if c.BuiltinSubagents {
		arguments = append(arguments, "--builtin-subagents")
		if subagentModelFile != "" {
			modelFile, err := filepath.Abs(subagentModelFile)
			if err != nil {
				return c, nil, err
			}
			arguments = append(arguments, "--subagent-model-file", modelFile)
		}
		for _, modelVersionsFile := range modelVersionsFiles {
			if modelVersionsFile != "" {
				versionsFile, err := filepath.Abs(modelVersionsFile)
				if err != nil {
					return c, nil, err
				}
				arguments = append(arguments, "--model-versions-file", versionsFile)
			}
		}
		// Pass the same registered, nonsecret connections to nested starts.
		backends := maps.Clone(c.Backends)
		if backends == nil {
			backends = map[string]agentrunner.ProviderRuntime{}
		}
		if c.Identity.Provider.Provider != loginProvider {
			backends[c.Identity.Provider.Provider] = agentrunner.ProviderRuntime{Provider: c.Identity.Provider, ReasoningEffort: c.Identity.ReasoningEffort, Claude: c.Identity.Claude, Copilot: c.Identity.Copilot}
		}
		for _, id := range c.Discovered.IDs() {
			if b, ok := c.Discovered.Lookup(id); ok {
				backends[id] = b.Runtime
			}
		}
		raw, err := json.Marshal(backends)
		if err != nil {
			return c, nil, err
		}
		arguments = append(arguments, "--subagent-backends", string(raw))
	}
	if c.SubscriptionUsageFile != "" {
		usageFile, err := filepath.Abs(c.SubscriptionUsageFile)
		if err != nil {
			return c, nil, err
		}
		arguments = append(arguments, "--subscription-usage-file", usageFile)
	}
	arguments = append(arguments, apiKeyArguments(c.CredentialSources)...)
	if credentialDirectory != "" {
		credentialDirectory, err = filepath.Abs(credentialDirectory)
		if err != nil {
			return c, nil, err
		}
		arguments = append(arguments, "--credential-directory", credentialDirectory)
	} else if defaultCredentialDirectory != "" {
		defaultCredentialDirectory, err = filepath.Abs(defaultCredentialDirectory)
		if err != nil {
			return c, nil, err
		}
		arguments = append(arguments, "--default-credential-directory", defaultCredentialDirectory)
	}
	if codexAuthFile != "" {
		arguments = append(arguments, "--codex-auth-file", codexAuthFile)
	}
	// An explicit nonempty, nonsecret environment prevents os/exec's nil-env
	// inheritance, including provider tokens, .env overlays and proxy credentials.
	models := subagentModelScope{defaultFile: subagentModelFile, sessionDirectory: directory}
	resolve := childRuntimeResolverForLayer(c, models, "main")
	if !c.BuiltinSubagents && len(c.Backends) == 0 && c.Discovered == nil {
		// Operator templates with a single Host connection previously ran
		// their configured runtime verbatim. Bind only explicit requests.
		configured := resolve
		resolve = func(ctx context.Context, owner *host.Session, name string, template subagent.Template, requested *subagent.RuntimeRequest) (subagent.Template, error) {
			if requested == nil {
				return boundWorkerRuntime(ctx, owner, name, template, nil)
			}
			original := template.Default
			if choice := sessionstore.SelectionFromConfiguration(template.Runtime); choice != nil {
				template.Default = &subagent.RuntimeRequest{Provider: choice.Provider, Model: choice.Model, Effort: choice.Effort}
			}
			template, err := configured(ctx, owner, name, template, requested)
			template.Default = original
			return template, err
		}
	}
	if c.BuiltinSubagents {
		c.ChildPurposes = models.childPurposes
	}
	execution := subagent.Config{Purposes: c.ChildPurposes, DescribeProviders: c.DescribeChildProviders, Directory: directory, MaxActiveChildren: c.MaxActiveChildren, Binary: binary, Arguments: arguments, ContextFile: c.ContextFile, Environment: childEnvironment(c), Templates: templates, ResolveRuntime: resolve, ValidateTemplate: childTemplateValidator(c)}
	c.ControlTools = true
	c.ResolveChildRuntime = resolve
	c.NewTools = withSubagentTools(c.NewTools, execution, c.Identity.DisallowedTools)
	return c, templates, nil
}

// childTemplateFor resolves one operator template for the parent's checks.
func childTemplateFor(c agentrunner.RuntimeConfig, name string, source childTemplate, parentPolicy *permission.Policy) (subagent.Template, error) {
	var template subagent.Template
	if strings.TrimSpace(name) == "" || len(name) > 128 {
		return template, errors.New("subagent: invalid template name")
	}
	if err := parentPolicy.CheckProcess(); err != nil {
		return template, err
	}
	if source.Runtime.LanguageServers != "" || source.Runtime.DebugAdapters != "" {
		return template, errors.New("subagent: external language/debug runtime is unsupported by bounded child policy")
	}
	registry, err := runtimeProviders(source.Runtime)
	if err != nil {
		return template, err
	}
	registry = registry.WithCompatibleModels(c.Providers.CompatibleModels())
	_, identity, err := agentrunner.NewRuntimeFactory(agentrunner.RuntimeConfig{Identity: source.Runtime, SessionDirectory: c.SessionDirectory, Providers: registry, Credentials: c.Credentials})
	if err != nil {
		return template, fmt.Errorf("subagent template %q: %w", name, err)
	}
	var resolved agentrunner.RuntimeIdentity
	if err = json.Unmarshal(identity, &resolved); err != nil {
		return template, err
	}
	if slices.Contains(resolved.DisallowedTools, "Finish") {
		return template, errors.New("subagent: Finish cannot be disabled in a child")
	}
	files, err := mutation.New(mutation.Config{Root: resolved.Workspace, Authorize: func(ctx context.Context, path string, write bool) error {
		return permission.FromContext(ctx).CheckPath(path, write)
	}})
	if err != nil {
		return template, err
	}
	template = subagent.Template{Workspace: resolved.Workspace, Runtime: identity, Policy: source.Permissions, Baseline: source.Baseline, MutationStateDirectory: files.StateDirectory()}
	if source.Pinned {
		// Preserve creation bytes for old pinned templates; the resolver
		// normalizes the effective effort when starting a child.
		template.Default = &subagent.RuntimeRequest{Provider: resolved.Provider.Provider, Model: resolved.Provider.Model.ID, Effort: resolved.ReasoningEffort}
	}
	for _, config := range []*permission.Config{&template.Policy, template.Baseline} {
		if config == nil {
			continue
		}
		policy, err := permission.New(*config)
		if err != nil {
			return template, err
		}
		policy.Close()
	}
	for _, capability := range template.Policy.Tools {
		if err = parentPolicy.CheckTool(capability); err != nil {
			return template, err
		}
	}
	for _, root := range template.Policy.ReadRoots {
		if err = parentPolicy.CheckPath(root, false); err != nil {
			return template, err
		}
	}
	for _, root := range template.Policy.WriteRoots {
		if err = parentPolicy.CheckPath(root, true); err != nil {
			return template, err
		}
	}
	for _, origin := range template.Policy.NetworkOrigins {
		u, e := url.Parse(origin)
		if e != nil {
			return template, e
		}
		if err = parentPolicy.CheckURL(u); err != nil {
			return template, err
		}
	}
	return template, nil
}

func withSubagentTools(base agentrunner.ToolFactory, configuration subagent.Config, disabled []string) agentrunner.ToolFactory {
	return agentrunner.WithSubagentTools(base, configuration, disabled)
}
func withSubagentIdentity(runtime jsontext.Value, templates map[string]subagent.Template) (jsontext.Value, error) {
	if len(templates) == 0 {
		return runtime, nil
	}
	return json.Marshal(struct {
		Version   int
		Runtime   jsontext.Value
		Subagents map[string]subagent.Template
	}{1, runtime, templates})
}
func runChild(ctx context.Context, args []string, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("unreal-agent child", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	stdio := flags.Bool("stdio", false, "serve one parent-bound child protocol connection")
	contextJSON := flags.String("context-config", "", "parent Host context configuration (internal)")
	builtin := flags.Bool("builtin-subagents", false, "validate role selections of built-in worker templates (internal)")
	modelFile := flags.String("subagent-model-file", "", "shared default for Session role selections (internal)")
	modelVersionsFile := flags.String("model-versions-file", "", "latest/all switch for older model versions (internal)")
	backendsJSON := flags.String("subagent-backends", "", "nonsecret registered connections for worker starts (internal)")
	directory := flags.String("credential-directory", "", "explicit managed credential store, never credential material")
	defaultDirectory := flags.String("default-credential-directory", "", "the launcher's store OpenCode Go's key is read from, when it exists; never created")
	codexFile := flags.String("codex-auth-file", "", "explicit existing private Codex auth file path, never credential material")
	subscriptionUsageFile := flags.String("subscription-usage-file", "", "shared latest live subscription usage file (internal)")
	var apiOptions launchOptions
	apiKeyFlags(flags, &apiOptions)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if !*stdio || flags.NArg() != 0 {
		return errors.New("child requires --stdio")
	}
	if *subscriptionUsageFile != "" && !filepath.IsAbs(*subscriptionUsageFile) {
		return errors.New("child subscription usage file must be absolute")
	}
	subscriptionStore := newSubscriptionUsageStore(*subscriptionUsageFile)
	defer subscriptionStore.Close()
	var contextConfig contextengine.Config
	if *contextJSON != "" {
		if err := json.Unmarshal([]byte(*contextJSON), &contextConfig, json.RejectUnknownMembers(true)); err != nil {
			return fmt.Errorf("decode child context configuration: %w", err)
		}
	}
	sources, err := apiOptions.apiKeySources()
	if err != nil {
		return err
	}
	resolver, err := childCredentials(*directory, *defaultDirectory, *codexFile)
	if err != nil {
		return err
	}
	var backends map[string]agentrunner.ProviderRuntime
	if *backendsJSON != "" {
		if err := json.Unmarshal([]byte(*backendsJSON), &backends, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
	}
	base := agentrunner.RuntimeConfig{ModelVersions: childModelVersionFilter(*modelVersionsFile), Context: contextConfig, Credentials: credential.WithSources(resolver, sources, os.Getenv), OnSubscriptionUsage: subscriptionStore.Observe, SharedSubscription: subscriptionStore.Read}
	return subagent.Serve(ctx, os.Stdin, os.Stdout, childFactory(base, *codexFile, *builtin, *modelFile, backends, sources, connectionDirectory(openCodeGoStore(*directory, *defaultDirectory))))
}

// childCredentials resolves a child's keys from the sources its Host passed.
func childCredentials(directory, defaultDirectory, codexFile string) (credential.Resolver, error) {
	var resolver credential.Resolver
	for _, path := range []string{directory, defaultDirectory} {
		if path != "" && !filepath.IsAbs(path) {
			return nil, errors.New("child credential directory must be absolute")
		}
	}
	if directory != "" {
		store, err := credential.OpenLocal(directory)
		if err != nil {
			return nil, err
		}
		resolver = credential.NewManager(store)
	} else if defaultDirectory != "" {
		resolver = withDefaultOpenCodeGoStore(nil, defaultDirectory)
	}
	if codexFile != "" {
		if !filepath.IsAbs(codexFile) {
			return nil, errors.New("child Codex auth file path must be absolute")
		}
		resolver = withExternalCodexCredentials(resolver, codexFile)
	}
	return resolver, nil
}

// childApprovalTimeout keeps a child's request open until its parent answers
// (U17); a parent that stops ends it instead.
const childApprovalTimeout = agentrunner.ChildApprovalTimeout

func childFactory(base agentrunner.RuntimeConfig, codexFile string, builtin bool, modelFile string, backends map[string]agentrunner.ProviderRuntime, sources map[string]credential.Source, models connectionDirectory) subagent.ChildFactory {
	if builtin {
		base.ResolveChildRuntime = boundWorkerRuntime
	}
	return agentrunner.NewChildFactory(base, func(c subagent.ChildConfig, runtime *agentrunner.RuntimeConfig) error {
		if builtin && backends != nil {
			runtime.BuiltinSubagents = true
			runtime.Backends = maps.Clone(backends)
			delete(runtime.Backends, runtime.Identity.Provider.Provider)
			var err error
			runtime.Providers, err = registeredProviders(runtime.Identity, runtime.Backends)
			if err != nil {
				return err
			}
		}
		runtime.Providers = runtime.Providers.WithCompatibleModels(models.additionalModels)
		runtime.Catalogs = map[string]func(context.Context) (modelcatalog.Catalog, error){}
		if codexFile != "" {
			read := codexCatalogReader(codexFile, isDockerSandboxCodex(runtime.Identity.Provider.Auth) || isDockerSandboxCodex(runtime.Backends["openai-codex"].Provider.Auth), os.Getenv)
			runtime.Catalogs["openai-codex"] = func(ctx context.Context) (modelcatalog.Catalog, error) { return read(ctx, false) }
		}
		if runtime.BuiltinSubagents {
			configureWorkerModels(runtime, modelFile, sources, c)
		}
		if claudeagent.IsProvider(runtime.Identity.Provider.Provider) || runtime.Identity.Provider.Provider == copilotagent.ProviderID {
			return configureClaudeChildCommands(runtime, c, modelFile)
		}
		return nil
	})
}

// Legacy and operator children can keep their bound templates.
func boundWorkerRuntime(_ context.Context, _ *host.Session, _ string, template subagent.Template, requested *subagent.RuntimeRequest) (subagent.Template, error) {
	if requested != nil {
		return template, &subagent.RuntimeError{Code: "selection_unsupported"}
	}
	choice := sessionstore.SelectionFromConfiguration(template.Runtime)
	if choice == nil {
		return template, &subagent.RuntimeError{Code: "invalid_template"}
	}
	if buildfeatures.Disabled(choice.Provider) {
		return template, disabledChildError()
	}
	return template, nil
}

type closeFunc func() error

func (f closeFunc) Close() error { return f() }

// childEnvironment gives a child the Host's environment, so its commands find
// the same tools (PATH, HOME, GOPATH ...) as the parent's (D1). Each provider
// route authenticates only with its explicitly selected reference; Codex token
// variables stay behind as the launcher's Host environment drops them.
func childEnvironment(agentrunner.RuntimeConfig) []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if key != "OPENAI_CODEX_ACCESS_TOKEN" && key != "OPENAI_CODEX_ACCOUNT_ID" {
			env = append(env, kv)
		}
	}
	return env
}
