//go:build linux || darwin

package native

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/mutation"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestNativeRememberGrantUsesExecutorWorkspace(t *testing.T) {
	e, _ := executor(t)
	path := filepath.Join(e.Files.Root(), "one.txt")
	policy, err := permission.New(permission.Config{Tools: []string{"write", "edit"}, FilesystemUnrestricted: true})
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	c := permission.NewController(t.Context(), nil, policy, 0)
	defer c.Close()
	key, release := c.AcquireControl()
	defer release()
	if err := c.SetMode(key, c.Snapshot().Revision, permission.Ask); err != nil {
		t.Fatal(err)
	}
	ctx := permission.WithController(t.Context(), c)
	h, err := NewHandler(ctx, e, "session")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	manager := operation.NewLocalOperationManager(ctx, h)
	add := func(id operation.ID, r Request) {
		t.Helper()
		r.Version = Version
		spec, err := Spec(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := manager.Add(operation.Operation{ID: id, ToolName: r.Action, Type: spec.Type, Version: spec.Version,
			State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusReady}); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(id operation.ID) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case got := <-manager.Updates():
				if got.ID != id || got.Status == operation.StatusFailed {
					t.Fatalf("unexpected operation %s %s", got.ID, got.Status)
				}
				if got.Status == operation.StatusCompleted {
					return
				}
			case <-timeout:
				t.Fatalf("%s did not complete", id)
			}
		}
	}
	add("first", Request{Action: "write", Path: "one.txt", Expected: &mutation.Revision{}, Content: "initial"})
	s := c.Snapshot()
	if len(s.Pending) != 1 || !s.Pending[0].CanRemember {
		t.Fatalf("cannot remember workspace-relative file: %+v", s.Pending)
	}
	if err := c.DecideAndRemember(key, s.Revision, "first"); err != nil {
		t.Fatal(err)
	}
	wait("first")
	initial := mutation.RevisionOf([]byte("initial"))
	add("second", Request{Action: "write", Path: path, Expected: &initial, Content: "updated"})
	wait("second")
	if got, err := os.ReadFile(path); err != nil || string(got) != "updated" {
		t.Fatalf("same target did not receive the second write: %q %v", got, err)
	}
	updated := mutation.RevisionOf([]byte("updated"))
	add("edit", Request{Action: "edit", Path: path, Expected: &updated, OldText: "updated", NewText: "modified"})
	if s := c.Snapshot(); len(s.Pending) != 1 || s.Pending[0].ID != "edit" || !s.Pending[0].CanRemember {
		t.Fatalf("write grant incorrectly applied to edit: %+v", s.Pending)
	} else if err := c.Decide(key, s.Revision, "edit", false); err != nil {
		t.Fatal(err)
	}
}
