//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"golang.org/x/sys/unix"
)

// mobileAPNsTokenLifetime is how long one provider JWT is reused; Apple
// accepts a token for at most one hour.
const mobileAPNsTokenLifetime = 45 * 60

// mobileAPNsRequestLimit is the timeout of one POST; tests replace limit.
const mobileAPNsRequestLimit = 10 * time.Second

// mobileAPNsReplyLimit is how much of an APNs reply is read.
const mobileAPNsReplyLimit = 4 << 10

// mobileAPNsSigner signs the provider JWTs of APNs and keeps the last one.
type mobileAPNsSigner struct {
	keyID, teamID string
	key           *ecdsa.PrivateKey
	now           func() time.Time // tests replace it
	mu            sync.Mutex
	token         string
	issued        int64 // Unix seconds of the wall clock
}

// newMobileAPNsSigner builds the signer of one key.
func newMobileAPNsSigner(keyID, teamID string, key *ecdsa.PrivateKey) *mobileAPNsSigner {
	return &mobileAPNsSigner{keyID: keyID, teamID: teamID, key: key, now: time.Now}
}

// provider returns the cached JWT while it is under 45 minutes old by the wall
// clock, and signs a new one otherwise. Unix seconds, never time.Since: the
// monotonic clock stops while macOS sleeps.
func (s *mobileAPNsSigner) provider() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.token != "" {
		if age := now.Unix() - s.issued; 0 <= age && age < mobileAPNsTokenLifetime {
			return s.token, nil
		}
	}
	jwt, err := s.sign(now)
	if err != nil {
		return "", err
	}
	s.token, s.issued = jwt, now.Unix()
	return jwt, nil
}

// discard drops the cache only while it still holds token.
func (s *mobileAPNsSigner) discard(token string) {
	s.mu.Lock()
	if s.token == token {
		s.token = ""
	}
	s.mu.Unlock()
}

// mobileAPNsHeader and mobileAPNsClaims are the JWT parts of APNs.
type mobileAPNsHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type mobileAPNsClaims struct {
	Iss string `json:"iss"`
	Iat int64  `json:"iat"`
}

// sign builds one ES256 provider JWT.
func (s *mobileAPNsSigner) sign(now time.Time) (string, error) {
	header, err := json.Marshal(mobileAPNsHeader{Alg: "ES256", Kid: s.keyID})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(mobileAPNsClaims{Iss: s.teamID, Iat: now.Unix()})
	if err != nil {
		return "", err
	}
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	r, sValue, err := ecdsa.Sign(rand.Reader, s.key, digest[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(mobileAPNsSignature(r, sValue)), nil
}

// mobileAPNsSignature writes r and s as two 32-byte big-endian fields: the
// raw 64-byte ES256 signature of a JWT.
func mobileAPNsSignature(r, s *big.Int) []byte {
	raw := make([]byte, 64)
	r.FillBytes(raw[:32])
	s.FillBytes(raw[32:])
	return raw
}

// mobileAPNs is the sender of push notifications: one worker watches the
// notifier and posts each event to the devices holding a push token.
type mobileAPNs struct {
	bridge *mobileBridge
	auth   mobileAuth
	signer *mobileAPNsSigner
	client *http.Client      // tests replace
	urls   map[string]string // environment -> base URL; tests replace
	limit  time.Duration     // one request, 10 s; tests replace

	changed chan struct{} // cap 1: tells the worker that events was replaced
	worker  sync.WaitGroup
	lock    *os.File

	mu      sync.Mutex
	closed  bool
	events  <-chan mobilePushEvent
	release func()
}

// newMobileAPNs builds the sender with the Apple hosts and one shared client
// that keeps HTTP/2 connections alive and never follows a redirect.
func newMobileAPNs(b *mobileBridge, auth mobileAuth, signer *mobileAPNsSigner) *mobileAPNs {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = true
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &mobileAPNs{
		bridge: b,
		auth:   auth,
		signer: signer,
		client: client,
		urls: map[string]string{
			"sandbox":    "https://api.sandbox.push.apple.com",
			"production": "https://api.push.apple.com",
		},
		limit:   mobileAPNsRequestLimit,
		changed: make(chan struct{}, 1),
	}
}

// startAPNs takes the per-home lock and starts the one sender. A bridge that
// does not get the lock keeps running without push notifications.
func (b *mobileBridge) startAPNs(a *mobileAPNs) {
	lock, err := mobileLockAPNs(b.home)
	if err != nil {
		fmt.Fprintf(b.output, "警告: このブリッジからはプッシュ通知を送りません: %v\n", err)
		return
	}
	a.mu.Lock()
	a.lock = lock
	b.apns = a
	a.mu.Unlock()
	a.worker.Go(func() { a.work(b.ctx) })
	a.syncWatcher()
}

// syncWatcher is the only place that acquires or releases the push
// subscription besides close. Reading the state under the lock makes the last
// caller decide on the newest state.
func (a *mobileAPNs) syncWatcher() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	state, err := a.auth.mobileReadState()
	if err != nil {
		a.mu.Unlock()
		fmt.Fprintf(a.bridge.output, "mobile: reading the state for push notifications failed: %v\n", err)
		return
	}
	wanted := false
	for _, device := range state.Devices {
		if device.PushToken != nil {
			wanted = true
			break
		}
	}
	var release func()
	switch {
	case wanted && a.release == nil:
		a.events, a.release = a.bridge.notify.acquirePush()
	case !wanted && a.release != nil:
		release, a.events, a.release = a.release, nil, nil
	}
	a.mu.Unlock()
	select {
	case a.changed <- struct{}{}:
	default:
	}
	// release waits for the watch to end, so never under a.mu.
	if release != nil {
		release()
	}
}

// work is the one worker loop. A nil events channel blocks, which is fine.
func (a *mobileAPNs) work(ctx context.Context) {
	for {
		a.mu.Lock()
		events, closed := a.events, a.closed
		a.mu.Unlock()
		if closed {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-a.changed:
		case event := <-events:
			a.deliver(ctx, event)
		}
	}
}

// mobileAPNsTarget is one device a notification goes to.
type mobileAPNsTarget struct {
	id    string
	token mobilePushToken
}

// The payload of a push notification: a fixed body text and the session ID,
// never the conversation.
type mobileAPNsAlert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type mobileAPNsAPS struct {
	Alert mobileAPNsAlert `json:"alert"`
	Sound string          `json:"sound"`
}

type mobileAPNsPayload struct {
	APS     mobileAPNsAPS `json:"aps"`
	Session string        `json:"session"`
}

// deliver sends one event to every device that currently holds a push token.
func (a *mobileAPNs) deliver(ctx context.Context, event mobilePushEvent) {
	state, err := a.auth.mobileReadState()
	if err != nil {
		fmt.Fprintf(a.bridge.output, "mobile: reading the state for push notifications failed: %v\n", err)
		return
	}
	var targets []mobileAPNsTarget
	for _, device := range state.Devices {
		token := device.PushToken
		if token == nil {
			continue
		}
		if _, ok := a.urls[token.Environment]; !ok {
			continue
		}
		duplicate := false
		for _, existing := range targets {
			if existing.token.same(*token) {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		targets = append(targets, mobileAPNsTarget{id: device.ID, token: *token})
	}
	title := tui.SafeText(event.SessionName)
	if strings.TrimSpace(title) == "" {
		title = event.Session
	}
	payload, err := json.Marshal(mobileAPNsPayload{
		APS:     mobileAPNsAPS{Alert: mobileAPNsAlert{Title: title, Body: event.Body}, Sound: "default"},
		Session: event.Session,
	})
	if err != nil {
		fmt.Fprintf(a.bridge.output, "mobile: encoding a push notification failed: %v\n", err)
		a.syncWatcher()
		return
	}
	for index, target := range targets {
		if ctx.Err() != nil {
			break
		}
		if index > 0 {
			// revoke runs in another process and earlier sends may have
			// taken seconds: skip a device that lost its token meanwhile.
			current, err := a.auth.mobileReadState()
			if err != nil {
				fmt.Fprintf(a.bridge.output, "mobile: reading the state for push notifications failed: %v\n", err)
				break
			}
			held := false
			for _, device := range current.Devices {
				if device.PushToken != nil && device.PushToken.same(target.token) {
					held = true
					break
				}
			}
			if !held {
				continue
			}
		}
		a.push(ctx, target, payload)
	}
	a.syncWatcher()
}

// mobileAPNsReply is what the sender reads from an APNs answer.
type mobileAPNsReply struct {
	Status    int
	Reason    string
	Timestamp int64
}

// push posts one notification to one device, with one retry for an expired
// provider token.
func (a *mobileAPNs) push(ctx context.Context, target mobileAPNsTarget, payload []byte) {
	for attempt := 0; attempt < 2; attempt++ {
		jwt, err := a.signer.provider()
		if err != nil {
			a.logFailure(target.id, mobileAPNsSafeError(err, target.token.Token))
			return
		}
		reply, err := a.post(ctx, target, jwt, payload)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			// After sleep or a network change the kept connection may be dead.
			// Drop it, so that the next notification dials a new one.
			a.client.CloseIdleConnections()
			a.logFailure(target.id, mobileAPNsSafeError(err, target.token.Token, jwt))
			return
		}
		if reply.Status == http.StatusOK {
			return
		}
		switch {
		case reply.Status == http.StatusForbidden && reply.Reason == "ExpiredProviderToken" && attempt == 0:
			a.signer.discard(jwt)
			continue
		case reply.Status == http.StatusGone:
			a.forget(target, reply.Reason, reply.Timestamp)
			return
		case reply.Status == http.StatusBadRequest && (reply.Reason == "BadDeviceToken" || reply.Reason == "DeviceTokenNotForTopic"):
			a.forget(target, reply.Reason, 0)
			return
		default:
			a.logFailure(target.id, fmt.Sprintf("APNs answered %d (%s)",
				reply.Status, mobileAPNsReason(reply.Reason, target.token.Token, jwt)))
			return
		}
	}
}

// post sends one request to APNs and reads at most 4 KiB of its reply.
func (a *mobileAPNs) post(ctx context.Context, target mobileAPNsTarget, jwt string, payload []byte) (mobileAPNsReply, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, a.limit)
	defer cancel()
	base := a.urls[target.token.Environment]
	request, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, base+"/3/device/"+target.token.Token, bytes.NewReader(payload))
	if err != nil {
		return mobileAPNsReply{}, err
	}
	request.Header.Set("Authorization", "bearer "+jwt)
	request.Header.Set("apns-topic", target.token.BundleID)
	request.Header.Set("apns-push-type", "alert")
	request.Header.Set("apns-priority", "10")
	request.Header.Set("Content-Type", "application/json")
	response, err := a.client.Do(request)
	if err != nil {
		return mobileAPNsReply{}, err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, mobileAPNsReplyLimit))
	var body struct {
		Reason    string `json:"reason"`
		Timestamp int64  `json:"timestamp"`
	}
	// A reply that is not the expected JSON is read as empty: the status is
	// all the sender needs then.
	_ = json.Unmarshal(data, &body)
	return mobileAPNsReply{Status: response.StatusCode, Reason: body.Reason, Timestamp: body.Timestamp}, nil
}

// forget removes the push token of every device holding target's registration.
// A zero timestamp removes it whatever its age; 410 carries the time up to
// which APNs accepted the token.
func (a *mobileAPNs) forget(target mobileAPNsTarget, reason string, timestamp int64) {
	var removed []string
	err := a.auth.mobileUpdateState(func(state *mobileState) error {
		for index := range state.Devices {
			device := &state.Devices[index]
			token := device.PushToken
			if token == nil || !token.same(target.token) {
				continue
			}
			if timestamp != 0 && token.RegisteredAt > timestamp {
				continue
			}
			device.PushToken = nil
			removed = append(removed, device.ID)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(a.bridge.output, "mobile: forgetting a push token failed: %v\n", err)
		removed = nil
	}
	for _, id := range removed {
		fmt.Fprintf(a.bridge.output, "mobile: removed the push token of device %s: %s\n", id, mobileAPNsReason(reason, target.token.Token))
	}
	a.syncWatcher()
}

// logFailure is the one log line of a failed send.
func (a *mobileAPNs) logFailure(id, reason string) {
	fmt.Fprintf(a.bridge.output, "mobile: sending a push notification to device %s failed: %s\n", id, reason)
}

// mobileAPNsSafeError drops the URL net/http wraps around a request failure
// (its text holds the device token) and hides every secret left in the text.
func mobileAPNsSafeError(err error, secrets ...string) string {
	for {
		var urlErr *url.Error
		if !errors.As(err, &urlErr) || urlErr.Err == nil {
			break
		}
		err = urlErr.Err
	}
	return mobileAPNsSafeText(err.Error(), secrets...)
}

// mobileAPNsSafeText replaces every non-empty secret in text by "[hidden]".
func mobileAPNsSafeText(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[hidden]")
		}
	}
	return text
}

// mobileAPNsReason prints a reply reason only when it is 1-64 ASCII letters
// and hides secrets in it.
func mobileAPNsReason(reason string, secrets ...string) string {
	if len(reason) < 1 || len(reason) > 64 {
		return "unknown reason"
	}
	for index := 0; index < len(reason); index++ {
		character := reason[index]
		if !(character >= 'A' && character <= 'Z' || character >= 'a' && character <= 'z') {
			return "unknown reason"
		}
	}
	return mobileAPNsSafeText(reason, secrets...)
}

// close stops the worker and releases the lock. Calling it twice is safe.
func (a *mobileAPNs) close() {
	a.mu.Lock()
	a.closed = true
	release := a.release
	a.events, a.release = nil, nil
	lock := a.lock
	a.lock = nil
	a.mu.Unlock()
	// Wake the worker even when ctx is not done yet: with events cleared a
	// nil channel would otherwise block the select and Wait forever.
	select {
	case a.changed <- struct{}{}:
	default:
	}
	if release != nil {
		release()
	}
	a.worker.Wait()
	a.client.CloseIdleConnections()
	if lock != nil {
		_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		_ = lock.Close()
	}
}
