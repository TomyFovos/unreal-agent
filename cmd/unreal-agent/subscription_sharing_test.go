//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type subscriptionActivityModel struct {
	activity llm.ActivityRecord
}

func (m subscriptionActivityModel) Respond(ctx context.Context, _ llm.Request, opt llm.RequestOptions) (llm.Response, error) {
	if opt.RecordActivity != nil && m.activity.Kind != "" {
		if err := opt.RecordActivity(ctx, m.activity); err != nil {
			return llm.Response{}, err
		}
	}
	return llm.Response{
		ID:       "resp-1",
		Provider: m.activity.Provider,
		Model:    "stub-model",
		Stop:     llm.StopComplete,
		Output:   []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "done"}}},
		Usage:    llm.Usage{InputTokens: 100, OutputTokens: 25},
	}, nil
}

func startGatewayForTest(t *testing.T, config gateway.Config) (*gateway.Client, func()) {
	t.Helper()
	socket := filepath.Join(privateCLIDirectory(t), "host.sock")
	serverCtx, stopServer := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- gateway.ListenAndServe(serverCtx, socket, config)
	}()
	client := gateway.NewClient(socket)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if _, err := client.Methods(ctx); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			client.Close()
			stopServer()
			<-done
			t.Fatalf("gateway %s did not become ready: %v", socket, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	return client, func() {
		client.Close()
		stopServer()
		<-done
	}
}

func TestSharedSubscriptionFlowsAcrossHostsWatchAnalyzeAndExport(t *testing.T) {
	sharedDir := subscriptionStoreTempDir(t)
	sharedPath := filepath.Join(sharedDir, "subscription-usage.json")
	resetAt := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)

	// Host A (folder A) records a live subscription usage observation.
	storeA := newSubscriptionUsageStore(sharedPath)
	defer storeA.Close()
	dirA := filepath.Join(t.TempDir(), "sessions-a")
	modelA := subscriptionActivityModel{
		activity: llm.ActivityRecord{
			Kind:     llm.ActivitySubscriptionUsage,
			Provider: "claude",
			Subscription: []llm.SubscriptionUsage{{
				Window:                 "five_hour",
				Status:                 "allowed",
				UsedPercent:            new(42.0),
				ResetsAt:               resetAt,
				PercentFromClaudeUsage: true,
			}},
		},
	}
	hostA, err := host.New(t.Context(), host.Config{
		Directory:           dirA,
		OnSubscriptionUsage: storeA.Observe,
		Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
			return host.Runtime{
				Builder:    contextbuilder.NewBuilder(),
				LLM:        modelA,
				Tools:      tool.NewRegistry(tool.StaticTranslators{}),
				Operations: operation.NewLocalOperationManager(ctx),
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hostA.Close()

	// Host B (folder B) has its own session directory and zero local usage or children.
	storeB := newSubscriptionUsageStore(sharedPath)
	defer storeB.Close()
	dirB := filepath.Join(t.TempDir(), "sessions-b")
	hostB, err := host.New(t.Context(), host.Config{
		Directory:           dirB,
		OnSubscriptionUsage: storeB.Observe,
		Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
			return host.Runtime{
				Builder:    contextbuilder.NewBuilder(),
				LLM:        archiveCLIModel{},
				Tools:      tool.NewRegistry(tool.StaticTranslators{}),
				Operations: operation.NewLocalOperationManager(ctx),
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hostB.Close()

	sessA, err := hostA.Create(t.Context(), host.Options{ID: "alpha", Lifecycle: "interactive", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := hostB.Create(t.Context(), host.Options{ID: "beta", Lifecycle: "interactive", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}

	gatewayCfgB := withViewer(gateway.Config{Host: hostB, Policy: permission.Unrestricted()}, dirB, storeB.Read)
	clientB, closeGatewayB := startGatewayForTest(t, gatewayCfgB)
	defer closeGatewayB()

	// Run one live turn in Host A so Session A records ActivitySubscriptionUsage.
	payload, err := json.Marshal("check usage")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessA.Submit(t.Context(), sessA.Generation, inbox.Input{ID: "in-1", Kind: inbox.InputExternal, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	subscriptionStoreWaitFor(t, "shared subscription-usage.json update", func() bool {
		obs, err := storeB.Read()
		if err != nil {
			return false
		}
		for _, o := range obs {
			if o.Provider == "claude" && o.Window == "five_hour" && o.UsedPercent != nil && *o.UsedPercent == 42 {
				return true
			}
		}
		return false
	})

	// Host B's watch_subscription delivers the shared observation to Session B
	// (serving TUI /usage) even with zero children.
	watchCtx, cancelWatch := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancelWatch()
	rawWatchReq, err := json.Marshal(struct {
		Action            string
		ParentID          session.ID
		SubscriptionAfter *host.ObservationVersion
	}{
		Action:            "watch_subscription",
		ParentID:          sessB.ID,
		SubscriptionAfter: &host.ObservationVersion{},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawWatchReply, err := clientB.Extension(watchCtx, rawWatchReq)
	if err != nil {
		t.Fatal(err)
	}
	var watchReply struct {
		Error               string
		SubscriptionVersion *host.ObservationVersion
		SubscriptionUsage   llm.SubscriptionObservations
	}
	if err := json.Unmarshal(rawWatchReply, &watchReply); err != nil {
		t.Fatal(err)
	}
	if watchReply.Error != "" || watchReply.SubscriptionVersion == nil {
		t.Fatalf("watch_subscription reply = %s", string(rawWatchReply))
	}
	foundWatch := false
	for _, o := range watchReply.SubscriptionUsage {
		if o.Provider == "claude" && o.Window == "five_hour" && o.UsedPercent != nil && *o.UsedPercent == 42 && o.ResetsAt.Equal(resetAt) {
			foundWatch = true
		}
	}
	if !foundWatch {
		t.Fatalf("Host B watch_subscription missed shared claude/five_hour: %+v", watchReply.SubscriptionUsage)
	}

	// Host B's /analyze Overview, Subscription usage view, and Export all include
	// the shared subscription observation while keeping Session B's token usage
	// isolated from Session A.
	remoteB := viewer.Remote{ParentID: sessB.ID, Parent: clientB, Call: clientB.Extension, CallPages: clientB.ExtensionPages}
	now := time.Now().UTC()
	for _, viewName := range []string{"Overview", analysis.SubscriptionUsageView} {
		data, err := remoteAnalysisScreen(remoteB)(t.Context(), now, nil, viewer.AnalysisView{View: viewName})
		if err != nil {
			t.Fatalf("analysis view %q: %v", viewName, err)
		}
		foundSub := false
		for _, w := range data.Report.SubscriptionUsage {
			if w.Provider == "claude" && w.Window == "five_hour" && w.UsedPercent != nil && *w.UsedPercent == 42 && w.State == "observed" {
				foundSub = true
			}
		}
		if !foundSub {
			t.Fatalf("analysis view %q missing shared claude/five_hour: %+v", viewName, data.Report.SubscriptionUsage)
		}
	}

	// Non-subscription screen views keep SubscriptionUsage omitted on Report
	// while still carrying data.Subscription, and token usage stays zero for beta.
	usageData, err := remoteAnalysisScreen(remoteB)(t.Context(), now, nil, viewer.AnalysisView{View: "Usage"})
	if err != nil {
		t.Fatalf("analysis view Usage: %v", err)
	}
	if len(usageData.Report.SubscriptionUsage) != 0 {
		t.Fatalf("Usage view should omit Report.SubscriptionUsage, got %+v", usageData.Report.SubscriptionUsage)
	}
	if usageData.Report.Usage.Input != 0 || usageData.Report.Usage.Output != 0 {
		t.Fatalf("Session B token usage leaked Session A tokens: %+v", usageData.Report.Usage)
	}

	exportData, err := remoteAnalysisExport(remoteB)(t.Context(), now, nil)
	if err != nil {
		t.Fatalf("analysis export: %v", err)
	}
	foundExport := false
	for _, w := range exportData.Report.SubscriptionUsage {
		if w.Provider == "claude" && w.Window == "five_hour" && w.UsedPercent != nil && *w.UsedPercent == 42 && w.State == "observed" {
			foundExport = true
		}
	}
	if !foundExport {
		t.Fatalf("analysis export missing shared claude/five_hour: %+v", exportData.Report.SubscriptionUsage)
	}
	if exportData.Report.Usage.Input != 0 || exportData.Report.Usage.Output != 0 {
		t.Fatalf("export leaked Session A tokens into Session B: %+v", exportData.Report.Usage)
	}
}

func TestRestoredSessionDoesNotRepublishHistoricalSubscriptionUsage(t *testing.T) {
	sharedDir := subscriptionStoreTempDir(t)
	sharedPath := filepath.Join(sharedDir, "subscription-usage.json")
	sessionDir := filepath.Join(t.TempDir(), "sessions")

	// Pre-populate a dormant session with historical subscription usage on disk.
	diskStore, err := localfile.New(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	const id session.ID = "dormant"
	lease, err := diskStore.AcquireWriter(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := diskStore.Create(t.Context(), id); err != nil {
		lease.Close()
		t.Fatal(err)
	}
	if err := diskStore.AppendHostRecord(t.Context(), id, sessionstore.HostRecord{
		Version: 1,
		Kind:    sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{
			Kind:     llm.ActivitySubscriptionUsage,
			Provider: "claude",
			Subscription: []llm.SubscriptionUsage{{
				Window:      "seven_day",
				Status:      "allowed",
				UsedPercent: new(88.0),
			}},
		},
	}); err != nil {
		lease.Close()
		t.Fatal(err)
	}
	lease.Close()

	// Resuming the dormant session must NOT publish its historical observation.
	subStore := newSubscriptionUsageStore(sharedPath)
	h, err := host.New(t.Context(), host.Config{
		Directory:           sessionDir,
		OnSubscriptionUsage: subStore.Observe,
		Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
			return host.Runtime{
				Builder:    contextbuilder.NewBuilder(),
				LLM:        archiveCLIModel{},
				Tools:      tool.NewRegistry(tool.StaticTranslators{}),
				Operations: operation.NewLocalOperationManager(ctx),
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Resume(t.Context(), host.Options{ID: id, Lifecycle: "interactive", Policy: permission.Unrestricted()}); err != nil {
		h.Close()
		subStore.Close()
		t.Fatal(err)
	}
	h.Close()
	subStore.Close()

	if _, err := os.Lstat(sharedPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("resuming dormant session created %s: %v", sharedPath, err)
	}

	// Only a newly recorded live observation after resume is published.
	subStore2 := newSubscriptionUsageStore(sharedPath)
	liveModel := subscriptionActivityModel{
		activity: llm.ActivityRecord{
			Kind:     llm.ActivitySubscriptionUsage,
			Provider: "openai-codex",
			Subscription: []llm.SubscriptionUsage{{
				Window:      "primary",
				Status:      "allowed",
				UsedPercent: new(15.0),
			}},
		},
	}
	h2, err := host.New(t.Context(), host.Config{
		Directory:           sessionDir,
		OnSubscriptionUsage: subStore2.Observe,
		Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
			return host.Runtime{
				Builder:    contextbuilder.NewBuilder(),
				LLM:        liveModel,
				Tools:      tool.NewRegistry(tool.StaticTranslators{}),
				Operations: operation.NewLocalOperationManager(ctx),
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := h2.Resume(t.Context(), host.Options{ID: id, Lifecycle: "interactive", Policy: permission.Unrestricted()})
	if err != nil {
		h2.Close()
		subStore2.Close()
		t.Fatal(err)
	}
	payload, err := json.Marshal("live turn")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Submit(t.Context(), s2.Generation, inbox.Input{ID: "in-live", Kind: inbox.InputExternal, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	subscriptionStoreWaitFor(t, "live observation written", func() bool {
		obs, err := subStore2.Read()
		return err == nil && len(obs) > 0
	})
	h2.Close()
	subStore2.Close()

	final := subscriptionStoreFile(t, sharedPath)
	if len(final) != 1 || final[0].Provider != "openai-codex" || final[0].Window != "primary" || final[0].UsedPercent == nil || *final[0].UsedPercent != 15 {
		t.Fatalf("unexpected shared observations after live turn on resumed session: %+v", final)
	}
}

func TestChildSubagentSubscriptionUsageValidationAndFlush(t *testing.T) {
	// runChild rejects relative --subscription-usage-file paths.
	err := runChild(t.Context(), []string{"--stdio", "--subscription-usage-file", "relative/subscription-usage.json"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("runChild relative subscription-usage-file err = %v, want absolute path error", err)
	}

	// agentrunner.RuntimeConfig.OnSubscriptionUsage wired into a Host flushes
	// pending observations cleanly on LIFO shutdown (Host.Close -> Store.Close).
	sharedDir := subscriptionStoreTempDir(t)
	sharedPath := filepath.Join(sharedDir, "subscription-usage.json")
	store := newSubscriptionUsageStore(sharedPath)
	runtimeCfg := agentrunner.RuntimeConfig{
		SubscriptionUsageFile: sharedPath,
		OnSubscriptionUsage:   store.Observe,
		SharedSubscription:    store.Read,
	}
	h, err := host.New(t.Context(), host.Config{
		Directory:           filepath.Join(t.TempDir(), "child-sessions"),
		OnSubscriptionUsage: runtimeCfg.OnSubscriptionUsage,
		Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
			return host.Runtime{
				Builder: contextbuilder.NewBuilder(),
				LLM: subscriptionActivityModel{
					activity: llm.ActivityRecord{
						Kind:     llm.ActivitySubscriptionUsage,
						Provider: "opencode-go",
						Subscription: []llm.SubscriptionUsage{{
							Window:      "five_hour",
							Status:      "allowed",
							UsedPercent: new(33.0),
						}},
					},
				},
				Tools:      tool.NewRegistry(tool.StaticTranslators{}),
				Operations: operation.NewLocalOperationManager(ctx),
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := h.Create(t.Context(), host.Options{ID: "child-1", Lifecycle: "interactive", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal("work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Submit(t.Context(), s.Generation, inbox.Input{ID: "in-child", Kind: inbox.InputExternal, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	// Wait for the turn to record its model_response before closing the Host.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		view, err := s.Inspect(0, 64)
		if err != nil {
			t.Fatal(err)
		}
		done := false
		for _, item := range view.History.Items {
			if item.Kind == sessionstore.ItemModelResponse {
				done = true
				break
			}
		}
		if done {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("child turn did not complete")
		case <-time.After(10 * time.Millisecond):
		}
	}
	// LIFO shutdown: Host closes first, then store flushes synchronously.
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	final := subscriptionStoreFile(t, sharedPath)
	if len(final) != 1 || final[0].Provider != "opencode-go" || final[0].Window != "five_hour" || final[0].UsedPercent == nil || *final[0].UsedPercent != 33 {
		t.Fatalf("flushed child observation = %+v", final)
	}
}
