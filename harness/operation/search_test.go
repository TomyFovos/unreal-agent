package operation

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/primitives"
	"golang.org/x/sys/unix"
)

func TestSearchSharedAcrossProcesses(t *testing.T) {
	key := sha256.Sum256([]byte("first search"))
	if dir := os.Getenv("UNREAL_TEST_SCAN_DIR"); dir != "" {
		if _, err := claimSearch(dir, key); !errors.Is(err, errSameSearch) {
			t.Fatalf("cross-process duplicate = %v", err)
		}
		return
	}
	dir := t.TempDir()
	held, err := claimSearch(dir, key)
	if err != nil || held == nil {
		t.Fatal("no slot", err)
	}
	defer held.Close()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSearchSharedAcrossProcesses$")
	cmd.Env = append(os.Environ(), "UNREAL_TEST_SCAN_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	second, err := claimSearch(dir, sha256.Sum256([]byte("second")))
	if err != nil || second == nil {
		t.Fatal("second", err)
	}
	defer second.Close()
	if slot, err := claimSearch(dir, sha256.Sum256([]byte("third"))); slot != nil || err != nil {
		t.Fatalf("saturated: %v / %v", slot, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := waitSearch(ctx, dir, [32]byte{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queue timeout: %v", err)
	}
	held.Close()
	again, err := claimSearch(dir, key)
	if err != nil || again == nil {
		t.Fatalf("release: %v", err)
	}
	again.Close()
}

func TestRecursiveSearchLifecycle(t *testing.T) {
	dir := t.TempDir()
	if err := unix.Mkfifo(filepath.Join(dir, "blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ctx := WithSearchDirectory(t.Context(), root)
	req := primitives.ProcessStartRequest{Path: "/bin/sh", Directory: dir, Source: "op", CorrelationID: "process", OwnSession: true,
		Arguments: []string{"-c", "grep -rn needle . | grep x blocked"}}
	dispatch := PrimitiveDispatch{Type: primitives.PrimitiveDispatchProcessStart, Data: req}
	events := make(chan primitives.PrimitiveEvent, 8)
	next := func() primitives.PrimitiveEvent {
		t.Helper()
		select {
		case e := <-events:
			return e
		case <-time.After(12 * time.Second):
			t.Fatal("missing process event")
		}
		panic("unreachable")
	}
	blocked, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := startLocalPrimitive(blocked, dispatch, events); err != nil {
		t.Fatal(err)
	}
	if e := next(); e.Type != primitives.PrimitiveEventProcessStarted {
		t.Fatal(e)
	}
	if err := startLocalPrimitive(ctx, dispatch, events); err != nil {
		t.Fatal(err)
	}
	if e := next(); e.Type != primitives.PrimitiveEventFailed || !strings.Contains(e.Result.(primitives.PrimitiveFailureResult).Error, "already running") {
		t.Fatal(e)
	}
	cancel()
	if e := next(); e.Type != primitives.PrimitiveEventCanceled {
		t.Fatal(e)
	}
	go runSearch(ctx, req, events, 300*time.Millisecond)
	if e := next(); e.Type != primitives.PrimitiveEventProcessStarted {
		t.Fatal(e)
	}
	if e := next(); e.Type != primitives.PrimitiveEventFailed || !strings.Contains(e.Result.(primitives.PrimitiveFailureResult).Error, "incomplete") {
		t.Fatal(e)
	}
}
