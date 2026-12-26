//go:build linux || darwin

package gateway

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHumanPermissionGatewayRequiresAuthenticatedPeerAndBoundLease(t *testing.T) {
	dir, err := os.MkdirTemp("", "ua-mode-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	owner, err := host.New(t.Context(), host.Config{Directory: filepath.Join(dir, "sessions"), PermissionMaximum: permission.Unrestricted(), Build: func(ctx context.Context, id session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: model{}, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	socket := filepath.Join(dir, "host.sock")
	go func() { done <- ListenAndServe(ctx, socket, Config{Host: owner, Policy: permission.Unrestricted()}) }()
	client := NewClient(socket)
	defer client.Close()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := client.Methods(t.Context()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gateway not ready")
		}
		time.Sleep(time.Millisecond)
	}
	v, err := client.Open(t.Context(), host.Create, "human")
	if err != nil {
		t.Fatal(err)
	}
	w, err := client.WatchPermissions(t.Context(), "human", v.Generation)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Cancel()
	rev := w.Initial.Revision
	out, err := w.Request(t.Context(), permission.ControlRequest{Action: "set_mode", Expected: rev, Mode: permission.FullAccess})
	if err != nil || out.Snapshot.Mode != permission.FullAccess {
		t.Fatal(err, out)
	}
	if _, err = w.Request(t.Context(), permission.ControlRequest{Action: "set_mode", Expected: rev, Mode: permission.FullAccess}); err == nil {
		t.Fatal("confirmation replay")
	}

	pc, err := client.ObservePermissions(t.Context(), "human", v.Generation)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Cancel()
	phone, err := client.ObservePermissions(t.Context(), "human", v.Generation)
	if err != nil {
		t.Fatal(err)
	}
	defer phone.Cancel()
	if pc.Initial.Revision != out.Snapshot.Revision || phone.Initial.Revision != pc.Initial.Revision {
		t.Fatal("displaying a permission changed its revision")
	}
	ask, err := phone.Request(t.Context(), permission.ControlRequest{Action: "set_mode", Expected: phone.Initial.Revision, Mode: permission.Ask})
	if err != nil || ask.Lease != "" || ask.Snapshot.Mode != permission.Ask {
		t.Fatal("phone could not change mode", err)
	}
	if _, err := pc.Request(t.Context(), permission.ControlRequest{Action: "set_mode", Expected: pc.Initial.Revision, Mode: permission.FullAccess}); err == nil {
		t.Fatal("PC replayed an old confirmation")
	}
	if _, err := w.Request(t.Context(), permission.ControlRequest{Action: "set_mode", Expected: ask.Snapshot.Revision, Mode: permission.FullAccess}); err == nil {
		t.Fatal("preempted exclusive lease retained control")
	}
	if _, err := pc.Request(t.Context(), permission.ControlRequest{Action: "set_mode", Expected: ask.Snapshot.Revision, Mode: permission.FullAccess}); err != nil {
		t.Fatal("PC could not act again without reconnecting", err)
	}
	w.Cancel()
	s, _ := owner.Attach("human")
	view, _ := s.Inspect(0, 128)
	if view.Permissions.Mode != permission.FullAccess {
		t.Fatal("detach revoked approved Session")
	}
	encoded, _ := json.Marshal(view)
	if strings.Contains(string(encoded), "Lease") {
		t.Fatal("private authority in public snapshot")
	}
	server := httptest.NewServer(Handler(Config{Host: owner}))
	defer server.Close()
	body, _ := json.Marshal(request{ID: "human", Generation: v.Generation, Permission: &permission.ControlRequest{Action: "watch"}})
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/permissions", bytes.NewReader(body))
	req.Host = "localhost"
	r, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	raw, _ := io.ReadAll(r.Body)
	if !bytes.Contains(raw, []byte("unauthenticated_control")) {
		t.Fatal("untrusted transport granted control", string(raw))
	}
	control, err := s.PermissionControl(v.Generation)
	if err != nil {
		t.Fatal(err)
	}
	ask, err = pc.Request(t.Context(), permission.ControlRequest{Action: "set_mode", Expected: control.Snapshot().Revision, Mode: permission.Ask})
	if err != nil {
		t.Fatal(err)
	}
	reqOp := permission.Request{ID: "write-1", Tool: "Write", Scope: "example", Privileged: true, RememberKey: strings.Repeat("a", 64)}
	first := control.Request(t.Context(), reqOp)
	prompt := control.Snapshot()
	if len(prompt.Pending) != 1 || !prompt.Pending[0].CanRemember {
		t.Fatal("missing scoped request", prompt)
	}
	remember := permission.ControlRequest{Action: "remember", Expected: prompt.Revision, Operation: reqOp.ID}
	saved, err := pc.Request(t.Context(), remember)
	if err != nil || saved.Snapshot.Remembered != 1 || len(saved.Snapshot.Pending) != 0 {
		t.Fatal("remember", err, saved)
	}
	permit := <-first
	if permit.Denial != nil {
		t.Fatal(permit.Denial)
	}
	permit.Release()
	if _, err := phone.Request(t.Context(), remember); err == nil {
		t.Fatal("replayed request")
	}
	reqOp.ID = "write-2"
	select {
	case permit = <-control.Request(t.Context(), reqOp):
		if permit.Denial != nil {
			t.Fatal(permit.Denial)
		}
		permit.Release()
	case <-time.After(time.Second):
		t.Fatal("same operation asked twice")
	}
	forgot, err := phone.Request(t.Context(), permission.ControlRequest{Action: "forget", Expected: control.Snapshot().Revision})
	if err != nil || forgot.Snapshot.Remembered != 0 {
		t.Fatal("forget", err, forgot)
	}
	reqOp.ID = "write-3"
	after := control.Request(t.Context(), reqOp)
	if !control.Withdraw(reqOp.ID) || (<-after).Denial == nil {
		t.Fatal("forget did not restore Ask")
	}
	if _, err = client.WatchPermissions(t.Context(), "human", "old"); err == nil {
		t.Fatal("stale generation got authority")
	}
}

func TestObservePermissionsOldHostNeverTakesExclusiveLease(t *testing.T) {
	client := NewClient("unused")
	defer client.Close()
	calls := 0
	client.http.Transport = decoderMemoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		defer r.Body.Close()
		var q request
		if err := json.UnmarshalRead(r.Body, &q); err != nil || q.Permission == nil || q.Permission.Action != "observe" {
			t.Fatalf("wanted only an observation, got %+v %v", q.Permission, err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Error":"invalid_permission_control"}`))}, nil
	})
	conn, err := client.ObservePermissions(t.Context(), "old", "gen")
	if calls != 1 || conn.Request != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal("unsupported attachment took control or was not reported", calls, err)
	}
}
