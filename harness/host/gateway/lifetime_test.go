//go:build linux || darwin

package gateway

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

func TestGatewayObserveSessionRecognizesOlderHost(t *testing.T) {
	client := NewClient("unused")
	defer client.Close()
	client.EnableDecoderMemory()
	client.http.Transport = decoderMemoryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.URL.Path != "/v1/observe-session" {
			t.Errorf("wrong method sent to legacy Host: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{\"Error\":\"unknown_method\"}\n"))}, nil
	})
	if release, err := client.ObserveSession(t.Context(), "stopped"); release != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal("old Host did not allow the caller to fall back", err)
	}
	if got := client.DecoderMemorySnapshot(); got.OtherActive != 0 {
		t.Fatal("fallback retained a stream decoder", got)
	}
}

func TestGatewayObservationLivesPastTerminalEventUntilDetach(t *testing.T) {
	owner, client, _, _ := fixture(t)
	ctx := bounded(t)
	if release, err := client.ObserveSession(ctx, "unknown"); !errors.Is(err, fs.ErrNotExist) || release != nil {
		t.Fatal("observation implicitly opened unknown Session", err)
	}
	v, err := client.Open(ctx, host.Create, "observed")
	if err != nil {
		t.Fatal(err)
	}
	first, err := client.ObserveSession(ctx, "observed")
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	secondCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	secondViewer, second, err := client.ObserveSessionContext(secondCtx, "observed")
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	sub, err := client.Subscribe(ctx, "observed", v.History.NextAfter, 128, 128)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	s, err := owner.Attach("observed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Submit(ctx, s.ID, s.Generation, prompt("one", "observable history")); err != nil {
		t.Fatal(err)
	}
	if _, err = client.Stop(ctx, s.ID, s.Generation, inbox.StopWhenIdle, "test observation"); err != nil {
		t.Fatal(err)
	}
	if err = s.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	var terminal host.Event
	for event := range sub.Events {
		terminal = event
	}
	if terminal.Kind != "stopped" || terminal.Generation != v.Generation || owner.SubscriptionMemorySnapshot().Active != 0 {
		t.Fatal("changed existing terminal event/stream close", terminal)
	}
	if got := owner.MemorySnapshot().Sessions; got.Stopped != 1 || got.Items == 0 {
		t.Fatal("stopped view was evicted while both attachments were open", got)
	}
	first()
	if got := owner.MemorySnapshot().Sessions; got.Stopped != 1 || got.Items == 0 {
		t.Fatal("first of two viewers evicted stopped Session", got)
	}
	if secondViewer.Err() != nil {
		t.Fatal("session stop or other viewer detach ended this attachment")
	}
	disconnect()
	if secondViewer.Err() == nil {
		t.Fatal("caller cancellation did not reach its viewer")
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for owner.MemorySnapshot().Sessions != (host.SessionMemorySnapshot{}) {
		select {
		case <-ctx.Done():
			t.Fatal("last on-wire detach left the stopped projection resident")
		case <-tick.C:
		}
	}
	version, err := client.Version(ctx, s.ID)
	if err != nil || version.Generation != terminal.Generation || version.Revision != terminal.Revision {
		t.Fatal("release changed observation identity", version, err)
	}
	attached, reconnected, err := client.ObserveSessionContext(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected()
	stopped, err := client.InspectBefore(ctx, s.ID, 0, 128)
	if err != nil || stopped.Running || stopped.Generation != v.Generation || len(stopped.History.Items) <= len(v.History.Items) {
		t.Fatal("reconnecting changed stopped status or lost canonical history", err)
	}
	resumed, err := client.Open(ctx, host.Resume, s.ID)
	if err != nil || !resumed.Running || resumed.Generation == v.Generation {
		t.Fatal("explicit resume did not replace stopped generation", err)
	}
	if attached.Err() != nil {
		t.Fatal("resume detached the viewer")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-attached.Done():
		if ctx.Err() != nil {
			t.Fatal("viewer waited for caller to exit")
		}
	case <-ctx.Done():
		t.Fatal("Host shutdown did not release viewer")
	}
}
