//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// mobileTestOutput keeps what runMobile writes until the test reads it. A
// bytes.Buffer read and written at the same time fails under -race.
type mobileTestOutput struct {
	mu     sync.Mutex
	buffer bytes.Buffer
	wrote  chan struct{}
}

func newMobileTestOutput() *mobileTestOutput {
	return &mobileTestOutput{wrote: make(chan struct{}, 1)}
}

func (o *mobileTestOutput) Write(data []byte) (int, error) {
	o.mu.Lock()
	written, err := o.buffer.Write(data)
	o.mu.Unlock()
	select {
	case o.wrote <- struct{}{}:
	default:
	}
	return written, err
}

// mobileTestLine waits for a complete line that starts with prefix.
func (o *mobileTestOutput) mobileTestLine(prefix string) (string, error) {
	deadline := time.After(30 * time.Second)
	for {
		if line, ok := o.mobileTestFind(prefix); ok {
			return line, nil
		}
		select {
		case <-o.wrote:
		case <-deadline:
			o.mu.Lock()
			text := o.buffer.String()
			o.mu.Unlock()
			return "", fmt.Errorf("output %q has no complete %q line", text, prefix)
		}
	}
}

// mobileTestFind reports a complete line that starts with prefix. An unfinished
// last line is not a line yet, so a partly written address cannot be read.
func (o *mobileTestOutput) mobileTestFind(prefix string) (string, bool) {
	o.mu.Lock()
	text := o.buffer.String()
	o.mu.Unlock()
	lines := strings.Split(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, prefix) {
			return line, true
		}
	}
	return "", false
}

// mobileTestBridge is a bridge that runMobile serves in the background.
type mobileTestBridge struct {
	baseURL string
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
}

// mobileTestStartBridge starts runMobile and waits for its address line.
func mobileTestStartBridge(t *testing.T, args ...string) *mobileTestBridge {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	output := newMobileTestOutput()
	bridge := &mobileTestBridge{cancel: cancel, done: make(chan struct{})}
	go func() {
		bridge.err = runMobile(ctx, args, output)
		close(bridge.done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-bridge.done:
		case <-time.After(30 * time.Second):
			t.Errorf("runMobile did not return after the context was canceled")
		}
	})
	line, err := output.mobileTestLine("listening on ")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(strings.TrimPrefix(line, "listening on "))
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" {
		t.Fatalf("address line %q is not an http URL", line)
	}
	bridge.baseURL = parsed.String()
	return bridge
}

// mobileTestStop cancels the bridge and returns what runMobile returned.
func (b *mobileTestBridge) mobileTestStop(t *testing.T) error {
	t.Helper()
	b.cancel()
	select {
	case <-b.done:
		return b.err
	case <-time.After(30 * time.Second):
		t.Fatalf("runMobile did not return after the context was canceled")
		return nil
	}
}

// mobileTestGet performs an authorized GET against a running bridge (14.1).
func mobileTestGet(t *testing.T, baseURL, path, token string) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("GET %s body: %v", path, err)
	}
	return response, body
}

// mobileTestErrorBody decodes a body of the 4.3 error shape.
func mobileTestErrorBody(t *testing.T, body []byte) map[string]string {
	t.Helper()
	var decoded map[string]string
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("error body %q: %v", body, err)
	}
	if keys := slices.Sorted(maps.Keys(decoded)); !slices.Equal(keys, []string{"error", "message"}) {
		t.Errorf("error body keys = %v, want [error message]", keys)
	}
	return decoded
}

// mobileTestSessions decodes the sessions of a listing body.
func mobileTestSessions(t *testing.T, body []byte) []map[string]string {
	t.Helper()
	var listing struct {
		Sessions []map[string]string `json:"sessions"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	return listing.Sessions
}

// H1: GET /sessions returns the 6.1 view of the ledger, newest first.
func TestMobileHTTPH1ListsSessions(t *testing.T) {
	home := mobileTestHome(t)
	workspace := mobileTestWorkspace(t, home, "project")
	key := mobileTestRepo(t, home, workspace, "default")
	state := mobileTestStateDirectory(t, home, key)
	older := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	// The sub-second part must not reach the body: 6.1 keeps the time to
	// whole seconds, so a format with fractional seconds fails below.
	newer := time.Date(2026, 11, 15, 3, 21, 45, 123456789, time.UTC)
	mobileTestSession(t, state, "older", older)
	mobileTestSession(t, state, "newer", newer)

	token, _ := mobileTestDevice(t, home)
	handler := newMobileHandler(home, io.Discard)
	recorder := mobileTestGuardRequest(t, handler, http.MethodGet, "/sessions", token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
		t.Errorf("Content-Type = %q, want %q", contentType, "application/json")
	}
	sessions := mobileTestSessions(t, recorder.Body.Bytes())
	want := []map[string]string{
		{"id": key + ".newer", "name": "newer", "workspace": workspace, "instance": "default", "updatedAt": "2026-11-15T03:21:45Z"},
		{"id": key + ".older", "name": "older", "workspace": workspace, "instance": "default", "updatedAt": "2026-11-15T03:00:00Z"},
	}
	if len(sessions) != len(want) {
		t.Fatalf("sessions = %#v, want %#v", sessions, want)
	}
	wantKeys := []string{"id", "instance", "name", "updatedAt", "workspace"}
	for index, view := range want {
		entry := sessions[index]
		if keys := slices.Sorted(maps.Keys(entry)); !slices.Equal(keys, wantKeys) {
			t.Errorf("session %d keys = %v, want %v", index, keys, wantKeys)
		}
		if !maps.Equal(entry, view) {
			t.Errorf("session %d = %#v, want %#v", index, entry, view)
		}
	}
}

// H2: a home without a kit answers with an empty array, never null.
func TestMobileHTTPH2ReturnsEmptyArray(t *testing.T) {
	home := mobileTestHome(t)
	token, _ := mobileTestDevice(t, home)
	handler := newMobileHandler(home, io.Discard)
	recorder := mobileTestGuardRequest(t, handler, http.MethodGet, "/sessions", token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var listing struct {
		Sessions jsontext.Value `json:"sessions"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listing); err != nil {
		t.Fatalf("body %q: %v", recorder.Body.String(), err)
	}
	if got := strings.TrimSpace(string(listing.Sessions)); got != "[]" {
		t.Errorf("sessions = %q, want %q", got, "[]")
	}
}

// H3: wrong methods and unknown paths answer with the 4.3 error shape.
func TestMobileHTTPH3RejectsWrongMethodAndPath(t *testing.T) {
	home := mobileTestHome(t)
	token, _ := mobileTestDevice(t, home)
	handler := newMobileHandler(home, io.Discard)

	t.Run("wrong method", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, handler, http.MethodPost, "/sessions", token)
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Errorf("status = %d, want %d", recorder.Code, http.StatusMethodNotAllowed)
		}
		if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
			t.Errorf("Content-Type = %q, want %q", contentType, "application/json")
		}
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if body["error"] != "method_not_allowed" {
			t.Errorf("error = %q, want %q", body["error"], "method_not_allowed")
		}
		if body["message"] == "" {
			t.Error("message is empty, want a message")
		}
	})

	t.Run("unknown path", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, handler, http.MethodGet, "/other", token)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("status = %d, want %d", recorder.Code, http.StatusNotFound)
		}
		if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
			t.Errorf("Content-Type = %q, want %q", contentType, "application/json")
		}
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		want := map[string]string{"error": "not_found", "message": "この経路はありません"}
		if !maps.Equal(body, want) {
			t.Errorf("body = %#v, want %#v", body, want)
		}
	})
}

// H4: every response, including an error, carries Cache-Control: no-store.
func TestMobileHTTPH4DisablesCaching(t *testing.T) {
	home, _, key := mobileTestBindingHome(t)
	state := mobileTestStateDirectory(t, home, key)
	mobileTestSession(t, state, "cached", time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC))
	token, _ := mobileTestDevice(t, home)
	handler := newMobileHandler(home, io.Discard)

	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, "/sessions"},
		{http.MethodGet, "/other"},
	} {
		recorder := mobileTestGuardRequest(t, handler, probe.method, probe.path, token)
		if cache := recorder.Header().Get("Cache-Control"); cache != "no-store" {
			t.Errorf("%s %s Cache-Control = %q, want %q", probe.method, probe.path, cache, "no-store")
		}
	}
}

// H5: positional arguments are rejected.
func TestMobileHTTPH5RejectsPositionalArguments(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("HOME", home)

	// {"pair"} は消した: 6.4 で pair がコマンドになった（コマンドの使い方の誤りは T18 が見る）。
	for _, args := range [][]string{{"--port", "0", "pair"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			if err := runMobile(t.Context(), args, io.Discard); err == nil {
				t.Errorf("runMobile(%q) = nil, want an error", args)
			}
		})
	}
}

// H6: --port 0 announces the real address, serves GET /sessions there and ends
// without an error once the context is canceled.
func TestMobileHTTPH6ServesOnAnnouncedAddress(t *testing.T) {
	home, workspace, key := mobileTestBindingHome(t)
	state := mobileTestStateDirectory(t, home, key)
	when := time.Date(2026, 11, 15, 3, 21, 45, 0, time.UTC)
	mobileTestSession(t, state, "live", when)
	t.Setenv("HOME", home)

	token, _ := mobileTestDevice(t, home)
	bridge := mobileTestStartBridge(t, "--port", "0")

	response, body := mobileTestGet(t, bridge.baseURL, "/sessions", token)
	if response.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if contentType := response.Header.Get("Content-Type"); contentType != "application/json" {
		t.Errorf("Content-Type = %q, want %q", contentType, "application/json")
	}
	want := []map[string]string{
		{"id": key + ".live", "name": "live", "workspace": workspace, "instance": "default", "updatedAt": when.UTC().Format(time.RFC3339)},
	}
	if sessions := mobileTestSessions(t, body); !slices.EqualFunc(sessions, want, maps.Equal) {
		t.Errorf("sessions = %#v, want %#v", sessions, want)
	}

	if err := bridge.mobileTestStop(t); err != nil {
		t.Errorf("runMobile returned %v, want nil", err)
	}
}

// H7: a busy port ends the command with an error.
func TestMobileHTTPH7RejectsBusyPort(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("HOME", home)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("address = %T, want *net.TCPAddr", listener.Addr())
	}
	port := strconv.Itoa(address.Port)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runMobile(ctx, []string{"--port", port}, io.Discard) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("runMobile on the busy port %s = nil, want an error", port)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("runMobile on the busy port %s did not return", port)
	}
}

// H8: the bridge listens on 127.0.0.1 only and stops without an error.
func TestMobileHTTPH8ListensOnLoopbackOnly(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("HOME", home)

	bridge := mobileTestStartBridge(t, "--port", "0")
	parsed, err := url.Parse(bridge.baseURL)
	if err != nil {
		t.Fatalf("address %q: %v", bridge.baseURL, err)
	}
	host, port, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatalf("address %q: %v", bridge.baseURL, err)
	}
	if host != "127.0.0.1" {
		t.Errorf("host = %q, want %q", host, "127.0.0.1")
	}
	if number, err := strconv.Atoi(port); err != nil || number == 0 {
		t.Errorf("port = %q, want the port chosen by the OS", port)
	}
	if err := bridge.mobileTestStop(t); err != nil {
		t.Errorf("runMobile returned %v, want nil", err)
	}
}

// mobileTestT13Rand hands out a fixed pattern again and again, so the code and
// the token of a test are known before it makes them (10, 14.1).
type mobileTestT13Rand struct {
	pattern []byte
	next    int
}

func (r *mobileTestT13Rand) Read(p []byte) (int, error) {
	for index := range p {
		p[index] = r.pattern[r.next%len(r.pattern)]
		r.next++
	}
	return len(p), nil
}

// mobileTestT13Absent fails when text carries any of the values. The message
// names the place only, so a failing log holds no code and no token (T13).
func mobileTestT13Absent(t *testing.T, where, text string, values ...string) {
	t.Helper()
	for _, value := range values {
		if strings.Contains(text, value) {
			t.Errorf("%s carries a pairing code or a device token", where)
		}
	}
}

// mobileTestT13Pair sends POST /pair with body through handler.
func mobileTestT13Pair(t *testing.T, handler http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/pair", strings.NewReader(body)))
	return recorder
}

// mobileTestT13PairFailure checks the status and the error of a failed POST
// /pair (7.2).
func mobileTestT13PairFailure(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if recorder.Code != status {
		t.Errorf("POST /pair status = %d, want %d", recorder.Code, status)
	}
	if body := mobileTestErrorBody(t, recorder.Body.Bytes()); body["error"] != code {
		t.Errorf("POST /pair error = %q, want %q", body["error"], code)
	}
}

// T13 (6.1, 6.3, 7.2, 10, 8.2): no reply and no output carries a pairing code
// or a device token. The token goes to the token field of a successful POST
// /pair only, and mobile pair prints the code for the phone only (6.1).
func TestMobileTokenT13KeepsCodesAndTokensOut(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 40, 12, 0, time.UTC)
	firstPattern := []byte{0x01, 0x23, 0x45, 0x67, 0x89}
	secondPattern := []byte{0xfe, 0xdc, 0xba, 0x98, 0x76}
	tokenPattern := []byte{
		0x13, 0x57, 0x9b, 0xdf, 0x24, 0x68, 0xac, 0xe0,
		0x35, 0x79, 0xbd, 0xf1, 0x46, 0x8a, 0xce, 0x02,
		0x57, 0x9b, 0xdf, 0x13, 0x68, 0xac, 0xe0, 0x24,
		0x79, 0xbd, 0xf1, 0x35, 0x8a, 0xce, 0x02, 0x46,
	}
	firstCode, err := mobileAuth{rand: &mobileTestT13Rand{pattern: firstPattern}}.mobilePairCode()
	if err != nil {
		t.Fatalf("building the first code: %v", err)
	}
	secondCode, err := mobileAuth{rand: &mobileTestT13Rand{pattern: secondPattern}}.mobilePairCode()
	if err != nil {
		t.Fatalf("building the second code: %v", err)
	}
	token, err := mobileAuth{rand: &mobileTestT13Rand{pattern: tokenPattern}}.mobileToken()
	if err != nil {
		t.Fatalf("building the token: %v", err)
	}
	codes := []string{firstCode, mobilePairDisplay(firstCode), secondCode, mobilePairDisplay(secondCode)}
	// The values T13 looks for: the code in both forms and the token.
	secrets := append([]string{token}, codes...)

	home := mobileTestHome(t)
	mobileTestPairNoTailscale(t)
	pairAuth := mobileAuthFor(home)
	pairAuth.now = func() time.Time { return now }
	pairAuth.rand = &mobileTestT13Rand{pattern: firstPattern}
	var pairOutput strings.Builder
	if err = mobileRunPair(pairAuth, "", &pairOutput); err != nil {
		t.Fatalf("mobile pair: %v", err)
	}
	// 6.1 prints the code for the phone, and nothing else of T13 goes here.
	if !strings.Contains(pairOutput.String(), mobilePairDisplay(firstCode)) {
		t.Error("the output of mobile pair has no code, want the code of 6.1")
	}
	mobileTestT13Absent(t, "the output of mobile pair", pairOutput.String(), token)

	guardNow := now
	guardAuth := mobileAuthFor(home)
	guardAuth.now = func() time.Time { return guardNow }
	guardAuth.rand = &mobileTestT13Rand{pattern: tokenPattern}
	var bridgeOutput strings.Builder
	guard := mobileGuard{auth: guardAuth, bridge: newMobileBridge(home, &bridgeOutput), output: &bridgeOutput}
	t.Cleanup(guard.bridge.close)

	// The one place a token goes: the token field of a successful POST /pair.
	recorder := mobileTestT13Pair(t, guard, `{"code":"`+firstCode+`"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("POST /pair status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var paired mobilePairReply
	if err = json.Unmarshal(recorder.Body.Bytes(), &paired); err != nil {
		t.Fatalf("POST /pair body: %v", err)
	}
	if paired.Token != token {
		t.Error("the token of POST /pair is not the token of the fixed randomness")
	}
	if got := strings.Count(recorder.Body.String(), token); got != 1 {
		t.Errorf("the successful POST /pair carries the token %d times, want once", got)
	}
	mobileTestT13Absent(t, "the successful POST /pair", recorder.Body.String(), codes...)

	// A used-up code and an expired code are both 401 (7.2).
	recorder = mobileTestT13Pair(t, guard, `{"code":"`+firstCode+`"}`)
	mobileTestT13PairFailure(t, recorder, http.StatusUnauthorized, "pair_failed")
	mobileTestT13Absent(t, "the POST /pair with a used code", recorder.Body.String(), secrets...)

	pairAuth.rand = &mobileTestT13Rand{pattern: secondPattern}
	var secondPairOutput strings.Builder
	if err = mobileRunPair(pairAuth, "", &secondPairOutput); err != nil {
		t.Fatalf("the second mobile pair: %v", err)
	}
	if !strings.Contains(secondPairOutput.String(), mobilePairDisplay(secondCode)) {
		t.Error("the output of the second mobile pair has no code, want the code of 6.1")
	}
	mobileTestT13Absent(t, "the output of the second mobile pair", secondPairOutput.String(), token)

	guardNow = now.Add(11 * time.Minute)
	recorder = mobileTestT13Pair(t, guard, `{"code":"`+secondCode+`"}`)
	mobileTestT13PairFailure(t, recorder, http.StatusUnauthorized, "pair_failed")
	mobileTestT13Absent(t, "the POST /pair with an expired code", recorder.Body.String(), secrets...)
	guardNow = now

	// A body without a code is 400 (7.1).
	recorder = mobileTestT13Pair(t, guard, `{"name":"iPhone"}`)
	mobileTestT13PairFailure(t, recorder, http.StatusBadRequest, "invalid_input")
	mobileTestT13Absent(t, "the POST /pair without a code", recorder.Body.String(), secrets...)

	// Every other reply of the bridge stays clean, as does its output (8.2).
	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, "/sessions"},
		{http.MethodGet, "/commands"},
		{http.MethodGet, "/other"},
	} {
		recorder = mobileTestGuardRequest(t, guard, probe.method, probe.path, token)
		mobileTestT13Absent(t, probe.method+" "+probe.path, recorder.Body.String(), secrets...)
	}
	recorder = httptest.NewRecorder()
	guard.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/sessions", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("GET /sessions without a token status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	mobileTestT13Absent(t, "the reply without a token", recorder.Body.String(), secrets...)

	// mobile devices and mobile revoke print the ID and the name only (6.2, 6.3).
	var devicesOutput strings.Builder
	if err = mobileRunDevices(mobileAuthFor(home), &devicesOutput); err != nil {
		t.Fatalf("mobile devices: %v", err)
	}
	mobileTestT13Absent(t, "the output of mobile devices", devicesOutput.String(), secrets...)

	state, err := mobileAuthFor(home).mobileReadState()
	if err != nil {
		t.Fatalf("reading the state: %v", err)
	}
	if len(state.Devices) != 1 {
		t.Fatalf("devices = %d, want the one paired device", len(state.Devices))
	}
	var revokeOutput strings.Builder
	if err = mobileRunRevoke(mobileAuthFor(home), state.Devices[0].ID, &revokeOutput); err != nil {
		t.Fatalf("mobile revoke: %v", err)
	}
	mobileTestT13Absent(t, "the output of mobile revoke", revokeOutput.String(), secrets...)
	mobileTestT13Absent(t, "the output of the bridge", bridgeOutput.String(), secrets...)

	// Neither a failed mobile pair nor a POST /pair on an unreadable state
	// carries a code or a token (7.2, 8.2).
	t.Run("unreadable state", func(t *testing.T) {
		brokenHome := mobileTestHome(t)
		mobileTestPairNoTailscale(t)
		brokenAuth := mobileAuthFor(brokenHome)
		brokenAuth.now = func() time.Time { return now }
		brokenAuth.rand = &mobileTestT13Rand{pattern: firstPattern}
		var brokenOutput strings.Builder
		if err := mobileRunPair(brokenAuth, "", &brokenOutput); err != nil {
			t.Fatalf("mobile pair: %v", err)
		}
		mobileTestReplaceWithSymlink(t, filepath.Join(mobileStateDirectory(brokenHome), "devices.json"), `{"devices":[]}`)

		brokenAuth.rand = &mobileTestT13Rand{pattern: secondPattern}
		var failedOutput strings.Builder
		if err := mobileRunPair(brokenAuth, "", &failedOutput); err == nil {
			t.Error("mobile pair on an unreadable state = nil, want an error")
		}
		mobileTestT13Absent(t, "the output of the failed mobile pair", failedOutput.String(), secrets...)

		var requestOutput strings.Builder
		brokenGuard := mobileGuard{auth: mobileAuthFor(brokenHome), bridge: newMobileBridge(brokenHome, &requestOutput), output: &requestOutput}
		t.Cleanup(brokenGuard.bridge.close)
		recorder := mobileTestT13Pair(t, brokenGuard, `{"code":"`+firstCode+`"}`)
		mobileTestT13PairFailure(t, recorder, http.StatusInternalServerError, "auth_failed")
		mobileTestT13Absent(t, "the POST /pair on an unreadable state", recorder.Body.String(), secrets...)
		mobileTestT13Absent(t, "the output of the POST /pair on an unreadable state", requestOutput.String(), secrets...)
	})
}
