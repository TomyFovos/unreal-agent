//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// mobileTestPairRand is the fixed randomness of a pairing code (10, 14.1). It
// hands out enough bytes for two codes, which mobileTestPairRun makes.
func mobileTestPairRand() io.Reader {
	return bytes.NewReader([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
}

// mobileTestPairRun runs mobile pair and returns its code in the shape the
// phone types it (4.1, 6.1). No message of this file carries the code.
func mobileTestPairRun(t *testing.T, auth mobileAuth) string {
	t.Helper()
	mobileTestPairNoTailscale(t)
	var output strings.Builder
	if err := mobileRunPair(auth, "", &output); err != nil {
		t.Fatalf("mobileRunPair: %v", err)
	}
	const prefix = "ペアリングコード: "
	for _, line := range strings.Split(output.String(), "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		code := strings.TrimSpace(strings.TrimPrefix(line, prefix))
		normalized, ok := mobileNormalizePairCode(code)
		if !ok || mobilePairDisplay(normalized) != code {
			t.Fatalf("mobile pair printed a value that is not the display of a pairing code (4.1)")
		}
		return code
	}
	t.Fatalf("mobile pair printed no pairing code (6.1)")
	return ""
}

// mobileTestPairBody builds the body of POST /pair (7.1). A nil name leaves
// the member out; a pointer to "" sends an empty name.
func mobileTestPairBody(t *testing.T, code string, name *string) string {
	t.Helper()
	request := struct {
		Code string  `json:"code"`
		Name *string `json:"name,omitempty"`
	}{Code: code, Name: name}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("encoding the POST /pair body: %v", err)
	}
	return string(data)
}

// mobileTestPairDo sends one request to the pairing route of handler.
func mobileTestPairDo(t *testing.T, handler http.Handler, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(method, "/pair", strings.NewReader(body)))
	return recorder
}

// mobileTestPairServe sends POST /pair to the pairing route alone, so that a
// test can give it its own clock (10, 14.1).
func mobileTestPairServe(t *testing.T, auth mobileAuth, output io.Writer, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	mobileServePair(recorder, httptest.NewRequest(http.MethodPost, "/pair", strings.NewReader(body)), auth, output)
	return recorder
}

// mobileTestPairBridge returns the bridge handler of a test home and closes the
// bridge with the test (14.1).
func mobileTestPairBridge(t *testing.T, home string, output io.Writer) http.Handler {
	t.Helper()
	handler := newMobileHandler(home, output)
	guard, ok := handler.(mobileGuard)
	if !ok {
		t.Fatalf("newMobileHandler returned %T, want mobileGuard", handler)
	}
	t.Cleanup(guard.bridge.close)
	return handler
}

// mobileTestPairOK requires the 200 of a successful POST /pair and returns its
// reply (7.2). The status is checked before the body is read, and the message
// keeps the token out.
func mobileTestPairOK(t *testing.T, recorder *httptest.ResponseRecorder) mobilePairReply {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("POST /pair status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var reply mobilePairReply
	if err := json.Unmarshal(recorder.Body.Bytes(), &reply); err != nil {
		t.Fatalf("POST /pair body is not the reply of 7.2: %v", err)
	}
	return reply
}

// mobileTestPairFailure requires the failed POST /pair of 7.2: the status, the
// error of 9章 and the message of the shared table (3章). The status is checked
// before the body is read, so a wrongly successful reply is never printed.
func mobileTestPairFailure(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("POST /pair status = %d, want %d", recorder.Code, status)
	}
	body := mobileTestErrorBody(t, recorder.Body.Bytes())
	if body["error"] != code {
		t.Fatalf("POST /pair error = %q, want %q", body["error"], code)
	}
	if want := mobileErrorTable[code].message; body["message"] != want {
		t.Errorf("POST /pair message = %q, want %q", body["message"], want)
	}
}

// mobileTestPairSessions requires GET /sessions to pass with a paired token
// behind the given scheme (5.2).
func mobileTestPairSessions(t *testing.T, handler http.Handler, scheme, token string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/sessions", nil)
	request.Header.Set("Authorization", scheme+" "+token)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /sessions with the paired token = %d, want %d", recorder.Code, http.StatusOK)
	}
	if body := recorder.Body.String(); body != `{"sessions":[]}` {
		t.Fatalf("GET /sessions body = %q, want %q", body, `{"sessions":[]}`)
	}
}

// T3: the code of mobile pair pairs the phone, and the token the reply carries
// passes GET /sessions with any case of `Bearer` (5.2, 7.2).
func TestMobilePairT3CodePairsDevice(t *testing.T) {
	home := t.TempDir()
	auth := mobileAuthFor(home)
	auth.rand = mobileTestPairRand()
	code := mobileTestPairRun(t, auth)
	handler := mobileTestPairBridge(t, home, io.Discard)

	reply := mobileTestPairOK(t, mobileTestPairDo(t, handler, http.MethodPost, mobileTestPairBody(t, code, nil)))
	if !mobileTokenShape(reply.Token) {
		t.Fatalf("POST /pair returned no 43-character base64url token (5.1)")
	}
	if reply.Device.ID == "" {
		t.Fatalf("POST /pair returned no device ID (7.2)")
	}
	for _, scheme := range []string{"Bearer", "bearer", "BEARER"} {
		t.Run(scheme, func(t *testing.T) {
			mobileTestPairSessions(t, handler, scheme, reply.Token)
		})
	}
}

// T4: one code pairs one phone; a second POST /pair with the same code is 401
// pair_failed (4.3, 7.2).
func TestMobilePairT4CodeIsUsedOnce(t *testing.T) {
	home := t.TempDir()
	auth := mobileAuthFor(home)
	auth.rand = mobileTestPairRand()
	code := mobileTestPairRun(t, auth)
	handler := mobileTestPairBridge(t, home, io.Discard)
	body := mobileTestPairBody(t, code, nil)

	mobileTestPairOK(t, mobileTestPairDo(t, handler, http.MethodPost, body))
	mobileTestPairFailure(t, mobileTestPairDo(t, handler, http.MethodPost, body),
		http.StatusUnauthorized, "pair_failed")
}

// T5: a code past its expiry is 401 pair_failed and pairing.json goes (7.2).
func TestMobilePairT5ExpiredCode(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 11, 25, 12, 40, 12, 0, time.UTC)
	auth := mobileAuthFor(home)
	auth.now = func() time.Time { return now }
	auth.rand = mobileTestPairRand()
	code := mobileTestPairRun(t, auth)

	now = now.Add(11 * time.Minute)
	var output strings.Builder
	recorder := mobileTestPairServe(t, auth, &output, mobileTestPairBody(t, code, nil))
	mobileTestPairFailure(t, recorder, http.StatusUnauthorized, "pair_failed")

	state, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState: %v", err)
	}
	if state.Pairing != nil {
		t.Fatal("pairing is still waiting after the expiry")
	}
	if _, err := os.Stat(filepath.Join(mobileStateDirectory(home), "pairing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pairing.json still exists after the expiry: %v", err)
	}
}

// T6: a second mobile pair replaces the waiting code; the first code is 401
// pair_failed and the second one passes (4.3, 6.1).
func TestMobilePairT6SecondCommandReplacesCode(t *testing.T) {
	home := t.TempDir()
	auth := mobileAuthFor(home)
	auth.rand = mobileTestPairRand()
	first := mobileTestPairRun(t, auth)
	second := mobileTestPairRun(t, auth)
	if first == second {
		t.Fatal("two mobile pair runs printed the same code")
	}
	handler := mobileTestPairBridge(t, home, io.Discard)

	mobileTestPairFailure(t, mobileTestPairDo(t, handler, http.MethodPost, mobileTestPairBody(t, first, nil)),
		http.StatusUnauthorized, "pair_failed")
	mobileTestPairOK(t, mobileTestPairDo(t, handler, http.MethodPost, mobileTestPairBody(t, second, nil)))
}

// T7: the bridge reads a typed code the way 4.2 says. Lowercase, no hyphen,
// spaces and the confusable O, I and L pass; a code that is not eight
// characters is 401 pair_failed.
func TestMobilePairT7ReadsTypedCode(t *testing.T) {
	// The codes of this test have the canonical form 00000001, so the digits
	// the confusable letters stand for are exercised (4.2).
	zeroRand := func() io.Reader { return bytes.NewReader([]byte{0, 0, 0, 0, 1}) }
	cases := []struct {
		name  string
		typed string
		ok    bool
	}{
		{name: "lowercase with hyphen", typed: "oooo-oooi", ok: true},
		{name: "without hyphen", typed: "00000001", ok: true},
		{name: "spaces", typed: "0000 0001", ok: true},
		{name: "surrounding spaces", typed: " 0000-0001 ", ok: true},
		{name: "confusable O and L", typed: "OOOO-OOOL", ok: true},
		{name: "confusable I", typed: "0000-000I", ok: true},
		{name: "seven characters", typed: "0000000", ok: false},
		{name: "nine characters", typed: "000000010", ok: false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			auth := mobileAuthFor(home)
			auth.rand = zeroRand()
			mobileTestPairRun(t, auth)
			handler := mobileTestPairBridge(t, home, io.Discard)
			recorder := mobileTestPairDo(t, handler, http.MethodPost, mobileTestPairBody(t, test.typed, nil))
			if test.ok {
				mobileTestPairOK(t, recorder)
				return
			}
			mobileTestPairFailure(t, recorder, http.StatusUnauthorized, "pair_failed")
			state, err := auth.mobileReadState()
			if err != nil {
				t.Fatalf("mobileReadState: %v", err)
			}
			if state.Pairing == nil {
				t.Fatal("a code that is not eight characters used up the waiting code")
			}
		})
	}
}

// T8: eight POST /pair requests with the same code at once pair one device
// only; the state lock keeps the reading, the use and the storing apart (7.2).
func TestMobilePairT8ConcurrentPairsOneDevice(t *testing.T) {
	home := t.TempDir()
	mobileTestDevice(t, home)
	auth := mobileAuthFor(home)
	auth.rand = mobileTestPairRand()
	code := mobileTestPairRun(t, auth)
	handler := mobileTestPairBridge(t, home, io.Discard)
	body := mobileTestPairBody(t, code, nil)

	before, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState before the requests: %v", err)
	}
	const requests = 8
	recorders := make([]*httptest.ResponseRecorder, requests)
	var wait sync.WaitGroup
	start := make(chan struct{})
	for index := range recorders {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			<-start
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/pair", strings.NewReader(body))
			handler.ServeHTTP(recorder, request)
			recorders[index] = recorder
		}(index)
	}
	close(start)
	wait.Wait()

	succeeded := 0
	for _, recorder := range recorders {
		if recorder.Code == http.StatusOK {
			succeeded++
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d of %d POST /pair requests succeeded, want 1", succeeded, requests)
	}
	for _, recorder := range recorders {
		if recorder.Code == http.StatusOK {
			mobileTestPairOK(t, recorder)
			continue
		}
		mobileTestPairFailure(t, recorder, http.StatusUnauthorized, "pair_failed")
	}

	after, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState after the requests: %v", err)
	}
	if len(after.Devices) != len(before.Devices)+1 {
		t.Fatalf("%d devices after the requests, want %d", len(after.Devices), len(before.Devices)+1)
	}
	if after.Pairing != nil {
		t.Fatal("pairing is still waiting after the requests")
	}
}

// T14: a code made before the bridge exists is accepted by the handler built
// afterwards (6.1, 7.2).
func TestMobilePairT14CommandBeforeBridge(t *testing.T) {
	home := t.TempDir()
	auth := mobileAuthFor(home)
	auth.rand = mobileTestPairRand()
	code := mobileTestPairRun(t, auth)
	handler := mobileTestPairBridge(t, home, io.Discard)

	reply := mobileTestPairOK(t, mobileTestPairDo(t, handler, http.MethodPost, mobileTestPairBody(t, code, nil)))
	if reply.Device.Name != "iPhone" {
		t.Fatalf("POST /pair device name = %q, want %q", reply.Device.Name, "iPhone")
	}
}

// T15: GET /pair is 405, and a body that cannot be read, has no code or is
// over 4 KiB is 400 invalid_input (7.1).
func TestMobilePairT15RejectsBadRequests(t *testing.T) {
	home := t.TempDir()
	handler := mobileTestPairBridge(t, home, io.Discard)

	t.Run("GET", func(t *testing.T) {
		recorder := mobileTestPairDo(t, handler, http.MethodGet, "")
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET /pair status = %d, want %d", recorder.Code, http.StatusMethodNotAllowed)
		}
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if body["error"] != "method_not_allowed" {
			t.Fatalf("GET /pair error = %q, want %q", body["error"], "method_not_allowed")
		}
	})

	cases := []struct {
		name string
		body string
	}{
		{name: "not JSON", body: `{"code":`},
		{name: "no code", body: `{"name":"iPhone"}`},
		{name: "over 4 KiB", body: `{"code":"` + strings.Repeat("0", 4<<10) + `"}`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			recorder := mobileTestPairDo(t, handler, http.MethodPost, test.body)
			mobileTestPairFailure(t, recorder, http.StatusBadRequest, "invalid_input")
		})
	}
}

// T16: an empty name becomes iPhone, control characters go, and a name over 64
// characters is 400 invalid_input (7.1).
func TestMobilePairT16CleansDeviceName(t *testing.T) {
	name := func(value string) *string { return &value }
	cases := []struct {
		name string
		sent *string
		want string
	}{
		{name: "empty", sent: name(""), want: "iPhone"},
		{name: "control characters", sent: name("i\u0007Phone"), want: "iPhone"},
		{name: "64 characters", sent: name(strings.Repeat("a", 64)), want: strings.Repeat("a", 64)},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			auth := mobileAuthFor(home)
			auth.rand = mobileTestPairRand()
			code := mobileTestPairRun(t, auth)
			handler := mobileTestPairBridge(t, home, io.Discard)
			reply := mobileTestPairOK(t, mobileTestPairDo(t, handler, http.MethodPost, mobileTestPairBody(t, code, test.sent)))
			if reply.Device.Name != test.want {
				t.Fatalf("POST /pair device name = %q, want %q", reply.Device.Name, test.want)
			}
		})
	}

	t.Run("over 64 characters", func(t *testing.T) {
		home := t.TempDir()
		auth := mobileAuthFor(home)
		auth.rand = mobileTestPairRand()
		code := mobileTestPairRun(t, auth)
		handler := mobileTestPairBridge(t, home, io.Discard)
		recorder := mobileTestPairDo(t, handler, http.MethodPost, mobileTestPairBody(t, code, name(strings.Repeat("a", 65))))
		mobileTestPairFailure(t, recorder, http.StatusBadRequest, "invalid_input")
	})
}
