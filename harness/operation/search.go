package operation

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/primitives"
	"golang.org/x/sys/unix"
)

type searchDirectoryKey struct{}

// WithSearchDirectory supplies the Host's private operations directory,
// shared by the parent, workers and grandchildren outside the checkout.
func WithSearchDirectory(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, searchDirectoryKey{}, dir)
}

const (
	searchSlots  = 2
	searchBudget = time.Minute
)

var errSameSearch = errors.New("identical search is already running; narrow the path or use a different query")

// Include queue time and every pipeline stage, never approval time.
func runSearch(parent context.Context, req primitives.ProcessStartRequest, events chan<- primitives.PrimitiveEvent, budget time.Duration) {
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	fail := func(reason string) {
		e := primitives.PrimitiveEvent{Source: req.Source, CorrelationID: req.CorrelationID, Type: primitives.PrimitiveEventFailed, Result: primitives.PrimitiveFailureResult{Error: reason}}
		if parent.Err() != nil {
			e.Type = primitives.PrimitiveEventCanceled
			e.Result = nil
		}
		events <- e
	}
	var slot *os.File
	if root, _ := ctx.Value(searchDirectoryKey{}).(string); root != "" {
		key := sha256.Sum256([]byte(req.Directory + "\x00" + req.Arguments[1]))
		var err error
		slot, err = waitSearch(ctx, root, key)
		if errors.Is(err, errSameSearch) {
			fail(err.Error())
			return
		}
		// Keep the deadline even on filesystems without advisory locks.
		if ctx.Err() != nil {
			if slot != nil {
				slot.Close()
			}
			fail("search did not start: search slots busy; narrow the path")
			return
		}
	}
	procEvents := make(chan primitives.PrimitiveEvent)
	primitives.StartProcess(ctx, req, procEvents)
	for {
		event := <-procEvents
		if !localPrimitiveCompleted(event.Type) {
			events <- event
			continue
		}
		if slot != nil {
			slot.Close()
		}
		if event.Type == primitives.PrimitiveEventCanceled && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fail(fmt.Sprintf("recursive search stopped after %s including queue time; results may be incomplete. Narrow the directory or use grep/glob with a specific path", budget))
			return
		}
		events <- event
		return
	}
}
func waitSearch(ctx context.Context, dir string, key [sha256.Size]byte) (*os.File, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f, err := claimSearch(dir, key)
		if f != nil || err != nil {
			return f, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// A short lock makes comparing and reserving slots atomic across processes.
// Only digests are recorded. Only locked slots count: a crash frees capacity.
func claimSearch(dir string, key [sha256.Size]byte) (*os.File, error) {
	gate, err := openSearchLock(dir, ".search-admission")
	if err != nil {
		return nil, err
	}
	defer gate.Close()
	if err = unix.Flock(int(gate.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	var free *os.File
	defer func() {
		if free != nil {
			free.Close()
		}
	}()
	for i := range searchSlots {
		f, err := openSearchLock(dir, fmt.Sprintf(".search-slot-%d", i))
		if err != nil {
			return nil, err
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			if free == nil {
				free = f
			} else {
				f.Close()
			}
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		var active [sha256.Size]byte
		_, err = f.ReadAt(active[:], 0)
		f.Close()
		if err == nil && active == key {
			return nil, errSameSearch
		}
	}
	if free == nil {
		return nil, nil
	}
	if _, err = free.WriteAt(key[:], 0); err != nil {
		return nil, err
	}
	chosen := free
	free = nil
	return chosen, nil
}
func openSearchLock(dir, name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || int(st.Uid) != os.Geteuid() || st.Mode&0077 != 0 {
		f.Close()
		return nil, os.ErrPermission
	}
	return f, nil
}
