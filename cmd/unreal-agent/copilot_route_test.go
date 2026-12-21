//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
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
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/profile"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/internal/testcopilot"
)

// copilotOnPath writes an executable named copilot into a fresh directory.
func copilotOnPath(t *testing.T) (dir, binary string) {
	t.Helper()
	dir = t.TempDir()
	binary = filepath.Join(dir, "copilot")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, binary
}

// The CLI is found in a configured path, then on PATH, then in the launcher's
// location under $HOME; without one the route says how to install it (U21).
func TestCopilotBinaryDiscoveryOrder(t *testing.T) {
	t.Parallel()
	_, configured := copilotOnPath(t)
	pathDir, pathBinary := copilotOnPath(t)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(home, ".local", "bin", "copilot")
	if err := os.WriteFile(local, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	getenv := func(key string) string {
		switch key {
		case "PATH":
			return pathDir
		case "HOME":
			return home
		}
		return ""
	}
	configuredConfig := serveConfiguration{Runtime: agentrunner.RuntimeIdentity{Provider: provider.Selection{Provider: copilotagent.ProviderID}, Copilot: &copilotagent.Config{Binary: configured}}}
	if got, err := copilotBinary(configuredConfig, getenv); err != nil || got != configured {
		t.Fatalf("configured path = %q, %v", got, err)
	}
	if got, err := copilotBinary(serveConfiguration{}, getenv); err != nil || got != pathBinary {
		t.Fatalf("PATH = %q, %v", got, err)
	}
	if got, err := copilotBinary(serveConfiguration{}, func(key string) string {
		if key == "HOME" {
			return home
		}
		return ""
	}); err != nil || got != local {
		t.Fatalf("$HOME/.local/bin = %q, %v", got, err)
	}
	_, err := copilotBinary(serveConfiguration{}, func(string) string { return "" })
	var failure *copilotagent.Error
	if !errors.As(err, &failure) || failure.Code != "cli_missing" || !strings.Contains(failure.Message, "copilot login") {
		t.Fatalf("missing CLI = %v", err)
	}
	if reason := providerFailureReason(err, false); reason != modelcatalog.CLIMissing {
		t.Fatalf("status reason = %q", reason)
	}
}

// Discovery registers the route on the CLI's own login and passes the CLI's
// reasons through: no login says how to sign in, another protocol says to
// update.
func TestCopilotDiscoveryNeedsSignInAndProtocol4(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	// The configured path is found first, so the machine's own copilot CLI is
	// never started.
	configured := serveConfiguration{Providers: map[string]agentrunner.ProviderRuntime{copilotagent.ProviderID: {Copilot: &copilotagent.Config{Binary: f.Binary}}}}
	runtime, err := discoverCopilotAgent(t.Context(), configured, os.Getenv)
	if err != nil || runtime.Provider.Provider != copilotagent.ProviderID {
		t.Fatalf("signed-in discovery = %+v, %v", runtime, err)
	}
	if runtime.Provider.Auth.Method != credential.OAuth || runtime.Copilot == nil || runtime.Copilot.Binary != f.Binary {
		t.Fatalf("discovery = %+v", runtime)
	}
	if runtime.Provider.Model.ID != "fake-copilot-1" {
		t.Fatalf("initial model = %q", runtime.Provider.Model.ID)
	}
	catalog, err := (&copilotCatalog{binary: f.Binary}).read(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"auto", "fake-tier", "fake-copilot-off", "fake-copilot-utility"} {
		if slices.ContainsFunc(catalog.Models, func(m modelcatalog.Model) bool { return m.ID == unwanted }) {
			t.Fatalf("catalog offers %q", unwanted)
		}
	}
	f.Set(t, testcopilot.Config{SignedOut: true})
	_, err = discoverCopilotAgent(t.Context(), configured, os.Getenv)
	var failure *copilotagent.Error
	if !errors.As(err, &failure) || failure.Code != "external_reauth_required" || !strings.Contains(failure.Message, "copilot login") {
		t.Fatalf("signed-out discovery = %v", err)
	}
	f.Set(t, testcopilot.Config{Protocol: 3})
	_, err = discoverCopilotAgent(t.Context(), configured, os.Getenv)
	if !errors.As(err, &failure) || failure.Code != "protocol_mismatch" || !strings.Contains(failure.Message, "copilot update") {
		t.Fatalf("old protocol = %v", err)
	}
}

// copilotRouteConfiguration runs the Copilot CLI route against the synthetic
// CLI, with human-controlled permission modes as in normal use.
func copilotRouteConfiguration(t *testing.T, f *testcopilot.Fixture) serveConfiguration {
	t.Helper()
	workspace := t.TempDir()
	selection := provider.Selection{Version: 1, Provider: copilotagent.ProviderID, Model: provider.Model{ID: "fake-copilot-1"}, Auth: credential.Reference{Provider: copilotagent.ProviderID, Method: credential.OAuth, ID: "external-copilot-cli"}, MaxAttempts: 2, Source: "synthetic Copilot CLI"}
	return serveConfiguration{
		Runtime: agentrunner.RuntimeIdentity{Version: 1, Provider: selection, Copilot: &copilotagent.Config{Binary: f.Binary}, Profile: profile.Default(), Workspace: workspace,
			SystemPrompt: "Work in this workspace.", ReasoningEffort: "high"},
		Permissions:     permission.Config{Tools: []string{"read", "grep", "glob"}, ReadRoots: []string{workspace}},
		PermissionModes: &permission.ModesConfig{Enabled: true, Maximum: &permission.Config{Tools: tool.StaticNames(), FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted}},
	}
}

// The Host assembles the Copilot route with the recorded results, the
// copilot_cli translator and the record tool, so a turn reaches neither
// results_required nor tool_rendezvous_required.
func TestCopilotRouteIsRegisteredAndComposed(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	cfg := copilotRouteConfiguration(t, f)
	registry, err := registeredProviders(cfg.Runtime, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Resolve(cfg.Runtime.Provider); err != nil {
		t.Fatalf("github-copilot is not registered: %v", err)
	}
	if !registry.SupportsRuntimeTools(provider.BuildConfig{Selection: cfg.Runtime.Provider, CopilotAgent: *cfg.Runtime.Copilot}) {
		t.Fatal("the route is not tool-capable with its CLI")
	}
	runtimeConfig := agentrunner.RuntimeConfig{Identity: cfg.Runtime, Providers: registry, SessionDirectory: t.TempDir(), Backends: map[string]agentrunner.ProviderRuntime{}}
	factory, _, err := agentrunner.NewRuntimeFactory(runtimeConfig)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := factory(t.Context(), "composed")
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
}

// A Copilot turn runs through the Host: the CLI's own tool call becomes a
// copilot_cli receipt, and the turn's text reaches the Session.
func TestCopilotRouteRunsATurnAndRecordsTheCLITool(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	f.Set(t, testcopilot.Config{Final: "Copilot route completed", Steps: []testcopilot.Step{
		{Tool: "bash", Input: []byte(`{"command":"printf routed"}`), Result: "routed"},
	}})
	cfg := copilotRouteConfiguration(t, f)
	c, _, _ := startInteractiveHost(t, cfg, "--normal-runtime")
	v, err := c.Open(t.Context(), host.Create, "copilot-route")
	if err != nil {
		t.Fatal(err)
	}
	control, err := c.WatchPermissions(t.Context(), "copilot-route", v.Generation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(control.Cancel)
	setGatewayHumanMode(t, control, permission.FullAccess)
	submitInteractive(t, c, v, "task", "Run one command.")
	end := inspectInteractive(t, c, "copilot-route", func(v host.View) bool {
		return hasFinalText(v, "Copilot route completed") && v.Progress == nil
	})
	status := copilotRecordStatus(t, end)
	if status.Error != "" || len(status.WaitingFor) == 0 {
		t.Fatalf("the Copilot CLI call had no receipt: %+v", status)
	}
	if !slices.ContainsFunc(end.Operations, func(op operation.Operation) bool {
		return op.ToolName == tool.CopilotCLIName && op.Status == operation.StatusCompleted
	}) {
		t.Fatalf("no completed copilot_cli Operation: %+v", end.Operations)
	}
	if len(end.Permissions.Pending) != 0 {
		t.Fatal("the turn left a permission request for the human")
	}
	calls := f.Calls(t)
	if len(calls) == 0 {
		t.Fatal("the Copilot CLI never ran")
	}
	last := calls[len(calls)-1]
	if !slices.Contains(last.Arguments, "--headless") || !slices.Contains(last.Arguments, "--stdio") {
		t.Fatalf("launch arguments = %v", last.Arguments)
	}
	if last.Directory != cfg.Runtime.Workspace {
		t.Fatalf("working directory = %q", last.Directory)
	}
}

// copilotRecordStatus is the recorded status of the Session's one copilot_cli
// call.
func copilotRecordStatus(t *testing.T, v host.View) tool.CallStatus {
	t.Helper()
	calls := map[string]bool{}
	var status tool.CallStatus
	for _, item := range v.History.Items {
		switch data := item.Data.(type) {
		case sessionstore.ModelResponse:
			for _, output := range data.Response.Output {
				if call, ok := output.Data.(llm.ToolCall); ok && call.Name == tool.CopilotCLIName {
					calls[call.CallID] = true
				}
			}
		case sessionstore.ToolCallStatus:
			if calls[data.CallID] {
				status = data.Status
			}
		}
	}
	if len(calls) != 1 {
		t.Fatalf("expected one recorded copilot_cli call, got %d", len(calls))
	}
	return status
}

// A child Session runs the Copilot route the same way: the Host assembles its
// own client, the CLI's tool call is a copilot_cli receipt, and its reply is
// the child's report (U21, U34).
func TestCopilotChildSessionRunsItsTurn(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	f.Set(t, testcopilot.Config{Final: "Copilot child report", Steps: []testcopilot.Step{
		{Tool: "bash", Input: []byte(`{"command":"printf child"}`), Result: "child"},
	}})
	cfg := copilotRouteConfiguration(t, f)
	registry, err := registeredProviders(cfg.Runtime, nil)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	base := agentrunner.RuntimeConfig{Identity: cfg.Runtime, Providers: registry, SessionDirectory: directory, Backends: map[string]agentrunner.ProviderRuntime{},
		Credentials: credential.ResolverFunc(func(context.Context, credential.Reference) (credential.Material, error) {
			return credential.Material{}, nil
		}),
		Catalogs: map[string]func(context.Context) (modelcatalog.Catalog, error){}}
	raw, err := json.Marshal(cfg.Runtime)
	if err != nil {
		t.Fatal(err)
	}
	policy := permission.Config{Tools: tool.StaticNames(), FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted}
	factory := agentrunner.NewChildFactory(base, nil)
	childConfig := subagent.ChildConfig{
		Version: 1, ParentID: "parent", ChildID: "parent-child", OperationID: "start-op",
		SessionDirectory: directory, Workspace: cfg.Runtime.Workspace, Runtime: raw, Policy: policy,
		ReadyID: "ready:start-op", Task: "Run one command.",
	}
	child, closeChild, err := factory(t.Context(), childConfig, subagent.ChildLink{})
	if err != nil {
		t.Fatal(err)
	}
	end := awaitChildFinish(t, child)
	if !slices.ContainsFunc(end.Operations, func(op operation.Operation) bool {
		return op.ToolName == tool.CopilotCLIName && op.Status == operation.StatusCompleted
	}) {
		t.Fatalf("no completed copilot_cli receipt in the child: %+v", end.Operations)
	}
	finish := child.Finish()
	if finish == nil || finish.Result.Status != "completed" || !strings.Contains(finish.Result.Summary, "Copilot child report") {
		t.Fatalf("child report = %+v", finish)
	}
	if len(end.Permissions.Pending) != 0 {
		t.Fatal("the child's turn left a permission request")
	}
	if err := closeChild.Close(); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(inbox.PeerMessage{Version: 1, Sender: "parent", Target: "parent-child", Handle: "start-op", Kind: "message", Rework: 1, Text: "Review again"})
	f.Set(t, testcopilot.Config{Final: "Reviewed again"})
	next, closer, err := factory(t.Context(), childConfig, subagent.ChildLink{Continuation: &inbox.Input{Kind: inbox.InputPeer, ID: "continue:1", Payload: data}})
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	awaitChildFinish(t, next)
	openings := f.Openings(t)
	if got := next.Finish(); got == nil || got.Rework != 1 || !strings.Contains(got.Result.Summary, "Reviewed again") || len(openings) != 2 || openings[1].Method != "session.resume" || openings[0].SessionID == "" || openings[1].SessionID != openings[0].SessionID {
		t.Fatalf("Copilot continuation: %+v %+v", got, openings)
	}

}

// awaitChildFinish waits until the child Session has stopped with no work
// left, and returns its view.
func awaitChildFinish(t *testing.T, child *host.Session) host.View {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		v, err := child.Inspect(0, 256)
		if err != nil {
			t.Fatal(err)
		}
		if child.Finish() != nil && !v.Running && v.Progress == nil {
			return v
		}
		if v.Failure != "" {
			t.Fatal(v.Failure)
		}
		if time.Now().After(deadline) {
			t.Fatal("the Copilot child Session did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Starting a Session runs no Copilot CLI, even when a signed-in one is first on
// PATH, and the Copilot route is neither registered nor an initial provider:
// only the user's explicit choice starts it (U2, U8, U15).
func TestCopilotIsNotAnInitialProvider(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	home := t.TempDir()
	getenv := func(key string) string {
		switch key {
		case "PATH":
			return f.Directory
		case "HOME":
			return home
		}
		return ""
	}
	o, err := parseLaunchOptions([]string{"--bootstrap-claude-binary", filepath.Join(home, "no-claude"), "--bootstrap-codex-disabled"}, io.Discard, getenv)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := bootstrapRuntime(t.Context(), o, chooseInitialProvider(io.Discard), getenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.Provider.Provider != loginProvider {
		t.Fatalf("initial provider = %q, want the login placeholder", cfg.Runtime.Provider.Provider)
	}
	if _, ok := cfg.Providers[copilotagent.ProviderID]; ok {
		t.Fatal("starting registered the Copilot route")
	}
	if slices.ContainsFunc(cfg.providerStatuses, func(p modelcatalog.Provider) bool { return p.ID == copilotagent.ProviderID }) {
		t.Fatal("starting reported a Copilot status")
	}
	if calls := f.Calls(t); len(calls) != 0 {
		t.Fatalf("starting ran the Copilot CLI %d times: %+v", len(calls), calls[0])
	}
}

// After the Host starts, the Copilot route appears on its own: the background
// search registers it with the CLI's models.list, /model lists it, its catalog
// is readable and its model binds to a Session (U2, U15, U21).
func TestCopilotIsDiscoveredBesideTheServingHost(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	// Isolate PATH from host-installed CLIs (such as agy) while keeping
	// standard shell tools available for test stubs.
	t.Setenv("PATH", f.Directory+string(os.PathListSeparator)+"/usr/bin:/bin")
	quiet := t.TempDir()
	o, err := parseLaunchOptions([]string{"--bootstrap-claude-binary", filepath.Join(quiet, "no-claude"), "--bootstrap-codex-disabled"}, io.Discard, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := bootstrapRuntime(t.Context(), o, chooseInitialProvider(io.Discard), func(key string) string {
		if key == "HOME" {
			return quiet
		}
		return os.Getenv(key)
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.Provider.Provider != loginProvider {
		t.Fatalf("initial provider = %q, want the login placeholder", cfg.Runtime.Provider.Provider)
	}
	client, _, _ := startInteractiveHost(t, cfg, "--normal-runtime")
	view, err := client.Open(t.Context(), host.Create, "copilot-beside")
	if err != nil {
		t.Fatal(err)
	}
	waitInteractive(t, func() bool {
		providers, e := modelExchange(t.Context(), client.Extension, modelRequest{Action: "model.providers", ID: view.Session.Session.ID})
		if e != nil {
			return false
		}
		return slices.ContainsFunc(providers.Providers, func(p modelcatalog.Provider) bool {
			return p.ID == copilotagent.ProviderID && p.Availability == "available" && p.Tools
		})
	})
	catalog, err := modelExchange(t.Context(), client.Extension, modelRequest{Action: "model.catalog", ID: view.Session.Session.ID, Provider: copilotagent.ProviderID})
	if err != nil || catalog.Catalog == nil || !catalog.Catalog.Available {
		t.Fatal("the Copilot route's catalog is unreadable after its background search", err)
	}
	model, err := initialCatalogModel(*catalog.Catalog, "")
	if err != nil || model.ID != "fake-copilot-1" {
		t.Fatalf("the Copilot route's first model = %+v, %v", model, err)
	}
	if _, err = modelExchange(t.Context(), client.Extension, modelRequest{Action: "model.select", ID: view.Session.Session.ID, Generation: view.Generation,
		Selection: sessionstore.RuntimeSelection{Version: 1, Provider: copilotagent.ProviderID, Model: model.ID, Effort: model.DefaultEffort, RequestID: "select-copilot"}}); err != nil {
		t.Fatal("the discovered Copilot route could not be selected", err)
	}
	// The Host applies a pending choice at the next input boundary, so the
	// recorded runtime selection is what proves the route is selectable.
	inspectInteractive(t, client, "copilot-beside", func(v host.View) bool {
		return slices.ContainsFunc(v.History.Items, func(item host.HistoryItem) bool {
			r, ok := item.Data.(sessionstore.HostRecord)
			return ok && r.Kind == sessionstore.HostRuntimeSelection && r.Selection != nil &&
				r.Selection.Provider == copilotagent.ProviderID && r.Selection.Model == model.ID
		})
	})
	if calls := f.Calls(t); len(calls) == 0 {
		t.Fatal("the background search did not read the CLI's login and models")
	}
}

// A Copilot CLI that is not signed in is not registered by the background
// search; the route appears only after the user's /model refresh finds it
// signed in (U8, U21).
func TestCopilotBackgroundSearchRequiresSignIn(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	f.Set(t, testcopilot.Config{SignedOut: true})
	// Isolate PATH from host-installed CLIs (such as agy) while keeping
	// standard shell tools available for test stubs.
	t.Setenv("PATH", f.Directory+string(os.PathListSeparator)+"/usr/bin:/bin")
	live := &agentrunner.DiscoveredBackends{}
	var diagnostics credentialOutput
	if wait := discoverCopilotInBackground(t.Context(), serveConfiguration{}, live, os.Getenv, &diagnostics); wait != nil {
		wait()
	}
	if _, ok := live.Lookup(copilotagent.ProviderID); ok {
		t.Fatal("a signed-out CLI was registered")
	}
	if !strings.Contains(diagnostics.String(), copilotagent.ProviderID) || !strings.Contains(diagnostics.String(), "copilot login") {
		t.Fatalf("the background search left no diagnostic: %q", diagnostics.String())
	}
	f.Set(t, testcopilot.Config{})
	wait := discoverCopilotInBackground(t.Context(), serveConfiguration{}, live, os.Getenv, io.Discard)
	if wait == nil {
		t.Fatal("the background search was not started")
	}
	wait()
	registered, ok := live.Lookup(copilotagent.ProviderID)
	if !ok {
		t.Fatal("the background search did not register the signed-in CLI")
	}
	if registered.Runtime.Provider.Provider != copilotagent.ProviderID || registered.Catalog == nil || registered.Check == nil {
		t.Fatalf("the background registration = %+v", registered)
	}
	catalog, err := registered.Catalog(t.Context(), true)
	if err != nil || !catalog.Available || len(catalog.Models) == 0 {
		t.Fatalf("the registered catalog = %+v, %v", catalog, err)
	}
	// A recorded route is used as recorded: nothing is looked for again.
	if again := discoverCopilotInBackground(t.Context(), serveConfiguration{Providers: map[string]agentrunner.ProviderRuntime{
		copilotagent.ProviderID: registered.Runtime,
	}}, live, os.Getenv, io.Discard); again != nil {
		again()
		t.Fatal("a recorded Copilot route was looked for again")
	}
}

// The background registration serves what /model's refresh registration serves
// (U21): the child start reads the model from the discovered catalog, and the
// runtime it binds needs no other source for the CLI.
func TestCopilotBackgroundRegistrationServesChildStarts(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	// Isolate PATH from host-installed CLIs (such as agy) while keeping
	// standard shell tools available for test stubs.
	t.Setenv("PATH", f.Directory+string(os.PathListSeparator)+"/usr/bin:/bin")
	live := &agentrunner.DiscoveredBackends{}
	wait := discoverCopilotInBackground(t.Context(), serveConfiguration{}, live, os.Getenv, io.Discard)
	if wait == nil {
		t.Fatal("the background search was not started")
	}
	wait()
	runtime := agentrunner.RuntimeConfig{Discovered: live, SessionDirectory: t.TempDir()}
	backend, err := runtime.ProviderRuntime(copilotagent.ProviderID)
	if err != nil || backend.Copilot == nil || backend.Copilot.Binary != f.Binary {
		t.Fatalf("the child start's backend = %+v, %v", backend, err)
	}
	id, model, err := childProviderForModel(t.Context(), runtime, "fake-copilot-1")
	if err != nil || id != copilotagent.ProviderID || model.ID != "fake-copilot-1" {
		t.Fatalf("the child start's model lookup = %q %+v, %v", id, model, err)
	}
	if err = runtime.CheckProvider(t.Context(), copilotagent.ProviderID); err != nil {
		t.Fatalf("the child start's health check = %v", err)
	}
}

// Stopping the Host leaves no Copilot CLI process behind: the search runs on the
// Host's context and a cancelled search closes the CLI it started (U15, U21).
func TestCopilotBackgroundSearchStopsWithTheHost(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	// Isolate PATH from host-installed CLIs (such as agy) while keeping
	// standard shell tools available for test stubs.
	t.Setenv("PATH", f.Directory+string(os.PathListSeparator)+"/usr/bin:/bin")
	// A CLI that is slow to answer keeps the search inside the CLI's own
	// start, so stopping the Host has to close it rather than wait for it.
	f.Set(t, testcopilot.Config{DelayMS: 300})
	ctx, cancel := context.WithCancel(t.Context())
	live := &agentrunner.DiscoveredBackends{}
	wait := discoverCopilotInBackground(ctx, serveConfiguration{}, live, os.Getenv, io.Discard)
	if wait == nil {
		t.Fatal("the background search was not started")
	}
	waitInteractive(t, func() bool { return len(f.Calls(t)) > 0 })
	cancel()
	done := make(chan struct{})
	go func() { wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the background search outlived the Host")
	}
	if _, ok := live.Lookup(copilotagent.ProviderID); ok {
		t.Fatal("a cancelled search registered a route")
	}
}

// A Copilot CLI that is not installed, a CLI that is not signed in and a CLI
// whose protocol Unreal does not speak each map to the closed reason /model
// and `unreal-agent providers` show for every other connection, and their
// hints name the fix (U21). A misconfigured route never becomes another one.
func TestCopilotRouteSaysWhyItIsUnavailable(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	configured := serveConfiguration{Providers: map[string]agentrunner.ProviderRuntime{copilotagent.ProviderID: {Copilot: &copilotagent.Config{Binary: f.Binary}}}}
	for _, tc := range []struct {
		name   string
		config testcopilot.Config
		reason modelcatalog.AvailabilityReason
		hint   []string
	}{
		{name: "missing-cli", reason: modelcatalog.CLIMissing,
			hint: []string{"GitHub Copilot CLI をインストール", "copilot を起動して /login"}},
		{name: "signed-out", config: testcopilot.Config{SignedOut: true}, reason: modelcatalog.AuthRequired,
			hint: []string{"copilot を起動して /login でログインしてください"}},
		{name: "old-protocol", config: testcopilot.Config{Protocol: 3}, reason: modelcatalog.CLIMissing,
			hint: []string{"copilot update"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.Set(t, tc.config)
			cfg := configured
			if tc.name == "missing-cli" {
				cfg = serveConfiguration{}
			}
			getenv := func(key string) string {
				switch key {
				case "PATH":
					if tc.name == "missing-cli" {
						return t.TempDir()
					}
					return f.Directory
				case "HOME":
					return t.TempDir()
				}
				return ""
			}
			if _, err := discoverCopilotAgent(t.Context(), cfg, getenv); err == nil {
				t.Fatal("an unusable CLI was registered")
			} else if reason := providerFailureReason(err, false); reason != tc.reason {
				t.Fatalf("the closed route's reason = %q, want %q", reason, tc.reason)
			}
			hint := tc.reason.ProviderHint(copilotagent.ProviderID)
			for _, want := range tc.hint {
				if !strings.Contains(hint, want) {
					t.Fatalf("the route's hint %q lacks %q", hint, want)
				}
			}
		})
	}
	// The reason never turns into another connection: a child start on the
	// closed route fails instead of binding Codex or Claude.
	live := &agentrunner.DiscoveredBackends{}
	ui := modelUI{runtime: agentrunner.RuntimeConfig{Discovered: live}}
	var reply modelReply
	if _, ok := ui.validateSubagentChoice(t.Context(), subagentModelChoice{Provider: copilotagent.ProviderID, Model: "fake-copilot-1"}, &reply); ok {
		t.Fatal("a child start bound an unregistered route")
	}
	if reply.Error != "provider_unavailable" {
		t.Fatalf("the refusal = %+v", reply)
	}
}

// Exercise actual Host decisions over the protocol fixture. An interrupted
// prompt must leave no permission behind or complete as an accepted tool.
func TestCopilotRouteAsksForShellAndResumes(t *testing.T) {
	f := testcopilot.New(t)
	t.Setenv("UNREAL_TESTCOPILOT_DIR", f.Directory)
	c, _, _ := startInteractiveHost(t, copilotRouteConfiguration(t, f), "--normal-runtime")
	for _, action := range []string{"allow", "deny", "interrupt"} {
		t.Run(action, func(t *testing.T) {
			id := session.ID("copilot-ask-" + action)
			v, err := c.Open(t.Context(), host.Create, id)
			if err != nil {
				t.Fatal(err)
			}
			control, err := c.WatchPermissions(t.Context(), id, v.Generation)
			if err != nil {
				t.Fatal(err)
			}
			defer control.Cancel()
			setGatewayHumanMode(t, control, permission.Ask)
			before := len(f.Openings(t))
			if action == "interrupt" {
				// Establish a conversation whose binding the next two processes must reuse.
				f.Set(t, testcopilot.Config{Final: "Ready for instructions"})
				submitInteractive(t, c, v, "start", "Start the conversation.")
				inspectInteractive(t, c, id, func(v host.View) bool {
					return hasFinalText(v, "Ready for instructions") && v.Progress == nil
				})
			}

			f.Set(t, testcopilot.Config{Final: "Shell decision received", Steps: []testcopilot.Step{
				{Tool: "bash", Input: []byte(`{"command":"printf hello > greeting.txt"}`), Result: "written"},
			}, QuotaSnapshots: []byte(`{"chat":{"remainingPercentage":99},"premium_interactions":{"remainingPercentage":37,"resetDate":"2027-01-01T00:00:00Z"}}`)})
			submitInteractive(t, c, v, "write", "Write the greeting.")
			pending := inspectInteractive(t, c, id, func(v host.View) bool { return len(v.Permissions.Pending) == 1 })
			request := pending.Permissions.Pending[0]
			if request.Tool != tool.BashName || !strings.Contains(request.Scope, "greeting.txt") || len(pending.Operations) != 0 {
				t.Fatalf("pending request = %+v, operations = %v", request, pending.Operations)
			}
			if action == "interrupt" {
				f.Set(t, testcopilot.Config{Final: "Resumed after interruption"})
				input := inbox.Input{ID: "interrupt", Kind: inbox.InputControl, Payload: []byte(`{"Mode":"interrupt"}`)}
				if _, err := c.Submit(t.Context(), id, v.Generation, input); err != nil {
					t.Fatal(err)
				}
				inspectInteractive(t, c, id, func(v host.View) bool {
					return len(v.Permissions.Pending) == 0 && v.Progress == nil
				})
				submitInteractive(t, c, v, "resume", "Resume without writing.")
				end := inspectInteractive(t, c, id, func(v host.View) bool {
					return hasFinalText(v, "Resumed after interruption") && v.Progress == nil
				})
				if hasFinalText(end, "Shell decision received") || len(end.Operations) != 0 || len(end.Permissions.Pending) != 0 {
					t.Fatal("interrupted tool completed or left a pending permission")
				}
				opens := f.Openings(t)[before:]
				if len(opens) != 3 || opens[0].Method != "session.create" || opens[1].Method != "session.resume" || opens[2].Method != "session.resume" ||
					opens[0].SessionID == "" || opens[0].SessionID != opens[1].SessionID || opens[1].SessionID != opens[2].SessionID {
					t.Fatalf("conversation openings = %+v", opens)
				}
				return
			}
			allow := action == "allow"
			if _, err := control.Request(t.Context(), permission.ControlRequest{Action: "decide", Expected: pending.Permissions.Revision, Operation: request.ID, Allow: allow}); err != nil {
				t.Fatal(err)
			}
			end := inspectInteractive(t, c, id, func(v host.View) bool {
				return hasFinalText(v, "Shell decision received") && v.Progress == nil
			})
			status := copilotRecordStatus(t, end)
			if len(end.Permissions.Pending) != 0 {
				t.Fatal("pending approval after decision")
			}
			if allow {
				if status.Error != "" || len(status.WaitingFor) != 1 || len(end.Operations) != 1 || end.Operations[0].ID != status.WaitingFor[0] || end.Operations[0].Status != operation.StatusCompleted {
					t.Fatalf("approved receipt = %+v, operations = %+v", status, end.Operations)
				}
			} else if status.Error != "rejected" || len(status.WaitingFor) != 0 || len(end.Operations) != 0 {
				t.Fatalf("rejected receipt = %+v, operations = %+v", status, end.Operations)
			}
			tail, err := c.InspectBefore(t.Context(), id, 0, 1)
			if err != nil || tail.HistoryState == nil {
				t.Fatalf("missing history state: %v", err)
			}
			usage := tail.HistoryState.SubscriptionUsage
			if len(usage) != 1 || usage[0].Provider != copilotagent.ProviderID || usage[0].Window != "monthly" || usage[0].UsedPercent == nil || *usage[0].UsedPercent != 63 || usage[0].ResetsAt.Format(time.DateOnly) != "2027-01-01" {
				t.Fatalf("month = %+v", usage)
			}
		})
	}
}
