package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func withViewer(config gateway.Config, directory string, sharedSubscription func() (llm.SubscriptionObservations, error)) gateway.Config {
	handler := viewer.NewExtensionHandler(config.Host, directory)
	reader := analysis.NewHostTreeReader(directory, config.Host)
	handler.AnalysisRead = analysisExtensionRead(reader, sharedSubscription)
	handler.AnalysisExport = analysisExtensionExport(reader, sharedSubscription)
	handler.SharedSubscription = sharedSubscription
	config.Extension = handler
	return config
}
func attachViewer(parent context.Context, client *gateway.Client, id session.ID, displayFile string) error {
	ctx, release, err := client.ObserveSessionContext(parent, id)
	switch {
	case errors.Is(err, errors.ErrUnsupported):
		ctx = parent // Legacy Host without an attachment stream.
	case err != nil:
		return err
	default:
		defer release()
	}
	remote := viewer.Remote{ParentID: id, Parent: client, Call: client.Extension, CallPages: client.ExtensionPages}
	observation := viewer.NewClient(remote, viewer.New(viewer.SubagentOptions()), remote)
	panel := viewer.NewPanel(ctx, id, observation)
	defer panel.Close()
	readCtx, cancelRead := context.WithTimeout(ctx, 2*time.Second)
	initial := tui.ViewMode(remote.SavedView(readCtx))
	cancelRead()
	connections, _ := ctx.Value(launcherConnectionKey{}).(tui.ConnectionStore)
	usagePath, _ := ctx.Value(launcherSubscriptionKey{}).(string)
	err = tui.Terminal(ctx, tui.Config{Connections: connections, OnLogin: func(id string) { recordSubscriptionLogin(usagePath, id, time.Now().UTC()) }, Client: client, ID: id, Viewer: panel.Snapshot, Command: childStartCommand(client, id, panel.Command), Updates: panel.Updates(),
		InitialView: initial, DisplayFile: displayFile, AnalysisRead: remoteAnalysisScreen(remote), AnalysisExportRead: remoteAnalysisExport(remote), AnalysisUsage: remote.AnalysisUsage, Spend: remote.Spend,
		CardReader:           remote,
		ViewerMemorySnapshot: panel.MemorySnapshot,
		RegisterMemorySnapshot: func(collect func() tui.MemorySnapshot) {
			if collect == nil {
				setHeapProfileSource(ctx, heapRoleTUI, nil)
				return
			}
			setHeapProfileSource(ctx, heapRoleTUI, func(out *heapProfileSidecar) {
				snapshot := collect()
				out.TUI = &snapshot
				out.LongestLockNS = snapshot.LongestLockNS
			})
		},
		SaveView:             remote.SaveView,
		OpenCodeGoKeyCommand: openCodeGoKeyCommand(os.Getenv),
		WatchPermissions: func(ctx context.Context, generation string) (permission.ControlConnection, error) {
			return client.ObservePermissions(ctx, id, generation)
		},
		ViewChanged: func(mode tui.ViewMode) { panel.SetTopologyVisible(mode != tui.ViewChat) },
		RuntimeCapabilities: func(ctx context.Context) (map[string]modelcatalog.Capabilities, error) {
			out, err := modelExchange(ctx, client.Extension, modelRequest{Action: "runtime.health", ID: id})
			return out.Capabilities, err
		},
		PurposeSettings: func(ctx context.Context, generation string, defaults bool, cfg *orchestration.Config) (orchestration.Settings, error) {
			out, e := modelExchange(ctx, client.Extension, modelRequest{Action: "model.purposes", ID: id, Generation: generation, PurposeDefaults: defaults, PurposeSettings: cfg})
			if e != nil {
				return orchestration.Settings{}, e
			}
			if out.PurposeSettings == nil {
				return orchestration.Settings{}, errors.New("この Host は用途設定に対応していません")
			}
			settings := orchestration.Settings{Config: *out.PurposeSettings, Inherited: map[string]orchestration.Choice{}}
			for role, sel := range out.SubagentRoles {
				settings.Inherited[role] = orchestration.Choice{Provider: sel.Provider, Model: sel.Model, Effort: sel.Effort, Fast: sel.Fast}
			}
			return settings, nil
		},
		ProviderCatalogs: func(ctx context.Context) ([]modelcatalog.Provider, error) {
			out, e := modelExchange(ctx, client.Extension, modelRequest{Action: "model.providers", ID: id})
			return out.Providers, e
		},
		ProviderCatalog: func(ctx context.Context, provider string, refresh bool) (modelcatalog.Catalog, error) {
			out, e := modelExchange(ctx, client.Extension, modelRequest{Action: "model.catalog", ID: id, Provider: provider, Refresh: refresh})
			if out.Catalog == nil {
				return modelcatalog.Catalog{}, e
			}
			return *out.Catalog, e
		},
		ModelCatalog: func(ctx context.Context) (modelcatalog.Catalog, error) {
			out, err := modelExchange(ctx, client.Extension, modelRequest{Action: "model.catalog", ID: id})
			if out.Catalog == nil {
				return modelcatalog.Catalog{Problem: "catalog unavailable"}, err
			}
			return *out.Catalog, err
		},
		RefreshModelCatalog: func(ctx context.Context) (modelcatalog.Catalog, error) {
			out, err := modelExchange(ctx, client.Extension, modelRequest{Action: "model.catalog", ID: id, Refresh: true})
			if out.Catalog == nil {
				return modelcatalog.Catalog{Problem: "catalog unavailable"}, err
			}
			return *out.Catalog, err
		},
		ModelVersions: func(ctx context.Context, want string) (string, string, string, error) {
			out, err := modelExchange(ctx, client.Extension, modelRequest{Action: "model.versions", ID: id, ModelVersions: want})
			return out.ModelVersions, out.ModelVersionsPath, out.ModelVersionsProblem, err
		},
		SelectModel: func(ctx context.Context, generation string, expected uint64, choice sessionstore.RuntimeSelection) error {
			reply, err := modelExchange(ctx, client.Extension, modelRequest{Action: "model.select", ID: id, Generation: generation, Expected: expected, Selection: choice, FallbackRevision: tui.FallbackRevision(ctx)})
			if err != nil && ctx.Err() == nil && reply.MayTryCandidate {
				return &tui.UnavailableChoice{Err: err}
			}
			if err != nil && reply.Error == "" {
				return &tui.UnconfirmedChoice{Err: err}
			}
			return err
		},
		ExportAnalysis: func(ctx context.Context, report analysis.Report, format string) (string, error) {
			root := os.Getenv("XDG_STATE_HOME")
			if root == "" {
				home, err := os.UserHomeDir()
				if err != nil {
					return "", err
				}
				root = filepath.Join(home, ".local", "state")
			}
			return analysis.Export(ctx, filepath.Join(root, "unreal-agent", "exports"), format, report)
		},
	})
	// A retired Host is a normal detach, not a failed launch. Keep caller
	// cancellations and actual terminal errors visible.
	if errors.Is(err, context.Canceled) && ctx.Err() != nil && parent.Err() == nil {
		return nil
	}
	return err
}
