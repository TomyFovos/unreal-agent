package primitives_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/primitives"
)

// Like GNU timeout, this helper leads a separate process group inside the
// pipeline. Use the test binary to avoid relying on shell job control or on a
// particular timeout implementation in minimal Linux installations.
func TestShellGroupHelper(t *testing.T) {
	marker := os.Getenv("UNREAL_TEST_GROUP_MARKER")
	if marker == "" {
		return
	}
	if err := syscall.Setpgid(0, 0); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Exec("/bin/sh", []string{"sh", "-c", `printf '%d\n' "$$" > "$1"; exec sleep 30`, "sh", marker}, os.Environ()); err != nil {
		t.Fatal(err)
	}
}

func TestCancelShellTerminatesSeparatePipelineGroup(t *testing.T) {
	t.Parallel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	type job struct {
		events <-chan primitives.PrimitiveEvent
		child  int
		gone   func()
	}
	launch := func(ctx context.Context) job {
		marker := filepath.Join(t.TempDir(), "pid")
		p := startProcess(ctx, primitives.ProcessStartRequest{
			OwnSession:    true,
			Source:        "same-operation",
			CorrelationID: "start",
			Path:          "/bin/sh",
			Arguments:     []string{"-c", `"$1" -test.run=^TestShellGroupHelper$ | cat; wait`, "sh", executable},
			Environment:   append(os.Environ(), "UNREAL_TEST_GROUP_MARKER="+marker),
		})
		start := receiveProcessEvent(t, p.Events())
		if start.Type != primitives.PrimitiveEventProcessStarted {
			t.Fatalf("start: %+v", start)
		}
		parent := eventResult[primitives.ProcessStartedResult](t, start).PID
		child := waitForProcessPID(t, marker)
		gone := cleanupProcessPID(t, child)
		if pgid, e := syscall.Getpgid(child); e != nil || pgid == parent {
			t.Fatalf("child process group = %d, parent = %d: %v", pgid, parent, e)
		}
		return job{p.Events(), child, gone}
	}
	assertCanceled := func(j job) {
		t.Helper()
		singleEvent(t, collectEvents(j.events), primitives.PrimitiveEventCanceled)
		if err := syscall.Kill(j.child, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("pipeline process %d survived cancellation: %v", j.child, err)
		}
		j.gone()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := launch(ctx)
	deadline, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	second := launch(deadline)
	cancel()
	assertCanceled(first)
	if err := syscall.Kill(second.child, 0); err != nil {
		t.Fatalf("unrelated command interrupted: %v", err)
	}
	assertCanceled(second)
	if !errors.Is(deadline.Err(), context.DeadlineExceeded) {
		t.Fatalf("second command ended without a deadline: %v", deadline.Err())
	}
}
