//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The fixed values the push token tests send and expect.
const (
	mobileTestPushPath                 = "/notifications/push-token"
	mobileTestPushBundle               = "com.example.app"
	mobileTestPushTokenA               = "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"
	mobileTestPushTokenB               = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	mobileTestPushUnauthorizedMessage  = "この端末はペアリングされていないか、PC で無効にされています。PC で unreal-agent mobile pair を実行して、ペアリングし直してください"
	mobileTestPushInvalidInputMessage  = "入力が正しくありません"
	mobileTestPushInternalErrorMessage = "ブリッジの内部でエラーが起きました"
)

// mobileTestPushBody is the wire shape of a registration the tests send.
type mobileTestPushBody struct {
	Token       string `json:"token"`
	Environment string `json:"environment"`
	BundleID    string `json:"bundleId"`
}

// mobileTestPushBodyJSON encodes the three fields as a request body.
func mobileTestPushBodyJSON(t *testing.T, token, environment, bundle string) string {
	t.Helper()
	data, err := json.Marshal(mobileTestPushBody{Token: token, Environment: environment, BundleID: bundle})
	if err != nil {
		t.Fatalf("encoding a push registration body: %v", err)
	}
	return string(data)
}

// mobileTestPushBodyOfSize builds a body of exactly size bytes by padding an
// unknown member, which the route accepts.
func mobileTestPushBodyOfSize(t *testing.T, size int, token, environment, bundle string) string {
	t.Helper()
	head := `{"token":"` + token + `","environment":"` + environment + `","bundleId":"` + bundle + `","pad":"`
	tail := `"}`
	padding := size - len(head) - len(tail)
	if padding < 0 {
		t.Fatalf("a body of %d bytes cannot hold the valid members", size)
	}
	body := head + strings.Repeat("x", padding) + tail
	if len(body) != size {
		t.Fatalf("body length = %d, want %d", len(body), size)
	}
	return body
}

// mobileTestPushText returns what the bridge wrote so far.
func mobileTestPushText(output *mobileTestOutput) string {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.buffer.String()
}

// mobileTestPushGuard builds the guard around a fresh bridge, as the guard
// tests do, with an optional clock for the registration time.
func mobileTestPushGuard(t *testing.T, home string, now func() time.Time) (*mobileGuard, *mobileBridge, *mobileTestOutput) {
	t.Helper()
	output := newMobileTestOutput()
	auth := mobileAuthFor(home)
	if now != nil {
		auth.now = now
	}
	bridge := newMobileBridge(home, output)
	t.Cleanup(bridge.close)
	guard := &mobileGuard{auth: auth, bridge: bridge, output: output}
	return guard, bridge, output
}

// mobileTestPushSend sends one request to the push token route with an exact
// Authorization header (none when header is empty).
func mobileTestPushSend(t *testing.T, handler http.Handler, method, header string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, mobileTestPushPath, body)
	if header != "" {
		request.Header.Set("Authorization", header)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// mobileTestPushCall sends one request with a Bearer token (no header when
// token is empty).
func mobileTestPushCall(t *testing.T, handler http.Handler, method, token string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	header := ""
	if token != "" {
		header = "Bearer " + token
	}
	return mobileTestPushSend(t, handler, method, header, body)
}

// mobileTestPushDirect calls bridge.servePushToken with a context that already
// carries the guard and the device, as after the guard authenticated a request
// whose device was revoked before the update ran.
func mobileTestPushDirect(t *testing.T, guard *mobileGuard, method string, key mobileDeviceRef, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, mobileTestPushPath, body)
	ctx := context.WithValue(request.Context(), mobileGuardKey{}, guard)
	ctx = context.WithValue(ctx, mobileDeviceContext{}, key)
	recorder := httptest.NewRecorder()
	guard.bridge.servePushToken(recorder, request.WithContext(ctx))
	return recorder
}

// mobileTestPushWantError checks one error reply of the 4.3 shape.
func mobileTestPushWantError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code, message string) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d", recorder.Code, status)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
		t.Errorf("Content-Type = %q, want %q", contentType, "application/json")
	}
	if cache := recorder.Header().Get("Cache-Control"); cache != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cache, "no-store")
	}
	body := mobileTestErrorBody(t, recorder.Body.Bytes())
	if body["error"] != code || body["message"] != message {
		t.Errorf("body error = %q, message = %q, want %q and the fixed message", body["error"], body["message"], code)
	}
}

// mobileTestPushExpectNoContent checks the 204 of a successful registration or
// removal: no body, no Content-Type and no caching.
func mobileTestPushExpectNoContent(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusNoContent)
	}
	if recorder.Body.Len() != 0 {
		t.Errorf("body length = %d, want an empty body", recorder.Body.Len())
	}
	if cache := recorder.Header().Get("Cache-Control"); cache != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cache, "no-store")
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "" {
		t.Errorf("Content-Type = %q, want none", contentType)
	}
}

// mobileTestPushState reads the mobile state of home through a fresh auth.
func mobileTestPushState(t *testing.T, home string) mobileState {
	t.Helper()
	state, err := mobileAuthFor(home).mobileReadState()
	if err != nil {
		t.Fatalf("reading the mobile state: %v", err)
	}
	return state
}

// mobileTestPushDevice returns the stored device with id.
func mobileTestPushDevice(t *testing.T, state mobileState, id string) mobileDevice {
	t.Helper()
	for _, device := range state.Devices {
		if device.ID == id {
			return device
		}
	}
	t.Fatalf("device %s is not in the state", id)
	return mobileDevice{}
}

// mobileTestPushDevicesRaw returns the bytes of devices.json.
func mobileTestPushDevicesRaw(t *testing.T, home string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(mobileStateDirectory(home), "devices.json"))
	if err != nil {
		t.Fatalf("reading devices.json: %v", err)
	}
	return data
}

// mobileTestPushAbsent fails when text holds any of the secrets. The message
// names only the length, so a failing log holds no secret either.
func mobileTestPushAbsent(t *testing.T, where, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			t.Errorf("%s holds a value that must stay hidden (%d bytes)", where, len(secret))
			return
		}
	}
}

// mobileTestPushRegistrationReader returns the body and reader of a PUT; a
// DELETE has no body to read.
func mobileTestPushRegistrationReader(t *testing.T, method, token string) (string, io.Reader) {
	t.Helper()
	if method != http.MethodPut {
		return "", nil
	}
	body := mobileTestPushBodyJSON(t, token, "sandbox", mobileTestPushBundle)
	return body, strings.NewReader(body)
}

// mobileTestPushRevokeReader revokes a device on its first Read, before it
// hands out the registration body.
type mobileTestPushRevokeReader struct {
	revoke func() error
	body   []byte
	called bool
}

func (r *mobileTestPushRevokeReader) Read(p []byte) (int, error) {
	if !r.called {
		r.called = true
		if err := r.revoke(); err != nil {
			return 0, err
		}
	}
	if len(r.body) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.body)
	r.body = r.body[n:]
	return n, nil
}

// mobileTestPushFailReader fails every Read.
type mobileTestPushFailReader struct{}

func (mobileTestPushFailReader) Read([]byte) (int, error) {
	return 0, errors.New("read failed")
}

// PUT and DELETE without a token, with a malformed header or
// token, with an unknown token and with the token of a revoked device are
// unauthorized.
func TestMobilePushTokenRejectsUnauthorizedCallers(t *testing.T) {
	cases := []struct {
		name    string
		header  string
		revoked bool
	}{
		{name: "no token"},
		{name: "malformed header", header: "Bearer"},
		{name: "malformed token", header: "Bearer short"},
		{name: "unknown token", header: "Bearer " + strings.Repeat("A", 43)},
		{name: "revoked device", revoked: true},
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		for _, test := range cases {
			t.Run(method+" "+test.name, func(t *testing.T) {
				home := t.TempDir()
				guard, _, output := mobileTestPushGuard(t, home, nil)
				header, deviceToken := test.header, ""
				if test.revoked {
					token, id := mobileTestDevice(t, home, "iPhone")
					if err := mobileRunRevoke(mobileAuthFor(home), id, io.Discard); err != nil {
						t.Fatalf("revoking the device: %v", err)
					}
					header = "Bearer " + token
					deviceToken = token
				}
				var body string
				var reader io.Reader
				if method == http.MethodPut {
					body = mobileTestPushBodyJSON(t, mobileTestPushTokenA, "sandbox", mobileTestPushBundle)
					reader = strings.NewReader(body)
				}
				recorder := mobileTestPushSend(t, guard, method, header, reader)
				mobileTestPushWantError(t, recorder, http.StatusUnauthorized, "unauthorized", mobileTestPushUnauthorizedMessage)
				if state := mobileTestPushState(t, home); len(state.Devices) != 0 {
					t.Errorf("devices = %d, want none", len(state.Devices))
				}
				if raw, err := os.ReadFile(filepath.Join(mobileStateDirectory(home), "devices.json")); err == nil && bytes.Contains(raw, []byte(mobileTestPushTokenA)) {
					t.Error("devices.json holds the push token, want nothing stored")
				}
				text := mobileTestPushText(output)
				mobileTestPushAbsent(t, "the output", text, deviceToken, mobileTestPushTokenA, body)
				mobileTestPushAbsent(t, "the reply", recorder.Body.String(), deviceToken, mobileTestPushTokenA, body)
			})
		}
	}
}

// A device revoked after the guard authenticated it but before
// the update runs is 401 on PUT and DELETE, and nothing is stored.
func TestMobilePushTokenRejectsRevocationDuringUpdate(t *testing.T) {
	t.Run("PUT revoking during the body read", func(t *testing.T) {
		home := t.TempDir()
		token, id := mobileTestDevice(t, home, "iPhone")
		guard, _, output := mobileTestPushGuard(t, home, nil)
		body := mobileTestPushBodyJSON(t, mobileTestPushTokenA, "sandbox", mobileTestPushBundle)
		var revokeErr error
		reader := &mobileTestPushRevokeReader{body: []byte(body), revoke: func() error {
			revokeErr = mobileRunRevoke(mobileAuthFor(home), id, io.Discard)
			return revokeErr
		}}
		recorder := mobileTestPushCall(t, guard, http.MethodPut, token, reader)
		if revokeErr != nil {
			t.Fatalf("revoking inside the body read: %v", revokeErr)
		}
		mobileTestPushWantError(t, recorder, http.StatusUnauthorized, "unauthorized", mobileTestPushUnauthorizedMessage)
		if state := mobileTestPushState(t, home); len(state.Devices) != 0 {
			t.Errorf("devices = %d, want none after the revocation", len(state.Devices))
		}
		if raw, err := os.ReadFile(filepath.Join(mobileStateDirectory(home), "devices.json")); err == nil && (bytes.Contains(raw, []byte(mobileTestPushTokenA)) || bytes.Contains(raw, []byte(body))) {
			t.Error("devices.json holds the push token or the body, want nothing stored")
		}
		text := mobileTestPushText(output)
		mobileTestPushAbsent(t, "the output", text, token, mobileTestPushTokenA, body)
		mobileTestPushAbsent(t, "the reply", recorder.Body.String(), token, mobileTestPushTokenA, body)
	})

	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		t.Run(method+" after revocation with the guard context", func(t *testing.T) {
			home := t.TempDir()
			token, id := mobileTestDevice(t, home, "iPhone")
			otherToken, otherID := mobileTestDevice(t, home, "iPad")
			guard, _, output := mobileTestPushGuard(t, home, nil)
			var body string
			var reader io.Reader
			if method == http.MethodPut {
				body = mobileTestPushBodyJSON(t, mobileTestPushTokenA, "sandbox", mobileTestPushBundle)
				reader = strings.NewReader(body)
			} else {
				// Device B keeps a registration the revoked device's DELETE
				// must not remove.
				register := mobileTestPushBodyJSON(t, mobileTestPushTokenB, "sandbox", mobileTestPushBundle)
				if recorder := mobileTestPushCall(t, guard, http.MethodPut, otherToken, strings.NewReader(register)); recorder.Code != http.StatusNoContent {
					t.Fatalf("registering the other device: status = %d, want %d", recorder.Code, http.StatusNoContent)
				}
				body = mobileTestPushBodyJSON(t, mobileTestPushTokenA, "production", mobileTestPushBundle)
				reader = strings.NewReader(body)
			}
			if err := mobileRunRevoke(mobileAuthFor(home), id, io.Discard); err != nil {
				t.Fatalf("revoking the device: %v", err)
			}
			key := mobileDeviceRef{id: id, hash: mobileTokenHash(token)}
			recorder := mobileTestPushDirect(t, guard, method, key, reader)
			mobileTestPushWantError(t, recorder, http.StatusUnauthorized, "unauthorized", mobileTestPushUnauthorizedMessage)
			state := mobileTestPushState(t, home)
			if len(state.Devices) != 1 || state.Devices[0].ID != otherID {
				t.Fatalf("devices = %d, want only device %s", len(state.Devices), otherID)
			}
			other := state.Devices[0]
			if method == http.MethodDelete {
				if other.PushToken == nil || other.PushToken.Token != mobileTestPushTokenB || other.PushToken.Environment != "sandbox" || other.PushToken.BundleID != mobileTestPushBundle {
					t.Error("other device's registration changed, want it kept")
				}
			} else if other.PushToken != nil {
				t.Error("other device gained a registration, want none")
			}
			raw := mobileTestPushDevicesRaw(t, home)
			if bytes.Contains(raw, []byte(mobileTestPushTokenA)) || (body != "" && bytes.Contains(raw, []byte(body))) {
				t.Error("devices.json holds the revoked device's push token or the body, want nothing stored")
			}
			text := mobileTestPushText(output)
			mobileTestPushAbsent(t, "the output", text, token, mobileTestPushTokenA, body)
			mobileTestPushAbsent(t, "the reply", recorder.Body.String(), token, mobileTestPushTokenA, body)
		})
	}
}

// A state failure is 500, never 401, before and after
// authentication where reachable, and a push token inside a broken
// devices.json never reaches the output or the reply.
func TestMobilePushTokenStateFailureIs500(t *testing.T) {
	brokenDevices := func(secret string) []byte {
		return []byte(`{"devices":[{"id":"3f9a1c2e","name":"iPhone","tokenHash":"` + secret + `"`)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		t.Run("guard sees 0644 devices.json on "+method, func(t *testing.T) {
			home := t.TempDir()
			token, _ := mobileTestDevice(t, home, "iPhone")
			if err := os.Chmod(filepath.Join(mobileStateDirectory(home), "devices.json"), 0644); err != nil {
				t.Fatalf("chmod devices.json: %v", err)
			}
			guard, _, output := mobileTestPushGuard(t, home, nil)
			body, reader := mobileTestPushRegistrationReader(t, method, mobileTestPushTokenA)
			recorder := mobileTestPushCall(t, guard, method, token, reader)
			text := mobileTestPushText(output)
			mobileTestGuardAuthFailed(t, recorder, text, token)
			mobileTestPushAbsent(t, "the output", text, token, mobileTestPushTokenA, body)
			mobileTestPushAbsent(t, "the reply", recorder.Body.String(), token, mobileTestPushTokenA, body)
		})

		t.Run("guard sees broken devices.json on "+method, func(t *testing.T) {
			home := t.TempDir()
			token, _ := mobileTestDevice(t, home, "iPhone")
			secret := mobileTestPushTokenA
			if err := os.WriteFile(filepath.Join(mobileStateDirectory(home), "devices.json"), brokenDevices(secret), 0600); err != nil {
				t.Fatalf("writing devices.json: %v", err)
			}
			guard, _, output := mobileTestPushGuard(t, home, nil)
			body, reader := mobileTestPushRegistrationReader(t, method, mobileTestPushTokenB)
			recorder := mobileTestPushCall(t, guard, method, token, reader)
			text := mobileTestPushText(output)
			mobileTestGuardAuthFailed(t, recorder, text, token)
			mobileTestPushAbsent(t, "the output", text, token, secret, mobileTestPushTokenB, body)
			mobileTestPushAbsent(t, "the reply", recorder.Body.String(), token, secret, mobileTestPushTokenB, body)
		})

		t.Run("0644 devices.json after authentication on "+method, func(t *testing.T) {
			home := t.TempDir()
			token, id := mobileTestDevice(t, home, "iPhone")
			if err := os.Chmod(filepath.Join(mobileStateDirectory(home), "devices.json"), 0644); err != nil {
				t.Fatalf("chmod devices.json: %v", err)
			}
			guard, _, output := mobileTestPushGuard(t, home, nil)
			body, reader := mobileTestPushRegistrationReader(t, method, mobileTestPushTokenA)
			key := mobileDeviceRef{id: id, hash: mobileTokenHash(token)}
			recorder := mobileTestPushDirect(t, guard, method, key, reader)
			text := mobileTestPushText(output)
			mobileTestGuardAuthFailed(t, recorder, text, token)
			mobileTestPushAbsent(t, "the output", text, token, mobileTestPushTokenA, body)
			mobileTestPushAbsent(t, "the reply", recorder.Body.String(), token, mobileTestPushTokenA, body)
		})

		t.Run("broken devices.json after authentication on "+method, func(t *testing.T) {
			home := t.TempDir()
			token, id := mobileTestDevice(t, home, "iPhone")
			secret := mobileTestPushTokenA
			if err := os.WriteFile(filepath.Join(mobileStateDirectory(home), "devices.json"), brokenDevices(secret), 0600); err != nil {
				t.Fatalf("writing devices.json: %v", err)
			}
			guard, _, output := mobileTestPushGuard(t, home, nil)
			body, reader := mobileTestPushRegistrationReader(t, method, mobileTestPushTokenB)
			key := mobileDeviceRef{id: id, hash: mobileTokenHash(token)}
			recorder := mobileTestPushDirect(t, guard, method, key, reader)
			text := mobileTestPushText(output)
			mobileTestGuardAuthFailed(t, recorder, text, token)
			mobileTestPushAbsent(t, "the output", text, token, secret, mobileTestPushTokenB, body)
			mobileTestPushAbsent(t, "the reply", recorder.Body.String(), token, secret, mobileTestPushTokenB, body)
		})
	}

	locks := []struct {
		name    string
		prepare func(t *testing.T, stateDir string)
	}{
		{
			name: "0644",
			prepare: func(t *testing.T, stateDir string) {
				if err := os.Chmod(filepath.Join(stateDir, "state.lock"), 0644); err != nil {
					t.Fatalf("chmod state.lock: %v", err)
				}
			},
		},
		{
			name: "directory",
			prepare: func(t *testing.T, stateDir string) {
				path := filepath.Join(stateDir, "state.lock")
				if err := os.Remove(path); err != nil {
					t.Fatalf("removing state.lock: %v", err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatalf("making state.lock a directory: %v", err)
				}
			},
		},
	}
	for _, lock := range locks {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			t.Run("unusable state.lock "+lock.name+" on "+method, func(t *testing.T) {
				home := t.TempDir()
				token, id := mobileTestDevice(t, home, "iPhone")
				lock.prepare(t, mobileStateDirectory(home))
				guard, _, output := mobileTestPushGuard(t, home, nil)
				body, reader := mobileTestPushRegistrationReader(t, method, mobileTestPushTokenA)
				recorder := mobileTestPushCall(t, guard, method, token, reader)
				mobileTestPushWantError(t, recorder, http.StatusInternalServerError, "internal_failed", mobileTestPushInternalErrorMessage)
				text := mobileTestPushText(output)
				if !strings.Contains(text, "state.lock") && !strings.Contains(text, "state lock") {
					t.Errorf("output does not name the state lock: %q", text)
				}
				mobileTestPushAbsent(t, "the output", text, token, mobileTestPushTokenA, body)
				mobileTestPushAbsent(t, "the reply", recorder.Body.String(), token, mobileTestPushTokenA, body)
				state := mobileTestPushState(t, home)
				if len(state.Devices) != 1 || state.Devices[0].ID != id || state.Devices[0].PushToken != nil {
					t.Error("state changed on an unusable lock, want the device without a push token")
				}
			})
		}
	}
}

// GET, POST, HEAD and PATCH answer 405 method_not_allowed with
// the exact message.
func TestMobilePushTokenRejectsOtherMethods(t *testing.T) {
	const wantMessage = "この経路では PUT と DELETE だけを使えます"
	home := t.TempDir()
	token, id := mobileTestDevice(t, home, "iPhone")
	guard, _, output := mobileTestPushGuard(t, home, nil)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodHead, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			body := mobileTestPushBodyJSON(t, mobileTestPushTokenA, "sandbox", mobileTestPushBundle)
			var reader io.Reader
			if method == http.MethodPost || method == http.MethodPatch {
				reader = strings.NewReader(body)
			}
			recorder := mobileTestPushCall(t, guard, method, token, reader)
			if recorder.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want %d", recorder.Code, http.StatusMethodNotAllowed)
			}
			if method != http.MethodHead {
				mobileTestPushWantError(t, recorder, http.StatusMethodNotAllowed, "method_not_allowed", wantMessage)
				mobileTestPushAbsent(t, "the reply", recorder.Body.String(), token, mobileTestPushTokenA, body)
			}
			if state := mobileTestPushState(t, home); len(state.Devices) != 1 || state.Devices[0].ID != id || state.Devices[0].PushToken != nil {
				t.Error("state changed on a rejected method, want the device without a push token")
			}
		})
	}
	text := mobileTestPushText(output)
	mobileTestPushAbsent(t, "the output", text, token, mobileTestPushTokenA)
	if text != "" {
		t.Errorf("output length = %d, want none", len(text))
	}
}

// Every invalid body is 400 invalid_input, stores nothing and
// never echoes the token or the body; a body of exactly 4 KiB is accepted.
func TestMobilePushTokenValidatesBody(t *testing.T) {
	valid := mobileTestPushTokenA
	rows := []struct {
		name  string
		body  string
		token string
		fail  bool
	}{
		{name: "empty token", body: mobileTestPushBodyJSON(t, "", "sandbox", mobileTestPushBundle)},
		{name: "odd length token", body: mobileTestPushBodyJSON(t, "abc", "sandbox", mobileTestPushBundle), token: "abc"},
		{name: "uppercase hex token", body: mobileTestPushBodyJSON(t, "AABBCCDDEEFF0011", "sandbox", mobileTestPushBundle), token: "AABBCCDDEEFF0011"},
		{name: "non hex token", body: mobileTestPushBodyJSON(t, "zzzzzzzz", "sandbox", mobileTestPushBundle), token: "zzzzzzzz"},
		{name: "multi byte token", body: `{"token":"ああ","environment":"sandbox","bundleId":"` + mobileTestPushBundle + `"}`, token: "ああ"},
		{name: "missing token", body: `{"environment":"sandbox","bundleId":"` + mobileTestPushBundle + `"}`},
		{name: "missing environment", body: `{"token":"` + valid + `","bundleId":"` + mobileTestPushBundle + `"}`, token: valid},
		{name: "missing bundleId", body: `{"token":"` + valid + `","environment":"sandbox"}`, token: valid},
		{name: "token null", body: `{"token":null,"environment":"sandbox","bundleId":"` + mobileTestPushBundle + `"}`},
		{name: "environment null", body: `{"token":"` + valid + `","environment":null,"bundleId":"` + mobileTestPushBundle + `"}`, token: valid},
		{name: "bundleId null", body: `{"token":"` + valid + `","environment":"sandbox","bundleId":null}`, token: valid},
		{name: "body null", body: `null`},
		{name: "token number", body: `{"token":123,"environment":"sandbox","bundleId":"` + mobileTestPushBundle + `"}`},
		{name: "environment number", body: `{"token":"` + valid + `","environment":123,"bundleId":"` + mobileTestPushBundle + `"}`, token: valid},
		{name: "bundleId number", body: `{"token":"` + valid + `","environment":"sandbox","bundleId":123}`, token: valid},
		{name: "token array", body: `{"token":["` + valid + `"],"environment":"sandbox","bundleId":"` + mobileTestPushBundle + `"}`, token: valid},
		{name: "top-level array", body: `[]`},
		{name: "empty environment", body: mobileTestPushBodyJSON(t, valid, "", mobileTestPushBundle), token: valid},
		{name: "capitalized environment", body: mobileTestPushBodyJSON(t, valid, "Sandbox", mobileTestPushBundle), token: valid},
		{name: "development environment", body: mobileTestPushBodyJSON(t, valid, "development", mobileTestPushBundle), token: valid},
		{name: "empty bundleId", body: mobileTestPushBodyJSON(t, valid, "sandbox", ""), token: valid},
		{name: "space in bundleId", body: mobileTestPushBodyJSON(t, valid, "sandbox", "com.example app"), token: valid},
		{name: "CR LF in bundleId", body: mobileTestPushBodyJSON(t, valid, "sandbox", "com.example.app\r\nX"), token: valid},
		{name: "slash in bundleId", body: mobileTestPushBodyJSON(t, valid, "sandbox", "com/example.app"), token: valid},
		{name: "underscore in bundleId", body: mobileTestPushBodyJSON(t, valid, "sandbox", "com_example.app"), token: valid},
		{name: "non-ASCII bundleId", body: mobileTestPushBodyJSON(t, valid, "sandbox", "com.example.アプリ"), token: valid},
		{name: "broken JSON with token", body: `{"token":"` + valid + `","environment":"sandbox","bundleId":"com.example`, token: valid},
		{name: "empty body", body: ""},
		{name: "over 4 KiB", body: mobileTestPushBodyOfSize(t, mobilePushTokenBodyLimit+1, valid, "production", mobileTestPushBundle), token: valid},
		{name: "read failure", fail: true},
	}
	for _, test := range rows {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			deviceToken, id := mobileTestDevice(t, home, "iPhone")
			guard, _, output := mobileTestPushGuard(t, home, nil)
			before := mobileTestPushDevicesRaw(t, home)
			var reader io.Reader
			if test.fail {
				reader = mobileTestPushFailReader{}
			} else {
				reader = strings.NewReader(test.body)
			}
			recorder := mobileTestPushCall(t, guard, http.MethodPut, deviceToken, reader)
			mobileTestPushWantError(t, recorder, http.StatusBadRequest, "invalid_input", mobileTestPushInvalidInputMessage)
			if after := mobileTestPushDevicesRaw(t, home); !bytes.Equal(before, after) {
				t.Error("devices.json changed on an invalid body, want nothing stored")
			}
			state := mobileTestPushState(t, home)
			if len(state.Devices) != 1 || state.Devices[0].ID != id || state.Devices[0].PushToken != nil {
				t.Error("state holds a push token after an invalid body, want nothing stored")
			}
			secrets := []string{test.token, deviceToken}
			if test.body != "" {
				secrets = append(secrets, test.body)
			}
			text := mobileTestPushText(output)
			mobileTestPushAbsent(t, "the output", text, secrets...)
			mobileTestPushAbsent(t, "the reply", recorder.Body.String(), secrets...)
		})
	}

	t.Run("exactly 4 KiB accepted", func(t *testing.T) {
		home := t.TempDir()
		deviceToken, id := mobileTestDevice(t, home, "iPhone")
		guard, _, output := mobileTestPushGuard(t, home, nil)
		body := mobileTestPushBodyOfSize(t, mobilePushTokenBodyLimit, mobileTestPushTokenA, "production", mobileTestPushBundle)
		recorder := mobileTestPushCall(t, guard, http.MethodPut, deviceToken, strings.NewReader(body))
		mobileTestPushExpectNoContent(t, recorder)
		stored := mobileTestPushDevice(t, mobileTestPushState(t, home), id).PushToken
		if stored == nil || stored.Token != mobileTestPushTokenA || stored.Environment != "production" || stored.BundleID != mobileTestPushBundle || stored.RegisteredAt == 0 {
			t.Fatalf("stored push token = present %t, want the registration of the 4 KiB body", stored != nil)
		}
		if text := mobileTestPushText(output); text != "" {
			t.Errorf("output length = %d, want none", len(text))
		}
	})
}

// Unknown JSON members are accepted.
func TestMobilePushTokenAcceptsUnknownMembers(t *testing.T) {
	home := t.TempDir()
	token, id := mobileTestDevice(t, home, "iPhone")
	guard, _, output := mobileTestPushGuard(t, home, nil)
	body := `{"token":"` + mobileTestPushTokenA + `","environment":"sandbox","bundleId":"` + mobileTestPushBundle + `","extra":{"nested":true},"count":7}`
	recorder := mobileTestPushCall(t, guard, http.MethodPut, token, strings.NewReader(body))
	mobileTestPushExpectNoContent(t, recorder)
	stored := mobileTestPushDevice(t, mobileTestPushState(t, home), id).PushToken
	if stored == nil || stored.Token != mobileTestPushTokenA || stored.Environment != "sandbox" || stored.BundleID != mobileTestPushBundle || stored.RegisteredAt == 0 {
		t.Fatalf("stored push token = present %t, want the registration", stored != nil)
	}
	if text := mobileTestPushText(output); text != "" {
		t.Errorf("output length = %d, want none", len(text))
	}
}

// A successful PUT is 204 without a body, stores the
// registration with the injected time, writes devices.json 0600 and a repeat
// PUT overwrites it on the same device.
func TestMobilePushTokenRegistration(t *testing.T) {
	home := t.TempDir()
	token, id := mobileTestDevice(t, home, "iPhone")
	now := time.Date(2026, 11, 25, 12, 40, 12, 345_000_000, time.UTC)
	guard, _, output := mobileTestPushGuard(t, home, func() time.Time { return now })
	body := mobileTestPushBodyJSON(t, mobileTestPushTokenA, "sandbox", mobileTestPushBundle)
	recorder := mobileTestPushCall(t, guard, http.MethodPut, token, strings.NewReader(body))
	mobileTestPushExpectNoContent(t, recorder)
	state := mobileTestPushState(t, home)
	if len(state.Devices) != 1 {
		t.Fatalf("devices = %d, want one", len(state.Devices))
	}
	want := mobilePushToken{Token: mobileTestPushTokenA, Environment: "sandbox", BundleID: mobileTestPushBundle, RegisteredAt: now.UnixMilli()}
	stored := state.Devices[0].PushToken
	if stored == nil || *stored != want {
		t.Fatalf("stored push token = present %t, want %+v", stored != nil, want)
	}
	path := filepath.Join(mobileStateDirectory(home), "devices.json")
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat devices.json: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Errorf("devices.json mode = %v, want a regular file 0600", info.Mode())
	}
	reloaded, err := mobileAuthFor(home).mobileReadState()
	if err != nil {
		t.Fatalf("reloading the state: %v", err)
	}
	if len(reloaded.Devices) != 1 || reloaded.Devices[0].ID != id || reloaded.Devices[0].PushToken == nil || *reloaded.Devices[0].PushToken != want {
		t.Errorf("reloaded devices = %d, want the same registration after a restart", len(reloaded.Devices))
	}
	if text := mobileTestPushText(output); text != "" {
		t.Errorf("output length = %d, want none", len(text))
	}

	t.Run("repeat PUT overwrites", func(t *testing.T) {
		now = now.Add(2 * time.Second)
		body = mobileTestPushBodyJSON(t, mobileTestPushTokenB, "production", mobileTestPushBundle)
		recorder := mobileTestPushCall(t, guard, http.MethodPut, token, strings.NewReader(body))
		mobileTestPushExpectNoContent(t, recorder)
		state := mobileTestPushState(t, home)
		if len(state.Devices) != 1 {
			t.Fatalf("devices = %d, want one", len(state.Devices))
		}
		want := mobilePushToken{Token: mobileTestPushTokenB, Environment: "production", BundleID: mobileTestPushBundle, RegisteredAt: now.UnixMilli()}
		stored := state.Devices[0].PushToken
		if stored == nil || *stored != want {
			t.Fatalf("stored push token = present %t, want %+v", stored != nil, want)
		}
		raw := mobileTestPushDevicesRaw(t, home)
		if count := bytes.Count(raw, []byte(`"pushToken"`)); count != 1 {
			t.Errorf("devices.json holds %d pushToken members, want 1", count)
		}
		if bytes.Contains(raw, []byte(mobileTestPushTokenA)) {
			t.Error("devices.json still holds the old push token")
		}
		if text := mobileTestPushText(output); text != "" {
			t.Errorf("output length = %d, want none", len(text))
		}
	})
}

// Device B registering the same (token, environment, bundleId)
// as device A clears A's; a registration that differs in one of the three
// stays.
func TestMobilePushTokenReRegistration(t *testing.T) {
	cases := []struct {
		name        string
		token       string
		environment string
		bundle      string
		clears      bool
	}{
		{name: "identical registration", token: mobileTestPushTokenA, environment: "sandbox", bundle: mobileTestPushBundle, clears: true},
		{name: "different token", token: mobileTestPushTokenB, environment: "sandbox", bundle: mobileTestPushBundle},
		{name: "different environment", token: mobileTestPushTokenA, environment: "production", bundle: mobileTestPushBundle},
		{name: "different bundleId", token: mobileTestPushTokenA, environment: "sandbox", bundle: "com.example.other"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			tokenA, idA := mobileTestDevice(t, home, "iPhone")
			tokenB, idB := mobileTestDevice(t, home, "iPad")
			guard, _, _ := mobileTestPushGuard(t, home, nil)
			first := mobileTestPushBodyJSON(t, mobileTestPushTokenA, "sandbox", mobileTestPushBundle)
			if recorder := mobileTestPushCall(t, guard, http.MethodPut, tokenA, strings.NewReader(first)); recorder.Code != http.StatusNoContent {
				t.Fatalf("registering device A: status = %d, want %d", recorder.Code, http.StatusNoContent)
			}
			second := mobileTestPushBodyJSON(t, test.token, test.environment, test.bundle)
			recorder := mobileTestPushCall(t, guard, http.MethodPut, tokenB, strings.NewReader(second))
			mobileTestPushExpectNoContent(t, recorder)
			state := mobileTestPushState(t, home)
			deviceA := mobileTestPushDevice(t, state, idA)
			deviceB := mobileTestPushDevice(t, state, idB)
			if b := deviceB.PushToken; b == nil || b.Token != test.token || b.Environment != test.environment || b.BundleID != test.bundle {
				t.Fatalf("device B push token = present %t, want the registered triple", b != nil)
			}
			if test.clears {
				if deviceA.PushToken != nil {
					t.Error("device A kept the registration, want it cleared")
				}
				return
			}
			if a := deviceA.PushToken; a == nil || a.Token != mobileTestPushTokenA || a.Environment != "sandbox" || a.BundleID != mobileTestPushBundle {
				t.Errorf("device A push token = present %t, want its registration kept", a != nil)
			}
		})
	}
}

// DELETE answers 204 whether or not the device registered, the
// body is ignored and other devices keep their registrations.
func TestMobilePushTokenDelete(t *testing.T) {
	home := t.TempDir()
	tokenA, idA := mobileTestDevice(t, home, "iPhone")
	tokenB, idB := mobileTestDevice(t, home, "iPad")
	guard, _, output := mobileTestPushGuard(t, home, nil)
	first := mobileTestPushBodyJSON(t, mobileTestPushTokenA, "sandbox", mobileTestPushBundle)
	if recorder := mobileTestPushCall(t, guard, http.MethodPut, tokenA, strings.NewReader(first)); recorder.Code != http.StatusNoContent {
		t.Fatalf("registering device A: status = %d, want %d", recorder.Code, http.StatusNoContent)
	}
	second := mobileTestPushBodyJSON(t, mobileTestPushTokenB, "sandbox", mobileTestPushBundle)
	if recorder := mobileTestPushCall(t, guard, http.MethodPut, tokenB, strings.NewReader(second)); recorder.Code != http.StatusNoContent {
		t.Fatalf("registering device B: status = %d, want %d", recorder.Code, http.StatusNoContent)
	}

	t.Run("registered device with an ignored body", func(t *testing.T) {
		recorder := mobileTestPushCall(t, guard, http.MethodDelete, tokenA, strings.NewReader("not json {{"))
		mobileTestPushExpectNoContent(t, recorder)
		state := mobileTestPushState(t, home)
		if deviceA := mobileTestPushDevice(t, state, idA); deviceA.PushToken != nil {
			t.Error("device A kept its registration, want it removed")
		}
		if b := mobileTestPushDevice(t, state, idB).PushToken; b == nil || b.Token != mobileTestPushTokenB || b.Environment != "sandbox" || b.BundleID != mobileTestPushBundle {
			t.Errorf("device B push token = present %t, want its registration kept", b != nil)
		}
	})

	t.Run("unregistered device ignoring a registration body", func(t *testing.T) {
		body := mobileTestPushBodyJSON(t, mobileTestPushTokenB, "sandbox", mobileTestPushBundle)
		recorder := mobileTestPushCall(t, guard, http.MethodDelete, tokenA, strings.NewReader(body))
		mobileTestPushExpectNoContent(t, recorder)
		state := mobileTestPushState(t, home)
		if deviceA := mobileTestPushDevice(t, state, idA); deviceA.PushToken != nil {
			t.Error("device A gained a registration from the DELETE body, want none")
		}
		if b := mobileTestPushDevice(t, state, idB).PushToken; b == nil || b.Token != mobileTestPushTokenB {
			t.Errorf("device B push token = present %t, want it unchanged", b != nil)
		}
	})

	t.Run("last registered device", func(t *testing.T) {
		recorder := mobileTestPushCall(t, guard, http.MethodDelete, tokenB, nil)
		mobileTestPushExpectNoContent(t, recorder)
		state := mobileTestPushState(t, home)
		if b := mobileTestPushDevice(t, state, idB).PushToken; b != nil {
			t.Error("device B kept its registration, want it removed")
		}
		raw := mobileTestPushDevicesRaw(t, home)
		if bytes.Contains(raw, []byte(`"pushToken"`)) {
			t.Error("devices.json holds a pushToken member after all registrations were removed")
		}
	})

	if text := mobileTestPushText(output); text != "" {
		t.Errorf("output length = %d, want none", len(text))
	}
	mobileTestPushAbsent(t, "the output", mobileTestPushText(output), tokenA, tokenB, mobileTestPushTokenA, mobileTestPushTokenB)
}

// Revoke removes the registration with the device,
// mobileRunDevices never prints a push token and a devices.json written
// without pushToken members stays without them after a rewrite.
func TestMobilePushTokenCommands(t *testing.T) {
	t.Run("revoke removes the registration", func(t *testing.T) {
		home := t.TempDir()
		tokenA, idA := mobileTestDevice(t, home, "iPhone")
		tokenB, idB := mobileTestDevice(t, home, "iPad")
		guard, _, _ := mobileTestPushGuard(t, home, nil)
		for _, item := range []struct{ deviceToken, pushToken string }{
			{tokenA, mobileTestPushTokenA},
			{tokenB, mobileTestPushTokenB},
		} {
			body := mobileTestPushBodyJSON(t, item.pushToken, "sandbox", mobileTestPushBundle)
			if recorder := mobileTestPushCall(t, guard, http.MethodPut, item.deviceToken, strings.NewReader(body)); recorder.Code != http.StatusNoContent {
				t.Fatalf("registering a device: status = %d, want %d", recorder.Code, http.StatusNoContent)
			}
		}
		auth := mobileAuthFor(home)
		var devices strings.Builder
		if err := mobileRunDevices(auth, &devices); err != nil {
			t.Fatalf("mobileRunDevices: %v", err)
		}
		if !strings.Contains(devices.String(), idA) || !strings.Contains(devices.String(), idB) {
			t.Errorf("mobileRunDevices output does not hold both device IDs")
		}
		mobileTestPushAbsent(t, "mobileRunDevices output", devices.String(), mobileTestPushTokenA, mobileTestPushTokenB, tokenA, tokenB)
		var revoked strings.Builder
		if err := mobileRunRevoke(auth, idA, &revoked); err != nil {
			t.Fatalf("mobileRunRevoke: %v", err)
		}
		state := mobileTestPushState(t, home)
		if len(state.Devices) != 1 || state.Devices[0].ID != idB {
			t.Fatalf("devices = %d, want only device %s", len(state.Devices), idB)
		}
		if b := state.Devices[0].PushToken; b == nil || b.Token != mobileTestPushTokenB || b.Environment != "sandbox" || b.BundleID != mobileTestPushBundle {
			t.Errorf("device B push token = present %t, want kept", b != nil)
		}
		raw := mobileTestPushDevicesRaw(t, home)
		if bytes.Contains(raw, []byte(mobileTestPushTokenA)) {
			t.Error("devices.json still holds the revoked device's push token")
		}
		mobileTestPushAbsent(t, "the revoke output", revoked.String(), tokenA, mobileTestPushTokenA)
	})

	t.Run("devices without pushToken keep no member", func(t *testing.T) {
		home := t.TempDir()
		token, id := mobileTestDevice(t, home, "iPhone")
		raw := mobileTestPushDevicesRaw(t, home)
		if bytes.Contains(raw, []byte(`"pushToken"`)) {
			t.Error("devices.json holds a pushToken member, want none")
		}
		state := mobileTestPushState(t, home)
		if len(state.Devices) != 1 || state.Devices[0].ID != id || state.Devices[0].PushToken != nil {
			t.Fatalf("loaded devices = %d, want one device without a push token", len(state.Devices))
		}
		guard, _, _ := mobileTestPushGuard(t, home, nil)
		recorder := mobileTestPushCall(t, guard, http.MethodDelete, token, nil)
		mobileTestPushExpectNoContent(t, recorder)
		if raw := mobileTestPushDevicesRaw(t, home); bytes.Contains(raw, []byte(`"pushToken"`)) {
			t.Error("rewritten devices.json holds a pushToken member, want none")
		}
		state = mobileTestPushState(t, home)
		if len(state.Devices) != 1 || state.Devices[0].ID != id || state.Devices[0].PushToken != nil {
			t.Errorf("rewritten devices = %d, want one device without a push token", len(state.Devices))
		}
	})
}

// Without APNs configuration (bridge.apns == nil) PUT is 204
// and stored, and the notifier has no run.
func TestMobilePushTokenStoresWithoutAPNs(t *testing.T) {
	home := t.TempDir()
	token, id := mobileTestDevice(t, home, "iPhone")
	guard, bridge, output := mobileTestPushGuard(t, home, nil)
	if bridge.apns != nil {
		t.Fatalf("bridge.apns = %t, want nil without APNs configuration", bridge.apns != nil)
	}
	body := mobileTestPushBodyJSON(t, mobileTestPushTokenA, "sandbox", mobileTestPushBundle)
	recorder := mobileTestPushCall(t, guard, http.MethodPut, token, strings.NewReader(body))
	mobileTestPushExpectNoContent(t, recorder)
	stored := mobileTestPushDevice(t, mobileTestPushState(t, home), id).PushToken
	if stored == nil || stored.Token != mobileTestPushTokenA || stored.Environment != "sandbox" || stored.BundleID != mobileTestPushBundle || stored.RegisteredAt == 0 {
		t.Fatalf("stored push token = present %t, want the registration", stored != nil)
	}
	if bridge.notify == nil {
		t.Fatal("bridge.notify = nil, want the notifier")
	}
	bridge.notify.mu.Lock()
	run := bridge.notify.run
	bridge.notify.mu.Unlock()
	if run != nil {
		t.Error("bridge.notify.run is set, want no watch without APNs configuration")
	}
	if text := mobileTestPushText(output); text != "" {
		t.Errorf("output length = %d, want none", len(text))
	}
}
