//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// mobileTestDeviceNow is the pairing time mobileTestDevice writes (14.1).
var mobileTestDeviceNow = time.Date(2026, 11, 25, 12, 40, 12, 0, time.UTC)

// mobileTestDeviceSeed numbers the devices mobileTestDevice pairs (14.1).
var mobileTestDeviceSeed atomic.Uint64

// mobileTestDeviceRand is the test randomness of mobileTestDevice (10, 14.1).
// Every read starts from a new seed, so two devices never share a token or an
// ID, and the same devices pair the same way on every run.
type mobileTestDeviceRand struct{}

func (mobileTestDeviceRand) Read(data []byte) (int, error) {
	seed := mobileTestDeviceSeed.Add(1)
	for index := range data {
		data[index] = byte(seed>>(8*uint(index%8))) + byte(index/8)
	}
	return len(data), nil
}

// mobileTestDevice pairs one device in home through mobileAuth and returns its
// token and ID, for the requests of the tests that go through newMobileHandler
// or runMobile (14.1). The name is "iPhone" when the caller leaves it out. The
// clock and the randomness are the test ones (14.1); each call pairs a device
// with its own token and ID, so two devices never share either.
func mobileTestDevice(t *testing.T, home string, name ...string) (token, id string) {
	t.Helper()
	if len(name) > 1 {
		t.Fatalf("mobileTestDevice takes at most one name, got %d", len(name))
	}
	deviceName := mobilePairDefaultName
	if len(name) == 1 {
		deviceName = name[0]
	}
	auth := mobileAuthFor(home)
	auth.now = func() time.Time { return mobileTestDeviceNow }
	auth.rand = mobileTestDeviceRand{}
	err := auth.mobileUpdateState(func(state *mobileState) error {
		var err error
		if token, err = auth.mobileToken(); err != nil {
			return err
		}
		if id, err = auth.mobileDeviceID(state.Devices); err != nil {
			return err
		}
		state.Devices = append(state.Devices, mobileDevice{
			ID:        id,
			Name:      deviceName,
			TokenHash: mobileTokenHash(token),
			PairedAt:  mobileTimestamp(auth.now()),
		})
		return nil
	})
	if err != nil {
		t.Fatalf("mobileTestDevice: %v", err)
	}
	return token, id
}

// mobileTestGuardRequest sends one authorized request through handler (14.1).
func mobileTestGuardRequest(t *testing.T, handler http.Handler, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// mobileTestGuardAuthFailed requires the 500 auth_failed of 8.2, with the cause
// on the output and the token nowhere.
func mobileTestGuardAuthFailed(t *testing.T, recorder *httptest.ResponseRecorder, output, token string) {
	t.Helper()
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusInternalServerError)
	}
	body := mobileTestErrorBody(t, recorder.Body.Bytes())
	want := map[string]string{"error": "auth_failed", "message": "端末の一覧を読めませんでした。PC で確かめてください"}
	if body["error"] != want["error"] || body["message"] != want["message"] {
		t.Errorf("body = %#v, want %#v", body, want)
	}
	if !strings.Contains(output, "devices.json") {
		t.Errorf("output %q does not name devices.json, want the cause (8.2)", output)
	}
	if strings.Contains(output, token) {
		t.Errorf("output %q holds the token, want it nowhere", output)
	}
}

// T1: a request without a token, with a malformed one or with an unknown one is
// 401 unauthorized on every route, unknown paths included (8.1, 8.2).
func TestMobileGuardRejectsMissingOrUnknownToken(t *testing.T) {
	home := t.TempDir()
	handler := newMobileHandler(home, io.Discard)
	const id = "r-0123456789abcdef.default"
	routes := []struct{ method, path string }{
		{http.MethodGet, "/sessions"},
		{http.MethodPost, "/sessions/" + id + "/open"},
		{http.MethodGet, "/sessions/" + id + "/stream"},
		{http.MethodGet, "/sessions/" + id + "/history"},
		{http.MethodGet, "/unknown"},
	}
	valid := strings.Repeat("A", 43)
	headers := []struct{ name, value string }{
		{name: "no header"},
		{name: "no scheme", value: "Bearer"},
		{name: "empty token", value: "Bearer "},
		{name: "short token", value: "Bearer " + valid[:42]},
		{name: "not base64url", value: "Bearer " + valid[:42] + "+"},
		{name: "other scheme", value: "Basic " + valid},
		{name: "unknown token", value: "Bearer " + valid},
	}
	want := "この端末はペアリングされていないか、PC で無効にされています。PC で unreal-agent mobile pair を実行して、ペアリングし直してください"
	for _, route := range routes {
		for _, header := range headers {
			t.Run(route.method+" "+route.path+" "+header.name, func(t *testing.T) {
				request := httptest.NewRequest(route.method, route.path, nil)
				if header.value != "" {
					request.Header.Set("Authorization", header.value)
				}
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, request)
				if recorder.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
				}
				if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
					t.Errorf("Content-Type = %q, want %q", contentType, "application/json")
				}
				if cache := recorder.Header().Get("Cache-Control"); cache != "no-store" {
					t.Errorf("Cache-Control = %q, want %q", cache, "no-store")
				}
				body := mobileTestErrorBody(t, recorder.Body.Bytes())
				if body["error"] != "unauthorized" || body["message"] != want {
					t.Errorf("body = %#v, want error unauthorized and message %q", body, want)
				}
			})
		}
	}
}

// T2: a paired token lets the routes of stages 3 to 5 through, and an unknown
// path reaches the bridge's own 404 (8.1).
func TestMobileGuardAllowsPairedDevice(t *testing.T) {
	home := t.TempDir()
	token, _ := mobileTestDevice(t, home)
	handler := newMobileHandler(home, io.Discard)
	guard, ok := handler.(mobileGuard)
	if !ok {
		t.Fatalf("newMobileHandler returned %T, want mobileGuard", handler)
	}
	t.Cleanup(guard.bridge.close)
	const id = "r-0123456789abcdef.default"

	t.Run("GET /sessions", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, guard, http.MethodGet, "/sessions", token)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
		}
		if body := recorder.Body.String(); body != `{"sessions":[]}` {
			t.Errorf("body = %q, want %q", body, `{"sessions":[]}`)
		}
	})

	t.Run("GET /commands", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, guard, http.MethodGet, "/commands", token)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
		}
		var reply mobileCommandsReply
		if err := json.Unmarshal(recorder.Body.Bytes(), &reply); err != nil {
			t.Fatalf("body %q: %v", recorder.Body.String(), err)
		}
		if len(reply.Commands) == 0 {
			t.Error("commands are empty, want the list of 3.3")
		}
	})

	t.Run("POST /sessions/{id}/open", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, guard, http.MethodPost, "/sessions/"+id+"/open", token)
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if recorder.Code != http.StatusNotFound || body["error"] != "session_not_found" {
			t.Fatalf("status = %d, body = %#v, want 404 session_not_found", recorder.Code, body)
		}
	})

	t.Run("GET /sessions/{id}/history", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, guard, http.MethodGet, "/sessions/"+id+"/history", token)
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if recorder.Code != http.StatusConflict || body["error"] != "not_open" {
			t.Fatalf("status = %d, body = %#v, want 409 not_open", recorder.Code, body)
		}
	})

	t.Run("unknown path", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, guard, http.MethodGet, "/unknown", token)
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if recorder.Code != http.StatusNotFound || body["error"] != "not_found" {
			t.Fatalf("status = %d, body = %#v, want 404 not_found", recorder.Code, body)
		}
	})
}

// 8.1: /pair is answered without a token, and a method other than POST is the
// pairing route's own 405.
func TestMobileGuardAnswersPairWithoutToken(t *testing.T) {
	home := t.TempDir()
	var output strings.Builder
	handler := newMobileHandler(home, &output)

	t.Run("GET", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/pair", nil))
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d", recorder.Code, http.StatusMethodNotAllowed)
		}
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if body["error"] != "method_not_allowed" {
			t.Errorf("body = %#v, want method_not_allowed", body)
		}
	})

	t.Run("POST without a waiting code", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/pair", strings.NewReader(`{"code":"7KQ2M9XD"}`))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
		}
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if body["error"] != "pair_failed" {
			t.Errorf("body = %#v, want pair_failed, not the guard's unauthorized", body)
		}
	})
}

// T12 (the request part): a devices.json that is a symlink or that is not 0600
// makes the request 500 auth_failed (3.3, 8.2).
func TestMobileGuardFailsOnUnsafeState(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		home := t.TempDir()
		token, _ := mobileTestDevice(t, home)
		path := filepath.Join(mobileStateDirectory(home), "devices.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		target := filepath.Join(filepath.Dir(path), "target-devices.json")
		if err = os.WriteFile(target, data, 0600); err != nil {
			t.Fatalf("writing the symlink target: %v", err)
		}
		if err = os.Remove(path); err != nil {
			t.Fatalf("removing %s: %v", path, err)
		}
		if err = os.Symlink(target, path); err != nil {
			t.Fatalf("linking %s: %v", path, err)
		}
		var output strings.Builder
		recorder := mobileTestGuardRequest(t, newMobileHandler(home, &output), http.MethodGet, "/sessions", token)
		mobileTestGuardAuthFailed(t, recorder, output.String(), token)
	})

	t.Run("0644", func(t *testing.T) {
		home := t.TempDir()
		token, _ := mobileTestDevice(t, home)
		path := filepath.Join(mobileStateDirectory(home), "devices.json")
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatalf("chmod %s: %v", path, err)
		}
		var output strings.Builder
		recorder := mobileTestGuardRequest(t, newMobileHandler(home, &output), http.MethodGet, "/sessions", token)
		mobileTestGuardAuthFailed(t, recorder, output.String(), token)
	})
}

// T17 (the request part): a devices.json that is not JSON makes the request 500
// auth_failed (8.2).
func TestMobileGuardFailsOnUnreadableState(t *testing.T) {
	home := t.TempDir()
	token, _ := mobileTestDevice(t, home)
	path := filepath.Join(mobileStateDirectory(home), "devices.json")
	if err := os.WriteFile(path, []byte(`{"devices": [`), 0600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	var output strings.Builder
	recorder := mobileTestGuardRequest(t, newMobileHandler(home, &output), http.MethodGet, "/sessions", token)
	mobileTestGuardAuthFailed(t, recorder, output.String(), token)
}

// 14.1: mobileTestDevice pairs real devices whose tokens the wrapper accepts.
func TestMobileGuardDeviceFixture(t *testing.T) {
	home := t.TempDir()
	token, id := mobileTestDevice(t, home)
	otherToken, otherID := mobileTestDevice(t, home, "iPad")
	if token == "" || id == "" {
		t.Fatalf("mobileTestDevice returned token %q and ID %q, want both", token, id)
	}
	if token == otherToken || id == otherID {
		t.Fatalf("two devices share a token or an ID: %q and %q", id, otherID)
	}

	directory := mobileStateDirectory(home)
	info, err := os.Stat(directory)
	if err != nil {
		t.Fatalf("stat %s: %v", directory, err)
	}
	if perm := info.Mode().Perm(); perm != 0700 {
		t.Errorf("%s permissions = %04o, want 0700", directory, perm)
	}
	path := filepath.Join(directory, "devices.json")
	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("%s permissions = %04o, want 0600", path, perm)
	}

	devices := []struct{ token, id, name string }{
		{token: token, id: id, name: mobilePairDefaultName},
		{token: otherToken, id: otherID, name: "iPad"},
	}
	auth := mobileAuthFor(home)
	for _, want := range devices {
		device, ok, err := auth.mobileAuthenticate("Bearer " + want.token)
		if err != nil {
			t.Fatalf("mobileAuthenticate for device %s: %v", want.id, err)
		}
		if !ok {
			t.Fatalf("the token of device %s is not accepted", want.id)
		}
		if device.ID != want.id || device.Name != want.name {
			t.Errorf("device = %#v, want ID %s and name %q", device, want.id, want.name)
		}
		if !device.PairedAt.Equal(mobileTestDeviceNow) {
			t.Errorf("device %s paired at %s, want %s", want.id, device.PairedAt, mobileTestDeviceNow)
		}
		if device.TokenHash != mobileTokenHash(want.token) {
			t.Errorf("device %s token hash = %q, want the hash of its token", want.id, device.TokenHash)
		}
	}

	recorder := mobileTestGuardRequest(t, newMobileHandler(home, io.Discard), http.MethodGet, "/sessions", token)
	if recorder.Code != http.StatusOK {
		t.Errorf("GET /sessions with the fixture token = %d, want %d", recorder.Code, http.StatusOK)
	}
}

// T18: the usage line of 6.4 is one text, and a wrong argument count or an
// unknown first argument fails with it.
func TestMobileUsageRejectsArguments(t *testing.T) {
	const want = "usage: unreal-agent mobile [--port <n>] [--tailscale <名前>] [--apns-key-id <ID> --apns-team-id <ID> --apns-key-file <パス>] | unreal-agent mobile pair [--url <URL>] | unreal-agent mobile devices | unreal-agent mobile revoke <id> | unreal-agent mobile setup [--name <名前>] [--port <n>] | unreal-agent mobile uninstall"
	t.Setenv("HOME", mobileTestHome(t))
	mobileTestPairNoTailscale(t)
	probes := [][]string{
		{"pair", "extra"},
		{"pair", "--url"},
		{"pair", "--url", "https://example.test", "extra"},
		{"pair", "--url", ""},
		{"pair", "--foo"},
		{"pair", "--url", "https://example.test", "--url", "https://example.test"},
		{"pair", "--url", "ftp://example.test"},
		{"devices", "extra"},
		{"revoke"},
		{"revoke", "3f9a1c2e", "extra"},
		{"unknown"},
		{"--port", "0", "pair"},
	}
	for _, args := range probes {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			err := runMobile(t.Context(), args, io.Discard)
			if err == nil {
				t.Fatalf("runMobile(%q) = nil, want the usage error", args)
			}
			if err.Error() != want {
				t.Errorf("runMobile(%q) = %q, want %q", args, err, want)
			}
		})
	}
}

// TestMobilePairURLArgument checks that runMobile passes --url to mobile pair
// and prints the QR code for it, and that pair without arguments still works
// (3.1, 3.2).
func TestMobilePairURLArgument(t *testing.T) {
	t.Run("with --url", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("HOME", home)
		mobileTestPairNoTailscale(t)
		const baseURL = "https://phone.example.ts.net"
		var output strings.Builder
		if err := runMobile(t.Context(), []string{"pair", "--url", baseURL}, &output); err != nil {
			t.Fatalf("runMobile(pair --url) = %v, want nil", err)
		}
		display := ""
		for _, line := range strings.Split(output.String(), "\n") {
			if code, ok := strings.CutPrefix(line, "ペアリングコード: "); ok {
				display = code
			}
		}
		if display == "" {
			t.Fatalf("mobile pair printed no code: %q", output.String())
		}
		normalized, ok := mobileNormalizePairCode(display)
		if !ok {
			t.Fatalf("pairing code %q is not canonical", display)
		}
		qrText, err := mobileQRCode(mobileQRPairLink(baseURL, display))
		if err != nil {
			t.Fatalf("mobileQRCode: %v", err)
		}
		want := qrText + "QR の接続先: " + baseURL + "\n"
		if !strings.HasSuffix(output.String(), want) {
			t.Errorf("pair --url output = %q, want the suffix %q", output.String(), want)
		}
		state, err := mobileAuthFor(home).mobileReadState()
		if err != nil {
			t.Fatalf("reading state: %v", err)
		}
		if state.Pairing == nil || state.Pairing.CodeHash != mobilePairHash(normalized) {
			t.Errorf("pairing = %+v, want the hash of the printed code", state.Pairing)
		}
	})

	t.Run("without arguments", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("HOME", home)
		mobileTestPairNoTailscale(t)
		var output strings.Builder
		if err := runMobile(t.Context(), []string{"pair"}, &output); err != nil {
			t.Fatalf("runMobile(pair) = %v, want nil", err)
		}
		if !strings.Contains(output.String(), "接続先が分からないため QR を出せません。--url <接続先の URL> を付けて実行してください\n") {
			t.Errorf("pair output = %q, want the line of 3.1", output.String())
		}
		if strings.Contains(output.String(), "\x1b[") {
			t.Errorf("pair output = %q, want no QR code", output.String())
		}
	})
}
