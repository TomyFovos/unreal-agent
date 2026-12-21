package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"golang.org/x/sys/unix"
)

// subscriptionObservation builds one observation with an exact timestamp and
// percentage, so JSON round trips stay DeepEqual.
func subscriptionObservation(provider, window string, at time.Time, percent float64) llm.SubscriptionObservation {
	return llm.SubscriptionObservation{
		Provider:   provider,
		ObservedAt: at,
		SubscriptionUsage: llm.SubscriptionUsage{
			Window:      window,
			Status:      "allowed",
			UsedPercent: &percent,
		},
	}
}

// subscriptionStoreTempDir returns a private 0700 temporary root. t.TempDir()
// creates parent directories with umask-dependent permissions (0755 on macOS),
// while the store requires a current-user 0700 state directory.
func subscriptionStoreTempDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func subscriptionStoreWaitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func subscriptionStoreFile(t *testing.T, path string) llm.SubscriptionObservations {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	observations, err := decodeSubscriptionUsage(data)
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return observations
}

func TestSubscriptionStoreEmptyPathIsNoOp(t *testing.T) {
	store := newSubscriptionUsageStore("")
	store.Observe(llm.SubscriptionObservations{subscriptionObservation("openai-codex", "five_hour", time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC), 25)})
	if observations, err := store.Read(); err != nil || observations != nil {
		t.Fatalf("empty path Read = %v, %v", observations, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("empty path Close = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("empty path second Close = %v", err)
	}
}

func TestSubscriptionStoreAtomicWritePermissionsAndLock(t *testing.T) {
	root := subscriptionStoreTempDir(t)
	path := filepath.Join(root, "nested", "state", "subscription-usage.json")
	store := newSubscriptionUsageStore(path)
	at := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
	first := subscriptionObservation("openai-codex", "five_hour", at, 25)
	store.Observe(llm.SubscriptionObservations{first})
	subscriptionStoreWaitFor(t, "first observation", func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		observations, err := decodeSubscriptionUsage(data)
		return err == nil && reflect.DeepEqual(observations, llm.SubscriptionObservations{first})
	})

	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil || dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("state directory mode = %v, %v", dirInfo, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 || !info.Mode().IsRegular() {
		t.Fatalf("usage file mode = %v, %v", info, err)
	}
	// The stored file is Version 1 Go field-name JSON.
	var raw map[string]any
	if data, err := os.ReadFile(path); err != nil || json.Unmarshal(data, &raw) != nil || raw["Version"] != float64(1) {
		t.Fatalf("stored file is not Version 1 JSON: %s %v", data, err)
	}
	lockPath := path + ".lock"
	lockInfo, err := os.Stat(lockPath)
	if err != nil || lockInfo.Mode().Perm() != 0600 || !lockInfo.Mode().IsRegular() {
		t.Fatalf("lock file mode = %v, %v", lockInfo, err)
	}

	// A second flush keeps the same lock inode (never unlinked) and a clean
	// directory with no leftover temporary files.
	second := subscriptionObservation("claude", "five_hour", at.Add(time.Minute), 40)
	store.Observe(llm.SubscriptionObservations{second})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	afterLock, err := os.Stat(lockPath)
	if err != nil || !os.SameFile(lockInfo, afterLock) || afterLock.Mode().Perm() != 0600 {
		t.Fatalf("lock file was replaced or became unsafe: %v %v", afterLock, err)
	}
	dataInfo, err := os.Stat(path)
	if err != nil || dataInfo.Mode().Perm() != 0600 {
		t.Fatalf("rewritten usage file mode = %v, %v", dataInfo, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{"subscription-usage.json", "subscription-usage.json.lock"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("state directory entries = %q, want %q", names, want)
	}
	final := subscriptionStoreFile(t, path)
	if len(final) != 2 || final[0].Provider != "openai-codex" || final[1].Provider != "claude" {
		t.Fatalf("merged observations = %+v", final)
	}

	// An unchanged batch does not rewrite the file: the inode stays the same.
	third := newSubscriptionUsageStore(path)
	third.Observe(final.Clone())
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
	if sameInfo, err := os.Stat(path); err != nil || !os.SameFile(dataInfo, sameInfo) {
		t.Fatalf("unchanged observations rewrote the file: %v %v", sameInfo, err)
	}
}

func TestSubscriptionStoreBackgroundFlushAndClose(t *testing.T) {
	path := filepath.Join(subscriptionStoreTempDir(t), "subscription-usage.json")
	store := newSubscriptionUsageStore(path)
	at := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	first := subscriptionObservation("openai-codex", "five_hour", at, 10)
	store.Observe(llm.SubscriptionObservations{first})
	// The background writer flushes without Close.
	subscriptionStoreWaitFor(t, "background flush", func() bool {
		observations, err := store.Read()
		return err == nil && len(observations) == 1 && observations[0].Provider == "openai-codex"
	})

	// Pending observations are flushed synchronously by Close.
	second := subscriptionObservation("claude", "seven_day", at.Add(time.Minute), 60)
	store.Observe(llm.SubscriptionObservations{second})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	observations := subscriptionStoreFile(t, path)
	if len(observations) != 2 || observations[1].Provider != "claude" || observations[1].UsedPercent == nil || *observations[1].UsedPercent != 60 {
		t.Fatalf("Close did not flush pending observations: %+v", observations)
	}
	// Close is idempotent and observations after Close are ignored.
	if err := store.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	store.Observe(llm.SubscriptionObservations{subscriptionObservation("github-copilot", "five_hour", at.Add(2*time.Minute), 90)})
	if final := subscriptionStoreFile(t, path); len(final) != 2 {
		t.Fatalf("observation after Close changed the file: %+v", final)
	}

	// Closing a store with nothing pending creates no file or lock.
	empty := filepath.Join(subscriptionStoreTempDir(t), "subscription-usage.json")
	quiet := newSubscriptionUsageStore(empty)
	if err := quiet.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(empty); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("quiet store created the usage file: %v", err)
	}
	if _, err := os.Lstat(empty + ".lock"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("quiet store created the lock file: %v", err)
	}
}

func TestSubscriptionStoreConcurrentObserveAndMultiStoreMerge(t *testing.T) {
	path := filepath.Join(subscriptionStoreTempDir(t), "subscription-usage.json")
	at := time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)
	const stores = 4
	const providersPerStore = 3
	const windows = 2
	instances := make([]*subscriptionUsageStore, stores)
	for i := range instances {
		instances[i] = newSubscriptionUsageStore(path)
	}
	var group sync.WaitGroup
	for i := range instances {
		for p := 0; p < providersPerStore; p++ {
			provider := string(rune('a'+i)) + "-provider-" + string(rune('a'+p))
			for w := 0; w < windows; w++ {
				window := string(rune('x' + w))
				group.Go(func() {
					for repeat := 0; repeat < 4; repeat++ {
						observations := llm.SubscriptionObservations{
							subscriptionObservation(provider, window, at.Add(time.Duration(repeat)*time.Minute), float64(10+repeat)),
						}
						instances[i].Observe(observations)
						runtime.Gosched()
					}
				})
			}
		}
	}
	// Two stores contribute different windows of one provider.
	sharedA := subscriptionObservation("shared", "five_hour", at, 5)
	sharedB := subscriptionObservation("shared", "seven_day", at, 6)
	instances[0].Observe(llm.SubscriptionObservations{sharedA})
	instances[stores-1].Observe(llm.SubscriptionObservations{sharedB})
	group.Wait()
	for _, store := range instances {
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	final := subscriptionStoreFile(t, path)
	if len(final) != stores*providersPerStore*windows+2 {
		t.Fatalf("merged observations = %d, want %d: %+v", len(final), stores*providersPerStore*windows+2, final)
	}
	byKey := map[string]llm.SubscriptionObservation{}
	for _, o := range final {
		byKey[o.Provider+"/"+o.Window] = o
	}
	for i := range instances {
		for p := 0; p < providersPerStore; p++ {
			provider := string(rune('a'+i)) + "-provider-" + string(rune('a'+p))
			for w := 0; w < windows; w++ {
				key := provider + "/" + string(rune('x'+w))
				o, ok := byKey[key]
				if !ok || o.UsedPercent == nil || *o.UsedPercent != 13 || !o.ObservedAt.Equal(at.Add(3*time.Minute)) {
					t.Fatalf("lost or stale observation %s: %+v (present=%v)", key, o, ok)
				}
			}
		}
	}
	for _, key := range []string{"shared/five_hour", "shared/seven_day"} {
		if _, ok := byKey[key]; !ok {
			t.Fatalf("shared provider lost %s: %+v", key, final)
		}
	}
}

func TestSubscriptionStoreReadFastPathAndInvalidation(t *testing.T) {
	root := subscriptionStoreTempDir(t)
	path := filepath.Join(root, "subscription-usage.json")
	at := time.Date(2026, 12, 19, 4, 0, 0, 0, time.UTC)
	alpha := subscriptionObservation("alpha", "five_hour", at, 10)
	encode := func(observations llm.SubscriptionObservations) []byte {
		t.Helper()
		data, err := json.Marshal(subscriptionUsageFile{Version: subscriptionUsageFileVersion, Observations: observations})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	alphaData := encode(llm.SubscriptionObservations{alpha})
	if err := os.WriteFile(path, alphaData, 0600); err != nil {
		t.Fatal(err)
	}
	reader := newSubscriptionUsageStore(path)
	defer reader.Close()
	first, err := reader.Read()
	if err != nil || !reflect.DeepEqual(first, llm.SubscriptionObservations{alpha}) {
		t.Fatalf("first Read = %+v, %v", first, err)
	}
	// Returned observations are clones, not the cache itself.
	*first[0].UsedPercent = 99
	first[0].Provider = "mutated"
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// Overwrite the same inode with garbage of the same size and restore the
	// modification time. Unchanged stats return the cached value without
	// reading the file again.
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), len(alphaData)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	sameInfo, err := os.Stat(path)
	if err != nil || !os.SameFile(info, sameInfo) || !sameInfo.ModTime().Equal(info.ModTime()) || sameInfo.Size() != info.Size() {
		t.Fatalf("test could not preserve stat: %v %v", sameInfo, err)
	}
	cached, err := reader.Read()
	if err != nil || len(cached) != 1 || cached[0].Provider != "alpha" || *cached[0].UsedPercent != 10 {
		t.Fatalf("unchanged stats re-read or reused mutated cache: %+v, %v", cached, err)
	}

	// Atomic rename with a new inode, the same size and the same mtime must
	// invalidate the cache: the value comes from the new file.
	bravo := subscriptionObservation("bravo", "five_hour", at, 20)
	bravoData := encode(llm.SubscriptionObservations{bravo})
	if len(bravoData) != len(alphaData) {
		t.Fatalf("test needs equal sizes: %d vs %d", len(bravoData), len(alphaData))
	}
	tmp, err := os.CreateTemp(root, ".subscription-usage-test-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.Write(bravoData); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Chmod(0600); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp.Name(), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		t.Fatal(err)
	}
	renamed, err := os.Stat(path)
	if err != nil || os.SameFile(info, renamed) || renamed.Size() != info.Size() || !renamed.ModTime().Equal(info.ModTime()) {
		t.Fatalf("rename did not produce an equal-stat new inode: %v %v", renamed, err)
	}
	fresh, err := reader.Read()
	if err != nil || len(fresh) != 1 || fresh[0].Provider != "bravo" || *fresh[0].UsedPercent != 20 {
		t.Fatalf("new inode was not read: %+v, %v", fresh, err)
	}

	// An in-place rewrite with a different size is read as well.
	charlie := subscriptionObservation("charlie-longer", "seven_day", at.Add(time.Minute), 30)
	charlieData := encode(llm.SubscriptionObservations{charlie})
	if err := os.WriteFile(path, charlieData, 0600); err != nil {
		t.Fatal(err)
	}
	inPlace, err := reader.Read()
	if err != nil || len(inPlace) != 1 || inPlace[0].Provider != "charlie-longer" {
		t.Fatalf("changed size was not read: %+v, %v", inPlace, err)
	}

	// Removing the file clears the cache and reads as empty; a new file reads.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if observations, err := reader.Read(); err != nil || observations != nil {
		t.Fatalf("missing file Read = %+v, %v", observations, err)
	}
	delta := subscriptionObservation("delta", "five_hour", at.Add(2*time.Minute), 50)
	if err := os.WriteFile(path, encode(llm.SubscriptionObservations{delta}), 0600); err != nil {
		t.Fatal(err)
	}
	restored, err := reader.Read()
	if err != nil || len(restored) != 1 || restored[0].Provider != "delta" {
		t.Fatalf("new file after removal was not read: %+v, %v", restored, err)
	}
}

func TestSubscriptionStoreCorruptFileSelfHealsWithOneWarning(t *testing.T) {
	broken := map[string]string{
		"corrupt JSON":     `{"Version":1,"Observations":`,
		"bad version":      `{"Version":2,"Observations":[]}`,
		"unknown member":   `{"Version":1,"Observations":[],"Unknown":true}`,
		"unsupported type": `{"Version":1,"Observations":{}}`,
	}
	for name, content := range broken {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(subscriptionStoreTempDir(t), "subscription-usage.json")
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(previous)

			at := time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC)
			first := subscriptionObservation("openai-codex", "five_hour", at, 15)
			store := newSubscriptionUsageStore(path)
			store.Observe(llm.SubscriptionObservations{first})
			subscriptionStoreWaitFor(t, "self-healing rewrite", func() bool {
				data, err := os.ReadFile(path)
				if err != nil {
					return false
				}
				observations, err := decodeSubscriptionUsage(data)
				return err == nil && len(observations) == 1 && observations[0].Provider == "openai-codex"
			})
			second := subscriptionObservation("claude", "seven_day", at.Add(time.Minute), 35)
			store.Observe(llm.SubscriptionObservations{second})
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			final := subscriptionStoreFile(t, path)
			if len(final) != 2 || final[0].Provider != "openai-codex" || final[1].Provider != "claude" {
				t.Fatalf("healed file = %+v", final)
			}
			if warnings := strings.Count(log.String(), "subscription-usage.json unreadable"); warnings != 1 {
				t.Fatalf("warnings = %d, want 1: %q", warnings, log.String())
			}
		})
	}
}

func TestSubscriptionStoreReadReportsProblemOnce(t *testing.T) {
	path := filepath.Join(subscriptionStoreTempDir(t), "subscription-usage.json")
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(previous)

	firstBroken := `{"Version":2}`
	if err := os.WriteFile(path, []byte(firstBroken), 0600); err != nil {
		t.Fatal(err)
	}
	reader := newSubscriptionUsageStore(path)
	for attempt := 0; attempt < 3; attempt++ {
		if observations, err := reader.Read(); err == nil || observations != nil {
			t.Fatalf("corrupt Read = %+v, %v", observations, err)
		}
	}
	if warnings := strings.Count(log.String(), "subscription-usage.json unreadable"); warnings != 1 {
		t.Fatalf("same problem warnings = %d, want 1: %q", warnings, log.String())
	}
	// A distinct problem is reported again.
	if err := os.WriteFile(path, []byte(`{"Version":1,"Unknown":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Read(); err == nil {
		t.Fatal("corrupt Read with unknown member succeeded")
	}
	if warnings := strings.Count(log.String(), "subscription-usage.json unreadable"); warnings != 2 {
		t.Fatalf("distinct problem warnings = %d, want 2: %q", warnings, log.String())
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSubscriptionStoreObserveDoesNotBlockOnHeldLock(t *testing.T) {
	path := filepath.Join(subscriptionStoreTempDir(t), "subscription-usage.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(path+".lock", unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, mustMarshalSubscriptionUsage(t, nil), 0600); err != nil {
		t.Fatal(err)
	}
	store := newSubscriptionUsageStore(path)
	defer store.Close()
	at := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	observed := make(chan struct{})
	go func() {
		store.Observe(llm.SubscriptionObservations{subscriptionObservation("openai-codex", "five_hour", at, 70)})
		close(observed)
	}()
	select {
	case <-observed:
	case <-time.After(2 * time.Second):
		t.Fatal("Observe blocked while the flush lock was held")
	}
	// While the test holds the lock, the writer has not touched the file.
	if observations := subscriptionStoreFile(t, path); len(observations) != 0 {
		t.Fatalf("Observe wrote the disk on the caller goroutine: %+v", observations)
	}
	if err := unix.Flock(fd, unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	final := subscriptionStoreFile(t, path)
	if len(final) != 1 || final[0].Provider != "openai-codex" || *final[0].UsedPercent != 70 {
		t.Fatalf("held-lock observation lost: %+v", final)
	}
}

func TestSubscriptionStoreCloseWhileLockIsHeld(t *testing.T) {
	for _, release := range []bool{true, false} {
		name := "held through close"
		if release {
			name = "released during close"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(subscriptionStoreTempDir(t), "subscription-usage.json")
			lock, err := openSubscriptionUsageLock(path + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			at := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
			initial := llm.SubscriptionObservations{subscriptionObservation("claude", "five_hour", at, 10)}
			if err := os.WriteFile(path, mustMarshalSubscriptionUsage(t, initial), 0600); err != nil {
				t.Fatal(err)
			}
			store := newSubscriptionUsageStore(path)
			store.Observe(llm.SubscriptionObservations{subscriptionObservation("claude", "five_hour", at.Add(time.Minute), 30)})
			// Leave one batch waiting for flock and another pending for Close.
			subscriptionStoreWaitFor(t, "writer to drain the first batch", func() bool {
				store.mu.Lock()
				defer store.mu.Unlock()
				return len(store.pending) == 0
			})
			store.Observe(llm.SubscriptionObservations{subscriptionObservation("claude", "seven_day", at, 50)})
			closed := make(chan error, 1)
			go func() { closed <- store.Close() }()
			<-store.stop
			if release {
				if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Close blocked on another writer's lock")
			}
			select {
			case <-store.done:
			default:
				t.Fatal("Close left a background writer running")
			}
			got := subscriptionStoreFile(t, path)
			if !release {
				if !reflect.DeepEqual(got, initial) {
					t.Fatalf("changed file without acquiring the lock: %+v", got)
				}
			} else if len(got) != 2 || got[0].UsedPercent == nil || *got[0].UsedPercent != 30 || got[1].Window != "seven_day" {
				t.Fatalf("lost a batch during brief lock contention: %+v", got)
			}
		})
	}
}

func TestSubscriptionStoreAtomicRenameNeverExposesPartialFile(t *testing.T) {
	path := filepath.Join(subscriptionStoreTempDir(t), "subscription-usage.json")
	store := newSubscriptionUsageStore(path)
	at := time.Date(2026, 12, 19, 7, 0, 0, 0, time.UTC)
	var readerErr atomic.Pointer[error]
	done := make(chan struct{})
	var readerGroup sync.WaitGroup
	readerGroup.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			data, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				runtime.Gosched()
				continue
			}
			if err != nil {
				readerErr.Store(&err)
				return
			}
			if _, err := decodeSubscriptionUsage(data); err != nil {
				readerErr.Store(&err)
				return
			}
			runtime.Gosched()
		}
	})
	for i := 0; i < 30; i++ {
		store.Observe(llm.SubscriptionObservations{
			subscriptionObservation("openai-codex", "five_hour", at.Add(time.Duration(i)*time.Second), float64(i)),
		})
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	close(done)
	readerGroup.Wait()
	if err := readerErr.Load(); err != nil {
		t.Fatalf("reader saw a partial or invalid file: %v", *err)
	}
	final := subscriptionStoreFile(t, path)
	if len(final) != 1 || *final[0].UsedPercent != 29 || !final[0].ObservedAt.Equal(at.Add(29*time.Second)) {
		t.Fatalf("final observation = %+v", final)
	}
}

func mustMarshalSubscriptionUsage(t *testing.T, observations llm.SubscriptionObservations) []byte {
	t.Helper()
	data, err := json.Marshal(subscriptionUsageFile{Version: subscriptionUsageFileVersion, Observations: observations})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// symlinkSubscriptionUsageFile puts a 0600 regular JSON file at target and a
// symlink to it at link.
func symlinkSubscriptionUsageFile(t *testing.T, target, link string, observations llm.SubscriptionObservations) {
	t.Helper()
	if err := os.WriteFile(target, mustMarshalSubscriptionUsage(t, observations), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestSubscriptionStoreReadRejectsSymlinkedDataFile(t *testing.T) {
	root := subscriptionStoreTempDir(t)
	at := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	alpha := subscriptionObservation("alpha", "five_hour", at, 10)
	target := filepath.Join(root, "target.json")
	path := filepath.Join(root, "subscription-usage.json")
	symlinkSubscriptionUsageFile(t, target, path, llm.SubscriptionObservations{alpha})

	reader := newSubscriptionUsageStore(path)
	defer reader.Close()
	observations, err := reader.Read()
	if err == nil || observations != nil {
		t.Fatalf("symlinked data file Read = %+v, %v", observations, err)
	}
	// The symlink and its target are untouched.
	linkInfo, err := os.Lstat(path)
	if err != nil || linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Read changed the symlink: %v %v", linkInfo, err)
	}
	if targetObservations := subscriptionStoreFile(t, target); len(targetObservations) != 1 || targetObservations[0].Provider != "alpha" {
		t.Fatalf("target file changed: %+v", targetObservations)
	}
}

func TestSubscriptionStoreWriteReplacesSymlinkedDataFile(t *testing.T) {
	root := subscriptionStoreTempDir(t)
	at := time.Date(2026, 12, 19, 8, 10, 0, 0, time.UTC)
	old := subscriptionObservation("alpha", "five_hour", at, 10)
	fresh := subscriptionObservation("claude", "seven_day", at.Add(time.Minute), 60)
	target := filepath.Join(root, "target.json")
	path := filepath.Join(root, "subscription-usage.json")
	symlinkSubscriptionUsageFile(t, target, path, llm.SubscriptionObservations{old})

	store := newSubscriptionUsageStore(path)
	store.Observe(llm.SubscriptionObservations{fresh})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Fatalf("data path was not replaced by a private regular file: %v %v", info, err)
	}
	final := subscriptionStoreFile(t, path)
	if len(final) != 1 || final[0].Provider != "claude" || final[0].UsedPercent == nil || *final[0].UsedPercent != 60 {
		t.Fatalf("replacement observations = %+v", final)
	}
	// The symlink target keeps its old content.
	if targetObservations := subscriptionStoreFile(t, target); len(targetObservations) != 1 || targetObservations[0].Provider != "alpha" {
		t.Fatalf("symlink target was modified: %+v", targetObservations)
	}
}

func TestSubscriptionStoreWriteRejectsUnsafeLock(t *testing.T) {
	at := time.Date(2026, 12, 19, 8, 20, 0, 0, time.UTC)
	observed := llm.SubscriptionObservations{subscriptionObservation("openai-codex", "five_hour", at, 70)}
	kinds := []struct {
		name string
		// prepare makes path+".lock" unsafe and returns the lock target for
		// the symlink case.
		prepare func(t *testing.T, root, lockPath string)
	}{
		{
			name: "symlink lock",
			prepare: func(t *testing.T, root, lockPath string) {
				target := filepath.Join(root, "lock-target")
				if err := os.WriteFile(target, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, lockPath); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "loose mode lock",
			prepare: func(t *testing.T, root, lockPath string) {
				if err := os.WriteFile(lockPath, nil, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(lockPath, 0644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "hardlinked lock",
			prepare: func(t *testing.T, root, lockPath string) {
				primary := filepath.Join(root, "lock-primary")
				if err := os.WriteFile(primary, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(primary, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(primary, lockPath); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, kind := range kinds {
		for _, existing := range []bool{false, true} {
			name := kind.name + "/no existing data"
			if existing {
				name = kind.name + "/existing data"
			}
			t.Run(name, func(t *testing.T) {
				root := subscriptionStoreTempDir(t)
				path := filepath.Join(root, "subscription-usage.json")
				var before os.FileInfo
				if existing {
					old := subscriptionObservation("alpha", "five_hour", at.Add(-time.Hour), 5)
					if err := os.WriteFile(path, mustMarshalSubscriptionUsage(t, llm.SubscriptionObservations{old}), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(path, 0600); err != nil {
						t.Fatal(err)
					}
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					before = info
				}
				kind.prepare(t, root, path+".lock")

				store := newSubscriptionUsageStore(path)
				defer store.Close()
				if err := store.writeBatch(observed); err == nil {
					t.Fatal("writeBatch accepted an unsafe lock")
				}
				if existing {
					after, err := os.Stat(path)
					if err != nil || !os.SameFile(before, after) {
						t.Fatalf("failed write replaced the data file: %v %v", after, err)
					}
					if data := subscriptionStoreFile(t, path); len(data) != 1 || data[0].Provider != "alpha" {
						t.Fatalf("failed write changed the data file: %+v", data)
					}
				} else if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("failed write created the data file: %v", err)
				}
			})
		}
	}
}

func TestSubscriptionStoreReadRejectsLooseAndHardlinkedDataFile(t *testing.T) {
	at := time.Date(2026, 12, 19, 8, 30, 0, 0, time.UTC)
	alpha := subscriptionObservation("alpha", "five_hour", at, 10)
	cases := []struct {
		name string
		make func(t *testing.T, root, path string)
	}{
		{
			name: "loose mode data file",
			make: func(t *testing.T, root, path string) {
				if err := os.WriteFile(path, mustMarshalSubscriptionUsage(t, llm.SubscriptionObservations{alpha}), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "hardlinked data file",
			make: func(t *testing.T, root, path string) {
				primary := filepath.Join(root, "data-primary")
				if err := os.WriteFile(primary, mustMarshalSubscriptionUsage(t, llm.SubscriptionObservations{alpha}), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(primary, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(primary, path); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := subscriptionStoreTempDir(t)
			path := filepath.Join(root, "subscription-usage.json")
			tc.make(t, root, path)
			reader := newSubscriptionUsageStore(path)
			defer reader.Close()
			observations, err := reader.Read()
			if err == nil || observations != nil {
				t.Fatalf("unsafe data file Read = %+v, %v", observations, err)
			}
		})
	}
}

func TestSubscriptionStoreWriteRejectsLooseDirectory(t *testing.T) {
	root := subscriptionStoreTempDir(t)
	directory := filepath.Join(root, "loose")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "subscription-usage.json")
	at := time.Date(2026, 12, 19, 8, 40, 0, 0, time.UTC)
	store := newSubscriptionUsageStore(path)
	defer store.Close()
	err := store.writeBatch(llm.SubscriptionObservations{subscriptionObservation("openai-codex", "five_hour", at, 70)})
	if err == nil {
		t.Fatal("writeBatch accepted a 0755 state directory")
	}
	if _, statErr := os.Lstat(path); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("failed write created the data file: %v", statErr)
	}
	if _, statErr := os.Lstat(path + ".lock"); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("failed write created the lock file: %v", statErr)
	}
}

func TestSubscriptionLoginExcludesOldUsageFromHistoryAndLateWrites(t *testing.T) {
	at := time.Now().UTC()
	for cli, provider := range map[string]string{"codex": "openai-codex", "claude": "claude", "copilot": "github-copilot"} {
		t.Run(cli, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state", "subscription-usage.json")
			old := subscriptionObservation(provider, "five_hour", at.Add(-time.Hour), 42)
			other := subscriptionObservation("other", "primary", old.ObservedAt, 17)
			prior := llm.SubscriptionObservations{old, other}
			writer := newSubscriptionUsageStore(path)
			writer.Observe(prior)
			writer.Close()
			recordSubscriptionLogin(path, cli, at)
			recordSubscriptionLogin(path, cli, at.Add(-time.Minute))
			late := newSubscriptionUsageStore(path)
			late.Observe(prior)
			late.Close()
			shared := subscriptionStoreFile(t, path)
			for _, reverse := range []bool{true, false} {
				merged := prior.Clone()
				if reverse {
					merged = shared.Clone()
					merged.Merge(prior)
				} else {
					merged.Merge(shared)
				}
				if len(merged) != 2 {
					t.Fatalf("old usage returned: %+v", merged)
				}
				var seenBoundary, seenOther bool
				for _, o := range merged {
					if o.Provider == provider && o.LoginBoundary && o.ObservedAt.Equal(at) && o.UsedPercent == nil {
						seenBoundary = true
					}
					if o.Provider == "other" && o.UsedPercent != nil && *o.UsedPercent == 17 {
						seenOther = true
					}
				}
				if !seenBoundary || !seenOther {
					t.Fatalf("bad cutoff: %+v", merged)
				}
				carried := old
				carried.ObservedAt = at.Add(time.Second)
				carried.PercentObservedAt = old.ObservedAt
				carried.PercentFromClaudeUsage = true
				merged.Merge(llm.SubscriptionObservations{carried})
				if merged[len(merged)-1].UsedPercent != nil {
					t.Fatal("pre-login percent carried into new status")
				}
				fresh := subscriptionObservation(provider, "five_hour", at.Add(time.Minute), 5)
				merged.Merge(llm.SubscriptionObservations{fresh})
				if o := merged[len(merged)-1]; o.UsedPercent == nil || *o.UsedPercent != 5 {
					t.Fatalf("new observation lost: %+v", merged)
				}
			}
		})
	}
}
