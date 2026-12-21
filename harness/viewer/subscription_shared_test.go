package viewer

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func sharedObservation(provider, window string, percent float64, at time.Time) llm.SubscriptionObservation {
	used := percent
	return llm.SubscriptionObservation{
		Provider: provider, ObservedAt: at,
		SubscriptionUsage: llm.SubscriptionUsage{Window: window, UsedPercent: &used},
	}
}

func watchOnce(t *testing.T, r ParentReader) (llm.SubscriptionObservations, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	type result struct {
		u llm.SubscriptionObservations
		e error
	}
	done := make(chan result, 1)
	go func() {
		_, usage, err := r.watchSubscription(ctx, host.ObservationVersion{})
		done <- result{usage, err}
	}()
	select {
	case got := <-done:
		return got.u, got.e
	case <-ctx.Done():
		t.Fatal("watchSubscription did not return its first value")
		return nil, nil
	}
}

func TestDescendantSubscriptionMergesSharedObservations(t *testing.T) {
	f := ownershipFixture(t)
	_, err := f.child.Stop(t.Context(), f.child.Generation, inbox.StopHard, "freeze fixture")
	must(t, err)
	must(t, f.child.Wait(t.Context()))
	store, err := localfile.New(f.dir)
	must(t, err)
	must(t, store.AppendHostRecord(t.Context(), f.child.ID, sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude",
			Subscription: []llm.SubscriptionUsage{{Window: "seven_day", UsedPercent: new(23.0)}}},
	}))
	at := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	shared := llm.SubscriptionObservations{sharedObservation("claude", "five_hour", 40, at)}
	reader := ParentReader{Host: f.host, ParentID: f.parent.ID,
		SharedSubscription: func() (llm.SubscriptionObservations, error) { return shared.Clone(), nil }}
	usage, err := watchOnce(t, reader)
	must(t, err)
	if len(usage) != 2 {
		t.Fatalf("merged observations = %+v", usage)
	}
	byWindow := map[string]llm.SubscriptionObservation{}
	for _, o := range usage {
		byWindow[o.Window] = o
	}
	if got := byWindow["seven_day"]; got.UsedPercent == nil || *got.UsedPercent != 23 {
		t.Fatalf("lost descendant observation: %+v", usage)
	}
	if got := byWindow["five_hour"]; got.UsedPercent == nil || *got.UsedPercent != 40 || !got.ObservedAt.Equal(at) {
		t.Fatalf("lost shared observation: %+v", usage)
	}
}

func TestWatchSubscriptionSharedOnlyAndDegradesOnError(t *testing.T) {
	dir := t.TempDir()
	h := viewerOwner(t, dir)
	parent, err := h.Create(t.Context(), host.Options{ID: "parent-only", Lifecycle: "interactive", Policy: permission.Unrestricted()})
	must(t, err)
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	shared := llm.SubscriptionObservations{sharedObservation("claude", "five_hour", 55, at)}
	// A session tree with no observations still reports shared usage.
	usage, err := watchOnce(t, ParentReader{Host: h, ParentID: parent.ID,
		SharedSubscription: func() (llm.SubscriptionObservations, error) { return shared.Clone(), nil }})
	must(t, err)
	if len(usage) != 1 || usage[0].Window != "five_hour" || usage[0].UsedPercent == nil || *usage[0].UsedPercent != 55 {
		t.Fatalf("shared-only observations = %+v", usage)
	}
	// A shared read error degrades to the descendant observations without
	// failing the watch.
	f := ownershipFixture(t)
	_, err = f.child.Stop(t.Context(), f.child.Generation, inbox.StopHard, "freeze fixture")
	must(t, err)
	must(t, f.child.Wait(t.Context()))
	store, err := localfile.New(f.dir)
	must(t, err)
	must(t, store.AppendHostRecord(t.Context(), f.child.ID, sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude",
			Subscription: []llm.SubscriptionUsage{{Window: "seven_day", UsedPercent: new(31.0)}}},
	}))
	usage, err = watchOnce(t, ParentReader{Host: f.host, ParentID: f.parent.ID,
		SharedSubscription: func() (llm.SubscriptionObservations, error) {
			return nil, errors.New("shared store unavailable")
		}})
	must(t, err)
	if len(usage) != 1 || usage[0].Window != "seven_day" || usage[0].UsedPercent == nil || *usage[0].UsedPercent != 31 {
		t.Fatalf("shared error did not degrade to descendants: %+v", usage)
	}
}

func TestExtensionWatchSubscriptionExposesSharedObservations(t *testing.T) {
	dir := t.TempDir()
	h := viewerOwner(t, dir)
	parent, err := h.Create(t.Context(), host.Options{ID: "ext-parent", Lifecycle: "interactive", Policy: permission.Unrestricted()})
	must(t, err)
	at := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	shared := llm.SubscriptionObservations{sharedObservation("claude", "seven_day", 67, at)}
	handler := ExtensionHandler{Host: h, Directory: dir,
		SharedSubscription: func() (llm.SubscriptionObservations, error) { return shared.Clone(), nil }}
	body, err := json.Marshal(extensionRequest{Action: "watch_subscription", ParentID: parent.ID})
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "http://localhost/v1/extension", bytes.NewReader(body)).WithContext(ctx)
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	var reply extensionReply
	must(t, json.Unmarshal(out.Body.Bytes(), &reply))
	if reply.Error != "" || reply.SubscriptionVersion == nil {
		t.Fatalf("watch_subscription reply = %s", out.Body.String())
	}
	if len(reply.SubscriptionUsage) != 1 {
		t.Fatalf("shared usage not exposed: %s", out.Body.String())
	}
	if got := reply.SubscriptionUsage[0]; got.Provider != "claude" || got.Window != "seven_day" ||
		got.UsedPercent == nil || *got.UsedPercent != 67 || !got.ObservedAt.Equal(at) {
		t.Fatalf("shared observation = %+v", got)
	}
}
