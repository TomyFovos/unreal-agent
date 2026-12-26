package agentrunner

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/projectinstructions"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	subtool "github.com/unreallabsai/unreal-agent/harness/tool/subagent"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// ChildApprovalTimeout keeps requests pending until the parent answers (U17).
const ChildApprovalTimeout = 1000 * time.Hour

// WithSubagentTools binds the existing child manager to its owning Host Session.
func WithSubagentTools(base ToolFactory, configuration subagent.Config, disabled []string) ToolFactory {
	disabled = slices.Clone(disabled)
	if base == nil {
		base = func(ctx context.Context, c ToolConfig) (Tools, error) {
			return DefaultTools(ctx, c, disabled)
		}
	}
	return func(ctx context.Context, c ToolConfig) (Tools, error) {
		owner, ok := host.SessionFromContext(ctx)
		if !ok && !c.CatalogOnly {
			return Tools{}, errors.New("subagent: Host owner context required")
		}
		configured, err := base(ctx, c)
		if err != nil {
			return Tools{}, err
		}
		closeBase := configured.Close
		fail := func(err error) (Tools, error) {
			if closeBase != nil {
				err = errors.Join(err, closeBase())
			}
			return Tools{}, err
		}
		extensions, err := subtool.Extensions(c.SessionID, configuration.Templates, configuration.Child != nil)
		if err != nil {
			return fail(err)
		}
		subtool.BindRuntime(extensions, ctx, owner, configuration.ResolveRuntime, configuration.Purposes)
		if configuration.DescribeProviders != nil {
			subtool.BindProviderDiscovery(extensions)
		}
		for i := range extensions {
			name := extensions[i].Definition.Tool.Name
			if slices.Contains(disabled, name) || (name == "SubagentStart" && len(configuration.Templates) == 0) {
				extensions[i].Enabled = false
			}
		}
		configured.Registry, err = tool.WithExtensions(configured.Registry, extensions)
		if err != nil {
			return fail(err)
		}
		if c.CatalogOnly {
			return configured, nil // same schemas, no owner or child manager
		}
		execution := configuration
		execution.Owner = owner
		manager, err := subagent.NewManager(ctx, execution)
		if err != nil {
			return fail(err)
		}
		configured.RemoteJobs = append(configured.RemoteJobs, manager)
		configured.InterruptedInput = manager.InterruptedInput
		configured.RetainOperation = manager.RetainOperation
		configured.CompletedInput = manager.CompletedInput
		configured.AfterRestore = manager.RecoverUsageNotices
		configured.Close = func() error {
			var err error
			err = manager.Close()
			if closeBase != nil {
				err = errors.Join(err, closeBase())
			}
			return err
		}
		return configured, nil
	}
}

// NewChildFactory shares child ownership, recovery and shutdown with the TUI Host.
func NewChildFactory(base RuntimeConfig, configure func(subagent.ChildConfig, *RuntimeConfig) error) subagent.ChildFactory {
	return func(ctx context.Context, c subagent.ChildConfig, link subagent.ChildLink) (*host.Session, io.Closer, error) {
		var identity RuntimeIdentity
		if err := json.Unmarshal(c.Runtime, &identity, json.RejectUnknownMembers(true)); err != nil {
			return nil, nil, errors.New("child runtime configuration is invalid")
		}
		if err := buildfeatures.CheckProvider(identity.Provider.Provider); err != nil {
			return nil, nil, &subagent.RuntimeError{Code: buildfeatures.OpenCodeGoDisabledCode, Hint: buildfeatures.OpenCodeGoChildDisabledMessage}
		}
		if !filepath.IsAbs(identity.Workspace) || filepath.Clean(identity.Workspace) != filepath.Clean(c.Workspace) {
			return nil, nil, errors.New("child runtime workspace mismatch")
		}
		if slices.Contains(identity.DisallowedTools, "Finish") {
			return nil, nil, errors.New("child runtime disables Finish")
		}
		registry := base.Providers
		var err error
		if registry == nil {
			registry, err = provider.New(provider.Defaults(map[string][]provider.Model{identity.Provider.Provider: {identity.Provider.Model}})...)
			if err == nil && provider.IsCompatible(identity.Provider.Provider) {
				registry = registry.WithCompatibleProfiles()
			}
		}
		if err != nil {
			return nil, nil, err
		}
		runtime := base
		runtime.Identity, runtime.SessionDirectory, runtime.Providers = identity, c.SessionDirectory, registry
		runtime.ProviderProcess, runtime.TaskInput = c.ProviderProcess, c.InitialInput().ID
		runtime.ContextRole = c.Layer
		if runtime.ContextRole == "" {
			runtime.ContextRole = link.ContextRole
		}
		if link.ContextFile != nil {
			runtime.ContextFile, runtime.Context = link.ContextFile, link.ContextFile.Current()
		}
		if configure != nil {
			if err := configure(c, &runtime); err != nil {
				return nil, nil, err
			}
		}
		var tools ToolFactory
		if !c.TextOnly {
			execution := subagent.Config{Child: &c, SendParent: link.Send, TreeRoot: link.TreeRoot, MaxActiveChildren: link.MaxActiveChildren, ResolveRuntime: runtime.ResolveChildRuntime, Purposes: runtime.ChildPurposes, DescribeProviders: runtime.DescribeChildProviders, ValidateTemplate: runtime.ValidateChildTemplate}
			if len(c.Subagents) > 0 {
				// A lead starts its workers with this same child process command.
				binary, err := os.Executable()
				if err != nil {
					return nil, nil, err
				}
				execution.Directory, execution.Binary, execution.Arguments = c.SessionDirectory, binary, os.Args[1:]
				execution.ContextFile = runtime.ContextFile
				execution.Environment, execution.Templates = os.Environ(), c.Subagents
			}
			tools = WithSubagentTools(func(ctx context.Context, tools ToolConfig) (Tools, error) {
				tools.MutationStateDirectory = c.MutationStateDirectory
				return DefaultTools(ctx, tools, identity.DisallowedTools)
			}, execution, identity.DisallowedTools)
		}
		runtime.NewTools = tools
		factory, resolved, err := NewRuntimeFactory(runtime)
		if err != nil {
			return nil, nil, err
		}
		old := c.Runtime.Clone()
		if err = old.Canonicalize(); err != nil {
			return nil, nil, err
		}
		if err = resolved.Canonicalize(); err != nil {
			return nil, nil, err
		}
		if !bytes.Equal(old, resolved) {
			return nil, nil, errors.New("child runtime resolution differs from recorded configuration")
		}
		// A parent with permission modes makes this child follow its mode: the
		// template's Policy is the ceiling, its Baseline what Read Only and
		// Ask allow without approval. Otherwise Policy is fixed.
		hostConfig := host.Config{Directory: c.SessionDirectory, OnSubscriptionUsage: runtime.OnSubscriptionUsage, Build: func(ctx context.Context, id session.ID) (host.Runtime, error) {
			built, err := factory(ctx, id)
			if err == nil {
				owner, _ := host.SessionFromContext(ctx)
				built.BudgetInput = subagent.ChildBudgetInput(owner, c)
			}
			return built, err
		}}
		cliChild := claudeagent.IsProvider(identity.Provider.Provider) || identity.Provider.Provider == copilotagent.ProviderID
		baseline, maximum := c.Policy, (*permission.Policy)(nil)
		ceiling := c.Policy
		if link.Mode != "" {
			if c.Baseline != nil {
				baseline = *c.Baseline
			}
		}
		if cliChild {
			baseline, ceiling = WithCLIRecords(baseline), WithCLIRecords(ceiling)
		}
		if link.Mode != "" {
			if maximum, err = permission.New(ceiling); err != nil {
				return nil, nil, err
			}
			hostConfig.PermissionMaximum, hostConfig.ApprovalTimeout = maximum, ChildApprovalTimeout
		}
		policy, err := permission.New(baseline)
		if err != nil {
			if maximum != nil {
				maximum.Close()
			}
			return nil, nil, err
		}
		owner, err := host.New(ctx, hostConfig)
		if err != nil {
			policy.Close()
			if maximum != nil {
				maximum.Close()
			}
			return nil, nil, err
		}
		var commands io.Closer
		closeOwner := childCloseFunc(func() error {
			err := errors.Join(owner.Close(), policy.Close())
			if commands != nil {
				err = errors.Join(err, commands.Close())
			}
			if maximum != nil {
				err = errors.Join(err, maximum.Close())
			}
			return err
		})
		if runtime.ServeChildCommands != nil {
			commands, err = runtime.ServeChildCommands(ctx, owner)
			if err != nil {
				closeOwner.Close()
				return nil, nil, err
			}
		}
		configuration, err := json.Marshal(c)
		if err != nil {
			closeOwner.Close()
			return nil, nil, err
		}
		snapshot := projectinstructions.None()
		if c.ProjectInstructions != nil {
			snapshot = *c.ProjectInstructions
		}
		current, err := owner.Open(ctx, host.Options{TextOnlyChild: c.TextOnly, ChildReportFromReply: cliChild, ProjectInstructions: &snapshot, Workspace: c.Workspace, ID: c.ChildID, Lifecycle: "child", Policy: policy, Configuration: configuration, Initial: link.InitialInputs(c), Heartbeat: 0, PermissionMode: link.Mode})
		if err != nil {
			closeOwner.Close()
			return nil, nil, err
		}
		return current, closeOwner, nil
	}
}

// WithCLIRecords permits receipts for tool calls the Claude Code, Copilot CLI,
// and Antigravity CLI routes already handled through their own permission hooks.
// None of these record tools are offered to a model, so this grants no execution.
func WithCLIRecords(c permission.Config) permission.Config {
	c.Tools = slices.Clone(c.Tools)
	for _, name := range []string{tool.ClaudeCodeName, tool.CopilotCLIName, tool.AntigravityCLIName} {
		if !slices.Contains(c.Tools, name) {
			c.Tools = append(c.Tools, name)
		}
	}
	return c
}

type childCloseFunc func() error

func (f childCloseFunc) Close() error { return f() }
