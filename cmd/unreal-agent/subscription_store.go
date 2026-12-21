package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"golang.org/x/sys/unix"
)

// The shared subscription usage file keeps the latest live observations from
// every Session and folder so another Session's /usage panel sees them while
// the observer is not resident. Version 1 is Go field-name JSON,
// {"Version":1,"Observations":[...]}. Writers merge under a sidecar flock and
// replace the file by atomic rename; readers take no lock.
type subscriptionUsageFile struct {
	Version      int
	Observations llm.SubscriptionObservations `json:",omitzero"`
}

const subscriptionUsageFileVersion = 1

// subscriptionUsageStore owns one background writer merging observations into
// path. Observe never touches the disk on the caller's goroutine. Read is
// lock-free (atomic rename) and reuses the cached observations while the file
// is the same one it last read.
type subscriptionUsageStore struct {
	path      string
	wake      chan struct{}
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once

	mu            sync.Mutex
	pending       llm.SubscriptionObservations
	closeDeadline time.Time

	problemMu   sync.Mutex
	lastProblem string

	readMu     sync.Mutex
	cachedInfo os.FileInfo
	cached     llm.SubscriptionObservations
}

// newSubscriptionUsageStore returns a store for path. An empty path is a safe
// no-op: Observe does nothing, Read returns nil, nil, and Close returns nil.
func newSubscriptionUsageStore(path string) *subscriptionUsageStore {
	s := &subscriptionUsageStore{path: path}
	if path == "" {
		return s
	}
	s.wake = make(chan struct{}, 1)
	s.stop = make(chan struct{})
	s.done = make(chan struct{})
	go s.writeLoop()
	return s
}

// Observe merges delta into the pending batch and wakes the writer without
// blocking. Observations after Close are ignored.
func (s *subscriptionUsageStore) Observe(delta llm.SubscriptionObservations) {
	if s == nil || s.path == "" || len(delta) == 0 {
		return
	}
	s.mu.Lock()
	if !s.closeDeadline.IsZero() {
		s.mu.Unlock()
		return
	}
	s.pending.Merge(delta.Clone())
	select {
	case s.wake <- struct{}{}:
	default:
	}
	s.mu.Unlock()
}

// Close stops the writer goroutine and flushes what is still pending so a
// fast-exiting child does not drop observations. A stalled peer must not
// prevent shutdown. The in-flight and final batches share one grace period
// for lock contention. Close is idempotent.
func (s *subscriptionUsageStore) Close() error {
	if s == nil || s.path == "" {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closeDeadline = time.Now().Add(500 * time.Millisecond)
		s.mu.Unlock()
		close(s.stop)
		<-s.done
		s.flush()
	})
	return nil
}

func (s *subscriptionUsageStore) writeLoop() {
	defer close(s.done)
	for {
		select {
		case <-s.wake:
			s.flush()
		case <-s.stop:
			return
		}
	}
}

// flush drains the pending batch and writes it. A failed write is reported
// and the batch dropped; the next observation starts a fresh batch.
func (s *subscriptionUsageStore) flush() {
	s.mu.Lock()
	batch := s.pending
	s.pending = nil
	s.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	if err := s.writeBatch(batch); err != nil {
		slog.Warn("subscription-usage.json could not be written", "path", s.path, "problem", err.Error())
	}
}

func (s *subscriptionUsageStore) writeBatch(batch llm.SubscriptionObservations) error {
	if err := makePrivateDirectory(filepath.Dir(s.path)); err != nil {
		return err
	}
	lock, err := openSubscriptionUsageLock(s.path + ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	for retry := time.Millisecond; ; retry = min(2*retry, 50*time.Millisecond) {
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			return err
		}
		s.mu.Lock()
		deadline := s.closeDeadline
		s.mu.Unlock()
		wait := retry
		if !deadline.IsZero() {
			wait = min(wait, time.Until(deadline))
			if wait <= 0 {
				return fmt.Errorf("timed out waiting for usage lock during shutdown: %w", err)
			}
		}
		time.Sleep(wait)
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)

	loaded, existed := s.loadExisting()
	merged := loaded.Clone()
	merged.Merge(batch)
	// Another writer already stored these exact observations.
	if existed && reflect.DeepEqual(loaded, merged) {
		return nil
	}
	return s.writeAtomic(merged)
}

// loadExisting reads the file under the write lock. A missing file is empty.
// A corrupt, unreadable or unsafe file is reported once per distinct problem
// and rebuilt from the batch by atomic rename.
func (s *subscriptionUsageStore) loadExisting() (llm.SubscriptionObservations, bool) {
	file, err := openSubscriptionUsageFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		s.noteProblem(err.Error())
		return nil, false
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		s.noteProblem(err.Error())
		return nil, false
	}
	observations, err := decodeSubscriptionUsage(data)
	if err != nil {
		s.noteProblem(err.Error())
		return nil, false
	}
	s.noteProblem("")
	return observations, true
}

func (s *subscriptionUsageStore) writeAtomic(observations llm.SubscriptionObservations) error {
	data, err := json.Marshal(subscriptionUsageFile{Version: subscriptionUsageFileVersion, Observations: observations.Clone()})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".subscription-usage-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	replaced := false
	defer func() {
		if !replaced {
			os.Remove(name)
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(name, s.path); err != nil {
		return err
	}
	replaced = true
	return nil
}

// Read returns the observations in path. A missing file is empty. The file is
// replaced by atomic rename, so reading takes no lock. Unchanged stat
// information (same file, modification time and size) returns the cached
// observations without reading the file again.
func (s *subscriptionUsageStore) Read() (llm.SubscriptionObservations, error) {
	if s == nil || s.path == "" {
		return nil, nil
	}
	// Lstat never follows a symlink, so a symlink path cannot hit the cache of
	// the file it points to.
	info, err := os.Lstat(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		s.clearCache()
		return nil, nil
	}
	if err != nil {
		s.noteProblem(err.Error())
		return nil, err
	}
	s.readMu.Lock()
	if s.cachedInfo != nil && os.SameFile(s.cachedInfo, info) &&
		s.cachedInfo.ModTime().Equal(info.ModTime()) && s.cachedInfo.Size() == info.Size() {
		cached := s.cached.Clone()
		s.readMu.Unlock()
		return cached, nil
	}
	s.readMu.Unlock()
	file, err := openSubscriptionUsageFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		s.clearCache()
		return nil, nil
	}
	if err != nil {
		s.noteProblem(err.Error())
		return nil, err
	}
	defer file.Close()
	// Cache the stat of the file actually read, so a rename between stat and
	// read can only cause a later re-read, never stale cached observations.
	if info, err = file.Stat(); err != nil {
		s.noteProblem(err.Error())
		return nil, err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		s.noteProblem(err.Error())
		return nil, err
	}
	observations, err := decodeSubscriptionUsage(data)
	if err != nil {
		s.noteProblem(err.Error())
		return nil, err
	}
	s.noteProblem("")
	s.readMu.Lock()
	s.cachedInfo, s.cached = info, observations.Clone()
	s.readMu.Unlock()
	return observations.Clone(), nil
}

func (s *subscriptionUsageStore) clearCache() {
	s.readMu.Lock()
	s.cachedInfo, s.cached = nil, nil
	s.readMu.Unlock()
}

// noteProblem reports an unreadable file once per distinct problem.
func (s *subscriptionUsageStore) noteProblem(problem string) {
	s.problemMu.Lock()
	changed := s.lastProblem != problem
	s.lastProblem = problem
	s.problemMu.Unlock()
	if changed && problem != "" {
		slog.Warn("subscription-usage.json unreadable", "path", s.path, "problem", problem)
	}
}

func decodeSubscriptionUsage(data []byte) (llm.SubscriptionObservations, error) {
	var file subscriptionUsageFile
	if err := json.Unmarshal(data, &file, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if file.Version != subscriptionUsageFileVersion {
		return nil, fmt.Errorf("Version %d is not supported (want %d)", file.Version, subscriptionUsageFileVersion)
	}
	return file.Observations, nil
}

// The lock file is never unlinked: removing it would let a later writer lock a
// new file while an earlier writer still holds the old inode.
func openSubscriptionUsageLock(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	return privateSubscriptionUsageFile(fd, path, "lock")
}

// openSubscriptionUsageFile opens one shared usage file for reading under the
// private-file conditions of privateLaunchFile: no symlink, a current-user
// regular file, one link, permissions 0600.
func openSubscriptionUsageFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return privateSubscriptionUsageFile(fd, path, "file")
}

// privateSubscriptionUsageFile verifies an opened descriptor and closes it on
// any violation.
func privateSubscriptionUsageFile(fd int, path, kind string) (*os.File, error) {
	file := os.NewFile(uintptr(fd), path)
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		file.Close()
		return nil, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG || info.Uid != uint32(os.Geteuid()) ||
		info.Nlink != 1 || info.Mode&0777 != 0600 {
		file.Close()
		return nil, fmt.Errorf("unsafe subscription usage %s %s; a current-user regular file with permissions 0600 is required", kind, path)
	}
	return file, nil
}

type launcherSubscriptionKey struct{}

// The TUI invokes this only after a successful subscription CLI login.
// Existing session records and token accounting stay intact.
func recordSubscriptionLogin(path, cli string, at time.Time) {
	if path == "" {
		return
	}
	var provider string
	switch cli {
	case "codex":
		provider = "openai-codex"
	case "claude":
		provider = "claude"
	case "copilot":
		provider = "github-copilot"
	default:
		return
	}
	store := newSubscriptionUsageStore(path)
	defer store.Close()
	store.Observe(llm.SubscriptionObservations{{Provider: provider, ObservedAt: at, LoginBoundary: true}})
}
