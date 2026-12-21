//go:build linux || darwin

package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"
)

// mobileGuard checks the device token of every request before the bridge routes
// it (8.1). Only /pair is answered without a token.
type mobileGuard struct {
	auth   mobileAuth
	bridge *mobileBridge
	output io.Writer
}

// ServeHTTP answers /pair itself and wraps every other route (8.1).
// Streams are also checked after opening. An unknown path is checked
// as well, so that a caller without a token cannot learn the routes (8.1).
func (g mobileGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/pair" {
		mobileServePair(w, r, g.auth, g.output)
		return
	}
	device, ok, err := g.auth.mobileAuthenticate(r.Header.Get("Authorization"))
	if err != nil {
		// The reason stays on the output and the token never does (8.2).
		fmt.Fprintf(g.output, "mobile: authenticating the device failed: %v\n", err)
		status, reply := mobileErrorReplyFor(err)
		mobileReply(w, g.output, status, reply)
		return
	}
	if !ok {
		status, reply := mobileErrorReplyFor(mobileFail("unauthorized", nil))
		mobileReply(w, g.output, status, reply)
		return
	}
	key := mobileDeviceRef{device.ID, device.TokenHash}
	ctx := context.WithValue(r.Context(), mobileDeviceContext{}, key)
	ctx = context.WithValue(ctx, mobileGuardKey{}, &g)
	if r.Method == http.MethodGet && (r.URL.Path == "/notifications" || strings.HasSuffix(r.URL.Path, "/stream") || strings.HasSuffix(r.URL.Path, "/orchestration")) {
		var release func()
		ctx, release = g.bridge.streams.attach(ctx, &g, key)
		defer release()
	}
	g.bridge.ServeHTTP(w, r.WithContext(ctx))
}

// Use the pairing as well as the short public ID. Reusing a revoked ID must
// never recover another pairing's draft or permissions picker.
type mobileDeviceRef struct{ id, hash string }
type mobileDeviceContext struct{}
type mobileGuardKey struct{}

func mobileRequestDevice(ctx context.Context) mobileDeviceRef {
	key, _ := ctx.Value(mobileDeviceContext{}).(mobileDeviceRef)
	return key
}

// Revoke runs in a separate CLI process. Share one check across all connected
// clients, stream endpoints and offline drafts. Stop when none are left.
type mobileDeviceStreams struct {
	mu      sync.Mutex
	active  map[*mobileDeviceStream]struct{}
	pending map[mobileDevicePending]struct{}
	stop    chan struct{}
}

type mobileDeviceStream struct {
	key    mobileDeviceRef
	cancel context.CancelFunc
}

type mobileDevicePending struct {
	key  mobileDeviceRef
	view *mobileView
}

// Track a draft or picker even if the phone disconnects before the operator
// revokes it. Only paired requests go through the guard.
func mobileTrackPending(ctx context.Context, view *mobileView) {
	g, _ := ctx.Value(mobileGuardKey{}).(*mobileGuard)
	if g == nil {
		return
	}
	s := &g.bridge.streams
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startLocked(g)
	s.pending[mobileDevicePending{mobileRequestDevice(ctx), view}] = struct{}{}
}

func (s *mobileDeviceStreams) startLocked(g *mobileGuard) {
	if s.stop != nil {
		return
	}
	s.active = make(map[*mobileDeviceStream]struct{})
	s.pending = make(map[mobileDevicePending]struct{})
	s.stop = make(chan struct{})
	go s.watch(g.bridge.ctx, g.auth, s.stop)
}

func (s *mobileDeviceStreams) stopIdleLocked() {
	if s.stop != nil && len(s.active) == 0 && len(s.pending) == 0 {
		close(s.stop)
		s.stop = nil
	}
}

func (s *mobileDeviceStreams) attach(parent context.Context, g *mobileGuard, key mobileDeviceRef) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	stream := &mobileDeviceStream{key, cancel}
	s.mu.Lock()
	s.startLocked(g)
	s.active[stream] = struct{}{}
	s.mu.Unlock()
	return ctx, func() {
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active, stream)
		s.stopIdleLocked()
	}
}

func (s *mobileDeviceStreams) watch(ctx context.Context, auth mobileAuth, stop <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
		}
		// Consider only entries that predate this read: a client may have
		// paired concurrently while devices.json was being replaced.
		s.mu.Lock()
		if stop != s.stop {
			s.mu.Unlock()
			return
		}
		streams, pending := maps.Clone(s.active), maps.Clone(s.pending)
		s.mu.Unlock()
		state, err := auth.mobileReadState()
		paired := make(map[mobileDeviceRef]bool, len(state.Devices))
		for _, device := range state.Devices {
			paired[mobileDeviceRef{device.ID, device.TokenHash}] = true
		}
		for stream := range streams {
			if err != nil || !paired[stream.key] {
				stream.cancel()
			}
		}
		// Fail closed on a read error, but do not discard drafts because
		// of a transient file error. Clear them on confirmed revocation.
		s.mu.Lock()
		if s.stop == stop {
			for item := range pending {
				if !item.view.devicePending(item.key, err == nil && !paired[item.key]) {
					delete(s.pending, item)
				}
			}
			s.stopIdleLocked()
		}
		s.mu.Unlock()
	}
}
