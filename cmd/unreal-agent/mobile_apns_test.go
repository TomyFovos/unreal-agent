//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

const (
	mobileAPNsTestKeyID    = "ABCDE12345"
	mobileAPNsTestTeamID   = "TEAM123456"
	mobileAPNsTestBundle   = "com.example.app"
	mobileAPNsTestDeviceID = "3f9a1c2e"
)

// mobileAPNsTestHome is a temporary home with sessions prepared for both the
// Linux ledger and the Darwin folders, so mobileFindTarget finds them on both.
type mobileAPNsTestHome struct {
	path   string
	output *mobileTestOutput
	bridge *mobileBridge
	auth   mobileAuth
	states map[string]string
}

// mobileAPNsTestWriteJSON writes a private JSON file under the test home.
func mobileAPNsTestWriteJSON(t *testing.T, path string, value any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

// mobileAPNsTestWriteSession writes an unreadable session file; the ledger
// lists sessions from their names only.
func mobileAPNsTestWriteSession(t *testing.T, sessions, name string) {
	t.Helper()
	if err := os.MkdirAll(sessions, 0700); err != nil {
		t.Fatalf("mkdir %s: %v", sessions, err)
	}
	path := filepath.Join(sessions, name+".session.jsonl")
	if err := os.WriteFile(path, []byte("SESSION_CONTENT_MUST_NOT_BE_READ"), 0600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

// mobileAPNsTestWriteDefaultConfig writes the default runtime configuration
// mobileFolders needs before it reads per-folder configurations on Darwin.
func mobileAPNsTestWriteDefaultConfig(t *testing.T, home string) {
	t.Helper()
	workspace := filepath.Join(home, "workspaces", "default")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatalf("resolve workspace: %v", err)
	}
	path := filepath.Join(home, ".config", "unreal-agent", "runtime.json")
	mobileAPNsTestWriteJSON(t, path, map[string]any{"Runtime": map[string]any{"Version": 1, "Workspace": resolved}})
}

// mobileAPNsTestAddSession prepares one session in its own folder for both
// layouts and returns the state ID (the folder ID of its workspace).
func mobileAPNsTestAddSession(t *testing.T, home, name string) string {
	t.Helper()
	workspace := filepath.Join(home, "workspaces", name)
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatalf("resolve workspace: %v", err)
	}
	state := folderID(resolved)

	// Darwin: a known folder under the default configuration root.
	configDir := filepath.Join(home, ".config", "unreal-agent", "folders", state)
	mobileAPNsTestWriteJSON(t, filepath.Join(configDir, "runtime.json"), map[string]any{
		"Runtime": map[string]any{"Version": 1, "Workspace": resolved},
	})
	folderState := filepath.Join(home, ".local", "state", "unreal-agent", "folders", state)
	mobileAPNsTestWriteJSON(t, filepath.Join(folderState, "folder.json"), map[string]any{"Version": 1, "Workspace": resolved})
	mobileAPNsTestWriteSession(t, filepath.Join(folderState, "sessions"), name)

	// Linux: a configured repository root and its state directory.
	repo := filepath.Join(home, ".config", "unreal-agent-common", "repos", state)
	mobileAPNsTestWriteJSON(t, filepath.Join(repo, "repo.json"), map[string]any{"Version": 1, "Workspace": resolved})
	ledgerState := filepath.Join(home, ".local", "state", "unreal-agent-common", state)
	mobileAPNsTestWriteSession(t, filepath.Join(ledgerState, "sessions"), name)
	return state
}

// mobileAPNsTestEnv is the clean environment a test home is read in.
func mobileAPNsTestEnv(home string) func(string) string {
	return func(key string) string {
		if key == "HOME" {
			return home
		}
		return ""
	}
}

// mobileAPNsTestNewHome creates a test home with the named sessions.
func mobileAPNsTestNewHome(t *testing.T, sessions ...string) *mobileAPNsTestHome {
	t.Helper()
	h := &mobileAPNsTestHome{path: mobileTestHome(t), states: map[string]string{}}
	mobileAPNsTestWriteDefaultConfig(t, h.path)
	for _, name := range sessions {
		h.states[name] = mobileAPNsTestAddSession(t, h.path, name)
	}
	h.auth = mobileAuthFor(h.path)
	h.output = newMobileTestOutput()
	h.bridge = newMobileBridge(h.path, h.output)
	h.bridge.getenv = mobileAPNsTestEnv(h.path)
	t.Cleanup(h.bridge.close)
	return h
}

// mobileAPNsTestFake builds the fake reader with a literal, whose fields are
// the same on both OSes (the constructors differ).
func mobileAPNsTestFake(h *mobileAPNsTestHome, name string, items ...host.HistoryItem) *mobileNotifyFake {
	return &mobileNotifyFake{
		state:      h.states[name],
		name:       name,
		items:      items,
		generation: "generation-1",
		running:    true,
	}
}

// mobileAPNsTestSeed is the input a first sight starts from.
func mobileAPNsTestSeed() host.HistoryItem {
	return mobileNotifyInput(1, inbox.InputExternal)
}

// mobileAPNsTestToken is a 64-character lower-case hexadecimal push token.
func mobileAPNsTestToken(seed byte) string {
	return strings.Repeat(fmt.Sprintf("%02x", seed), 32)
}

// mobileAPNsTestLettersToken is a 64-letter hexadecimal push token, so a reply
// reason carrying it passes the reason shape check.
func mobileAPNsTestLettersToken() string {
	return strings.Repeat("deadbeef", 8)
}

// mobileAPNsTestSigner builds a test signer and its private key; the last
// result lists the textual forms the private key could leak in.
func mobileAPNsTestSigner(t *testing.T) (*mobileAPNsSigner, *ecdsa.PrivateKey, []string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	secrets := mobileAPNsTestKeySecrets(t, key)
	signer := newMobileAPNsSigner(mobileAPNsTestKeyID, mobileAPNsTestTeamID, key)
	return signer, key, secrets
}

// mobileAPNsTestKeySecrets lists the textual forms a private key could leak in.
func mobileAPNsTestKeySecrets(t *testing.T, key *ecdsa.PrivateKey) []string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey: %v", err)
	}
	text := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	secrets := []string{
		base64.StdEncoding.EncodeToString(der),
		string(text),
		hex.EncodeToString(der),
	}
	for _, line := range strings.Split(strings.TrimSpace(string(text)), "\n") {
		secrets = append(secrets, line)
	}
	return secrets
}

// mobileAPNsTestPush is one push registration for a device.
func mobileAPNsTestPush(environment, bundle, token string, registeredAt int64) *mobilePushToken {
	return &mobilePushToken{Token: token, Environment: environment, BundleID: bundle, RegisteredAt: registeredAt}
}

// mobileAPNsTestSetPush stores or clears a device's push registration through
// auth.mobileUpdateState.
func mobileAPNsTestSetPush(t *testing.T, auth mobileAuth, id string, push *mobilePushToken) {
	t.Helper()
	err := auth.mobileUpdateState(func(state *mobileState) error {
		for index := range state.Devices {
			if state.Devices[index].ID != id {
				continue
			}
			if push == nil {
				state.Devices[index].PushToken = nil
			} else {
				stored := *push
				state.Devices[index].PushToken = &stored
			}
			return nil
		}
		device := mobileDevice{
			ID:        id,
			Name:      id,
			TokenHash: mobileTokenHash("device-token-" + id),
			PairedAt:  time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		}
		if push != nil {
			stored := *push
			device.PushToken = &stored
		}
		state.Devices = append(state.Devices, device)
		return nil
	})
	if err != nil {
		t.Fatalf("mobileUpdateState: %v", err)
	}
}

// mobileAPNsTestReadState reads devices.json through auth.
func mobileAPNsTestReadState(t *testing.T, auth mobileAuth) mobileState {
	t.Helper()
	state, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState: %v", err)
	}
	return state
}

// mobileAPNsTestDevicePush returns the push registration of one device.
func mobileAPNsTestDevicePush(t *testing.T, auth mobileAuth, id string) *mobilePushToken {
	t.Helper()
	state := mobileAPNsTestReadState(t, auth)
	for _, device := range state.Devices {
		if device.ID == id {
			if device.PushToken == nil {
				return nil
			}
			stored := *device.PushToken
			return &stored
		}
	}
	return nil
}

// mobileAPNsTestTLS starts a TLS test server with HTTP/2 enabled.
func mobileAPNsTestTLS(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

// mobileAPNsTestClient returns the server client, which never follows a
// redirect.
func mobileAPNsTestClient(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()
	client := server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

// mobileAPNsTestRequest is one request an APNs test server received.
type mobileAPNsTestRequest struct {
	ProtoMajor    int
	Method        string
	Path          string
	Authorization string
	Topic         string
	PushType      string
	Priority      string
	ContentType   string
	Body          string
	ReadErr       error
}

// mobileAPNsTestCapture reads a request for the assertions of a test.
func mobileAPNsTestCapture(r *http.Request) mobileAPNsTestRequest {
	data, err := io.ReadAll(r.Body)
	return mobileAPNsTestRequest{
		ProtoMajor:    r.ProtoMajor,
		Method:        r.Method,
		Path:          r.URL.Path,
		Authorization: r.Header.Get("Authorization"),
		Topic:         r.Header.Get("apns-topic"),
		PushType:      r.Header.Get("apns-push-type"),
		Priority:      r.Header.Get("apns-priority"),
		ContentType:   r.Header.Get("Content-Type"),
		Body:          string(data),
		ReadErr:       err,
	}
}

// mobileAPNsTestPatience is how long a test waits for something that must
// happen. It costs nothing when the code works, and a loaded machine needs it.
const mobileAPNsTestPatience = 10 * time.Second

// mobileAPNsTestNext takes the next captured request within a bounded wait.
func mobileAPNsTestNext(t *testing.T, requests <-chan mobileAPNsTestRequest) mobileAPNsTestRequest {
	t.Helper()
	timer := time.NewTimer(mobileAPNsTestPatience)
	defer timer.Stop()
	select {
	case request := <-requests:
		return request
	case <-timer.C:
		t.Fatal("no APNs request arrived")
		return mobileAPNsTestRequest{}
	}
}

// mobileAPNsTestNone checks that no request waits now.
func mobileAPNsTestNone(t *testing.T, requests <-chan mobileAPNsTestRequest) {
	t.Helper()
	select {
	case request := <-requests:
		t.Fatalf("unexpected APNs request: %+v", request)
	default:
	}
}

// mobileAPNsTestOutputText reads everything written to the bridge output.
func mobileAPNsTestOutputText(o *mobileTestOutput) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buffer.String()
}

// mobileAPNsTestLines splits the output into its log lines.
func mobileAPNsTestLines(output string) []string {
	output = strings.TrimSuffix(output, "\n")
	if output == "" {
		return nil
	}
	return strings.Split(output, "\n")
}

// mobileAPNsTestWait waits for a condition with a bounded poll.
func mobileAPNsTestWait(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(mobileAPNsTestPatience)
	for time.Now().Before(deadline) {
		if done() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// mobileAPNsTestOutputLineCount waits until the output has at least want
// complete lines and then checks that it has exactly want lines.
func mobileAPNsTestOutputLineCount(t *testing.T, o *mobileTestOutput, want int) []string {
	t.Helper()
	mobileAPNsTestWait(t, fmt.Sprintf("%d output lines", want), func() bool {
		return len(mobileAPNsTestLines(mobileAPNsTestOutputText(o))) >= want
	})
	lines := mobileAPNsTestLines(mobileAPNsTestOutputText(o))
	if len(lines) != want {
		t.Fatalf("output has %d lines, want %d: %q", len(lines), want, mobileAPNsTestOutputText(o))
	}
	return lines
}

// mobileAPNsTestNoSecrets checks that the output holds none of the secrets of
// a failed send: the device token, the request URL, the JWT, "bearer" or the
// private key.
func mobileAPNsTestNoSecrets(t *testing.T, output string, keySecrets []string, token, baseURL string, requests []mobileAPNsTestRequest) {
	t.Helper()
	if strings.Contains(strings.ToLower(output), "bearer") {
		t.Fatalf("output %q holds \"bearer\"", output)
	}
	forbidden := []string{token, baseURL, baseURL + "/3/device/" + token}
	forbidden = append(forbidden, keySecrets...)
	for _, request := range requests {
		auth := request.Authorization
		if auth == "" {
			continue
		}
		forbidden = append(forbidden, auth)
		if jwt, ok := strings.CutPrefix(auth, "bearer "); ok {
			forbidden = append(forbidden, jwt)
		}
	}
	for index, value := range forbidden {
		if value != "" && strings.Contains(output, value) {
			t.Fatalf("output %q holds forbidden secret #%d (length %d)", output, index, len(value))
		}
	}
}

// mobileAPNsTestStartSender replaces the fields of a new sender and starts it.
func mobileAPNsTestStartSender(t *testing.T, h *mobileAPNsTestHome, signer *mobileAPNsSigner, client *http.Client, sandboxURL, productionURL string, limit time.Duration) *mobileAPNs {
	t.Helper()
	a := newMobileAPNs(h.bridge, h.auth, signer)
	if client != nil {
		a.client = client
	}
	a.urls = map[string]string{"sandbox": sandboxURL, "production": productionURL}
	if limit != 0 {
		a.limit = limit
	}
	h.bridge.startAPNs(a)
	if h.bridge.apns != a {
		t.Fatalf("startAPNs did not install the sender; output: %q", mobileAPNsTestOutputText(h.output))
	}
	return a
}

// mobileAPNsTestVerifyJWT checks the exact header and claims and the ES256
// signature of one provider token.
func mobileAPNsTestVerifyJWT(t *testing.T, jwt string, key *ecdsa.PrivateKey, iat int64) {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		t.Fatalf("JWT %q does not have three non-empty parts", jwt)
	}
	for _, part := range parts {
		if strings.Contains(part, "=") {
			t.Fatalf("JWT part %q is padded", part)
		}
	}
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("JWT header decoding: %v", err)
	}
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("JWT claims decoding: %v", err)
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("JWT signature decoding: %v", err)
	}
	wantHeader := fmt.Sprintf(`{"alg":"ES256","kid":"%s"}`, mobileAPNsTestKeyID)
	wantClaims := fmt.Sprintf(`{"iss":"%s","iat":%d}`, mobileAPNsTestTeamID, iat)
	if string(header) != wantHeader {
		t.Fatalf("JWT header = %s, want %s", header, wantHeader)
	}
	if string(claims) != wantClaims {
		t.Fatalf("JWT claims = %s, want %s", claims, wantClaims)
	}
	if len(signature) != 64 {
		t.Fatalf("JWT signature length = %d, want 64", len(signature))
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(signature[:32])
	s := new(big.Int).SetBytes(signature[32:])
	if !ecdsa.Verify(&key.PublicKey, digest[:], r, s) {
		t.Fatal("JWT signature does not verify")
	}
}

// mobileAPNsTestVerifyAuthorization checks the Authorization header and
// returns its JWT.
func mobileAPNsTestVerifyAuthorization(t *testing.T, request mobileAPNsTestRequest, key *ecdsa.PrivateKey, iat int64) string {
	t.Helper()
	const prefix = "bearer "
	if !strings.HasPrefix(request.Authorization, prefix) {
		t.Fatalf("Authorization %q does not start with %q", request.Authorization, prefix)
	}
	jwt := strings.TrimPrefix(request.Authorization, prefix)
	mobileAPNsTestVerifyJWT(t, jwt, key, iat)
	return jwt
}

type mobileAPNsTestAlert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type mobileAPNsTestAPS struct {
	Alert mobileAPNsTestAlert `json:"alert"`
	Sound string              `json:"sound"`
}

type mobileAPNsTestPayload struct {
	APS     mobileAPNsTestAPS `json:"aps"`
	Session string            `json:"session"`
}

// mobileAPNsTestWantPayload is the exact JSON payload a push notification must
// carry.
func mobileAPNsTestWantPayload(t *testing.T, title, body, session string) string {
	t.Helper()
	data, err := json.Marshal(mobileAPNsTestPayload{
		APS:     mobileAPNsTestAPS{Alert: mobileAPNsTestAlert{Title: title, Body: body}, Sound: "default"},
		Session: session,
	})
	if err != nil {
		t.Fatalf("marshal expected payload: %v", err)
	}
	return string(data)
}

// mobileAPNsTestSubCounts reads the subscriptions of the notifier's run.
func mobileAPNsTestSubCounts(n *mobileNotifier) (sse, push int, running bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.run == nil {
		return 0, 0, false
	}
	for sub := range n.run.subs {
		if sub.events != nil {
			sse++
		}
		if sub.push != nil {
			push++
		}
	}
	return sse, push, true
}

// mobileAPNsTestWaitSubCounts waits until the notifier's run has the wanted
// subscription counts; running false requires no run.
func mobileAPNsTestWaitSubCounts(t *testing.T, n *mobileNotifier, wantSSE, wantPush int, wantRunning bool) {
	t.Helper()
	mobileAPNsTestWait(t, fmt.Sprintf("notifier subscriptions sse=%d push=%d running=%v", wantSSE, wantPush, wantRunning), func() bool {
		sse, push, running := mobileAPNsTestSubCounts(n)
		return sse == wantSSE && push == wantPush && running == wantRunning
	})
}

// TestMobileAPNsSignerJWT checks the exact JWT shape and many ES256 signatures.
func TestMobileAPNsSignerJWT(t *testing.T) {
	signer, key, _ := mobileAPNsTestSigner(t)
	base := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	seen := map[string]struct{}{}
	for index := 0; index < 64; index++ {
		issued := base.Add(time.Duration(index) * time.Second)
		jwt, err := signer.sign(issued)
		if err != nil {
			t.Fatalf("sign %d: %v", index, err)
		}
		if _, duplicate := seen[jwt]; duplicate {
			t.Fatalf("signature %d repeated a previous token", index)
		}
		seen[jwt] = struct{}{}
		mobileAPNsTestVerifyJWT(t, jwt, key, issued.Unix())
	}

	// The provider path returns the same shape for its first token.
	current := base
	signer.now = func() time.Time { return current }
	jwt, err := signer.provider()
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	mobileAPNsTestVerifyJWT(t, jwt, key, current.Unix())
}

// TestMobileAPNsSignerSignaturePadding checks the 32-byte fields of r and s.
func TestMobileAPNsSignerSignaturePadding(t *testing.T) {
	values := []struct {
		name string
		raw  []byte
	}{
		{name: "one byte", raw: []byte{1}},
		{name: "two bytes", raw: []byte{0x12, 0x34}},
		{name: "thirty-one bytes", raw: []byte{
			0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
			0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10,
			0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18,
			0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
		}},
		{name: "thirty-two bytes", raw: []byte{
			0x80, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88,
			0x89, 0x8a, 0x8b, 0x8c, 0x8d, 0x8e, 0x8f, 0x90,
			0x91, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98,
			0x99, 0x9a, 0x9b, 0x9c, 0x9d, 0x9e, 0x9f, 0xa0,
		}},
	}
	expected := func(raw []byte) []byte {
		out := make([]byte, 32)
		copy(out[32-len(raw):], raw)
		return out
	}
	for _, test := range values {
		t.Run(test.name, func(t *testing.T) {
			left := new(big.Int).SetBytes(test.raw)
			// Check each value in both positions so neither field is reversed.
			for _, pair := range [][2]*big.Int{
				{left, big.NewInt(1)},
				{big.NewInt(1), left},
			} {
				signature := mobileAPNsSignature(pair[0], pair[1])
				if len(signature) != 64 {
					t.Fatalf("signature length = %d, want 64", len(signature))
				}
				wantR, wantS := expected(test.raw), expected([]byte{1})
				if pair[0].Cmp(big.NewInt(1)) == 0 {
					wantR, wantS = expected([]byte{1}), expected(test.raw)
				}
				if !bytes.Equal(signature[:32], wantR) {
					t.Fatalf("r bytes = %x, want %x", signature[:32], wantR)
				}
				if !bytes.Equal(signature[32:], wantS) {
					t.Fatalf("s bytes = %x, want %x", signature[32:], wantS)
				}
			}
		})
	}
}

// TestMobileAPNsSignerCache checks the 45-minute cache by the wall clock.
func TestMobileAPNsSignerCache(t *testing.T) {
	signer, key, _ := mobileAPNsTestSigner(t)
	// time.Date and time.Unix have no monotonic reading, as after a sleep.
	base := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	current := base
	signer.now = func() time.Time { return current }

	first, err := signer.provider()
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	mobileAPNsTestVerifyJWT(t, first, key, base.Unix())

	current = base.Add(44*time.Minute + 59*time.Second)
	got, err := signer.provider()
	if err != nil || got != first {
		t.Fatalf("provider at 44m59s = %q, %v; want the cached token", got, err)
	}

	current = base.Add(45 * time.Minute)
	second, err := signer.provider()
	if err != nil {
		t.Fatalf("provider at 45m: %v", err)
	}
	if second == first {
		t.Fatal("provider at 45m returned the cached token")
	}
	mobileAPNsTestVerifyJWT(t, second, key, current.Unix())

	// A wall clock that jumps hours ahead with no monotonic progress (sleep).
	current = time.Unix(current.Unix()+6*60*60, 0).UTC()
	third, err := signer.provider()
	if err != nil {
		t.Fatalf("provider after sleep: %v", err)
	}
	if third == second {
		t.Fatal("provider after a six-hour wall jump returned the cached token")
	}
	mobileAPNsTestVerifyJWT(t, third, key, current.Unix())

	// Setting the clock back renews too.
	current = time.Unix(current.Unix()-3600, 0).UTC()
	fourth, err := signer.provider()
	if err != nil {
		t.Fatalf("provider after setting the clock back: %v", err)
	}
	if fourth == third {
		t.Fatal("provider after setting the clock back returned the cached token")
	}
	mobileAPNsTestVerifyJWT(t, fourth, key, current.Unix())

	// Even one second back is a negative age and renews.
	current = time.Unix(current.Unix()-1, 0).UTC()
	fifth, err := signer.provider()
	if err != nil {
		t.Fatalf("provider after a one-second back step: %v", err)
	}
	if fifth == fourth {
		t.Fatal("provider after a small back step returned the cached token")
	}
	mobileAPNsTestVerifyJWT(t, fifth, key, current.Unix())
}

// TestMobileAPNsSignerDiscard checks that discard drops only a matching token.
func TestMobileAPNsSignerDiscard(t *testing.T) {
	signer, key, _ := mobileAPNsTestSigner(t)
	current := time.Unix(1770000000, 0).UTC()
	signer.now = func() time.Time { return current }
	first, err := signer.provider()
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	mobileAPNsTestVerifyJWT(t, first, key, current.Unix())

	current = time.Unix(current.Unix()+1, 0).UTC()
	signer.discard("another-token")
	got, err := signer.provider()
	if err != nil || got != first {
		t.Fatalf("discard of another token dropped the cache: %q, %v", got, err)
	}

	current = time.Unix(current.Unix()+1, 0).UTC()
	signer.discard(first)
	second, err := signer.provider()
	if err != nil {
		t.Fatalf("provider after discard: %v", err)
	}
	if second == first {
		t.Fatal("discard(first) did not drop the cached token")
	}
	mobileAPNsTestVerifyJWT(t, second, key, current.Unix())

	// Discarding the old token again must not clear the replacement.
	current = time.Unix(current.Unix()+1, 0).UTC()
	signer.discard(first)
	got, err = signer.provider()
	if err != nil || got != second {
		t.Fatalf("stale discard dropped the new cache: %q, %v", got, err)
	}

	current = time.Unix(current.Unix()+1, 0).UTC()
	signer.discard("")
	got, err = signer.provider()
	if err != nil || got != second {
		t.Fatalf("empty discard dropped the cache: %q, %v", got, err)
	}

	current = time.Unix(current.Unix()+1, 0).UTC()
	signer.discard(second)
	third, err := signer.provider()
	if err != nil {
		t.Fatalf("provider after second discard: %v", err)
	}
	if third == second {
		t.Fatal("discard(second) did not drop the new token")
	}
	mobileAPNsTestVerifyJWT(t, third, key, current.Unix())
}

// mobileAPNsTestOneDevice starts a sender for one device and answers each
// request with handler. The signer's clock is now before it starts.
func mobileAPNsTestOneDevice(t *testing.T, token string, limit time.Duration, now func() time.Time, handler http.HandlerFunc) (*mobileAPNsTestHome, *mobileNotifyFake, *mobileAPNs, *httptest.Server, <-chan mobileAPNsTestRequest, []string) {
	t.Helper()
	h := mobileAPNsTestNewHome(t, "chat")
	fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
	mobileNotifyStreamWatch(t, h.bridge, fake)
	mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))
	requests := make(chan mobileAPNsTestRequest, 16)
	server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
		request := mobileAPNsTestCapture(r)
		requests <- request
		handler(w, r)
	})
	signer, _, _ := mobileAPNsTestSigner(t)
	if now != nil {
		signer.now = now
	}
	keySecrets := mobileAPNsTestKeySecrets(t, signer.key)
	sender := mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, limit)
	mobileNotifyWaitAfter(t, fake, 1)
	return h, fake, sender, server, requests, keySecrets
}

// mobileAPNsTestWithSecret copies the secrets of a test and adds one more.
func mobileAPNsTestWithSecret(keySecrets []string, extra string) []string {
	out := append([]string(nil), keySecrets...)
	return append(out, extra)
}

// mobileAPNsTestDrain reads requests until wantSecond requests carry the
// second payload. A single sender worker sends the first-payload requests of
// one event before any request of the next event.
func mobileAPNsTestDrain(t *testing.T, requests <-chan mobileAPNsTestRequest, first, second string, wantSecond int) ([]mobileAPNsTestRequest, []mobileAPNsTestRequest) {
	t.Helper()
	timer := time.NewTimer(mobileAPNsTestPatience)
	defer timer.Stop()
	var firsts, seconds []mobileAPNsTestRequest
	for len(seconds) < wantSecond {
		select {
		case request := <-requests:
			switch request.Body {
			case first:
				firsts = append(firsts, request)
			case second:
				seconds = append(seconds, request)
			default:
				t.Fatalf("unexpected payload %s", request.Body)
			}
		case <-timer.C:
			t.Fatalf("wanted %d requests with %s; got %d first and %d second", wantSecond, second, len(firsts), len(seconds))
		}
	}
	return firsts, seconds
}

// TestMobileAPNsSendSafeError checks error text with a nested *url.Error.
func TestMobileAPNsSendSafeError(t *testing.T) {
	token := mobileAPNsTestToken(0xa1)
	jwt := "header.claims.signature"
	address := "https://127.0.0.1:12345/3/device/" + token
	inner := &url.Error{Op: "read", URL: address, Err: fmt.Errorf("inner failure %s %s", token, jwt)}
	outer := &url.Error{Op: "Post", URL: address, Err: inner}
	got := mobileAPNsSafeError(outer, token, jwt)
	if want := "inner failure [hidden] [hidden]"; got != want {
		t.Fatalf("mobileAPNsSafeError = %q, want %q", got, want)
	}
	for _, forbidden := range []string{token, jwt, "https://", "127.0.0.1"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("mobileAPNsSafeError = %q holds %q", got, forbidden)
		}
	}

	plain := errors.New("plain " + token)
	if got, want := mobileAPNsSafeError(plain, "", token), "plain [hidden]"; got != want {
		t.Fatalf("mobileAPNsSafeError(plain) = %q, want %q", got, want)
	}
	direct := &url.Error{Op: "Post", URL: address, Err: errors.New("connection refused")}
	if got, want := mobileAPNsSafeError(direct, token, jwt), "connection refused"; got != want {
		t.Fatalf("mobileAPNsSafeError(direct) = %q, want %q", got, want)
	}
	// A *url.Error nested inside another error type is unwrapped too.
	joined := errors.Join(errors.New("outer"), inner)
	got = mobileAPNsSafeError(joined, token, jwt)
	if strings.Contains(got, token) || strings.Contains(got, "https://") {
		t.Fatalf("mobileAPNsSafeError(joined) = %q holds a secret or URL", got)
	}
}

// TestMobileAPNsSendDefaults checks the Apple hosts and client defaults without
// sending a request.
func TestMobileAPNsSendDefaults(t *testing.T) {
	h := mobileAPNsTestNewHome(t)
	signer, _, _ := mobileAPNsTestSigner(t)
	a := newMobileAPNs(h.bridge, h.auth, signer)
	if h.bridge.apns != nil {
		t.Fatal("newMobileAPNs installed the sender on the bridge")
	}
	if a.limit != 10*time.Second {
		t.Fatalf("limit = %v, want 10s", a.limit)
	}
	wantURLs := map[string]string{
		"sandbox":    "https://api.sandbox.push.apple.com",
		"production": "https://api.push.apple.com",
	}
	if len(a.urls) != len(wantURLs) {
		t.Fatalf("urls = %#v, want %#v", a.urls, wantURLs)
	}
	for environment, want := range wantURLs {
		if a.urls[environment] != want {
			t.Fatalf("urls[%q] = %q, want %q", environment, a.urls[environment], want)
		}
	}
	transport, ok := a.client.Transport.(*http.Transport)
	if !ok || !transport.ForceAttemptHTTP2 {
		t.Fatalf("transport = %#v, want ForceAttemptHTTP2", a.client.Transport)
	}
	if a.client.CheckRedirect == nil {
		t.Fatal("CheckRedirect is nil")
	}
	if err := a.client.CheckRedirect(&http.Request{}, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect = %v, want http.ErrUseLastResponse", err)
	}
}

// TestMobileAPNsSendRoutingAndHeaders checks HTTP/2, routing and headers.
func TestMobileAPNsSendRoutingAndHeaders(t *testing.T) {
	h := mobileAPNsTestNewHome(t, "chat")
	fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
	mobileNotifyStreamWatch(t, h.bridge, fake)

	sandboxToken := mobileAPNsTestToken(0xa1)
	productionToken := mobileAPNsTestToken(0xb2)
	mobileAPNsTestSetPush(t, h.auth, "3f9a1c2e", mobileAPNsTestPush("sandbox", "com.example.sandbox", sandboxToken, 1000))
	mobileAPNsTestSetPush(t, h.auth, "4a8b2d3f", mobileAPNsTestPush("production", "com.example.prod", productionToken, 1000))

	sandboxRequests := make(chan mobileAPNsTestRequest, 4)
	sandboxServer := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
		sandboxRequests <- mobileAPNsTestCapture(r)
		w.WriteHeader(http.StatusOK)
	})
	productionRequests := make(chan mobileAPNsTestRequest, 4)
	productionServer := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
		productionRequests <- mobileAPNsTestCapture(r)
		w.WriteHeader(http.StatusOK)
	})

	signer, key, _ := mobileAPNsTestSigner(t)
	issued := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	signer.now = func() time.Time { return issued }
	mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, sandboxServer), sandboxServer.URL, productionServer.URL, 0)
	mobileNotifyWaitAfter(t, fake, 1)
	fake.add(mobileNotifyMessage(2, "done"))

	sandboxRequest := mobileAPNsTestNext(t, sandboxRequests)
	productionRequest := mobileAPNsTestNext(t, productionRequests)
	session := mobileSessionID(fake.state, fake.name)
	wantBody := mobileAPNsTestWantPayload(t, "chat", "応答が完了しました", session)
	for _, check := range []struct {
		name    string
		request mobileAPNsTestRequest
		token   string
		topic   string
	}{
		{name: "sandbox", request: sandboxRequest, token: sandboxToken, topic: "com.example.sandbox"},
		{name: "production", request: productionRequest, token: productionToken, topic: "com.example.prod"},
	} {
		request := check.request
		if request.ReadErr != nil {
			t.Fatalf("%s body read: %v", check.name, request.ReadErr)
		}
		if request.ProtoMajor != 2 {
			t.Fatalf("%s ProtoMajor = %d, want 2", check.name, request.ProtoMajor)
		}
		if request.Method != http.MethodPost {
			t.Fatalf("%s method = %q, want POST", check.name, request.Method)
		}
		if want := "/3/device/" + check.token; request.Path != want {
			t.Fatalf("%s path = %q, want %q", check.name, request.Path, want)
		}
		mobileAPNsTestVerifyAuthorization(t, request, key, issued.Unix())
		if request.Topic != check.topic {
			t.Fatalf("%s apns-topic = %q, want %q", check.name, request.Topic, check.topic)
		}
		if request.PushType != "alert" {
			t.Fatalf("%s apns-push-type = %q, want alert", check.name, request.PushType)
		}
		if request.Priority != "10" {
			t.Fatalf("%s apns-priority = %q, want 10", check.name, request.Priority)
		}
		if request.ContentType != "application/json" {
			t.Fatalf("%s Content-Type = %q, want application/json", check.name, request.ContentType)
		}
		if request.Body != wantBody {
			t.Fatalf("%s payload = %s, want %s", check.name, request.Body, wantBody)
		}
	}
	mobileAPNsTestNone(t, sandboxRequests)
	mobileAPNsTestNone(t, productionRequests)
}

// TestMobileAPNsSendPayload checks the exact payload from history items through
// the notifier and sender.
func TestMobileAPNsSendPayload(t *testing.T) {
	rows := []struct {
		name    string
		trigger func(fake *mobileNotifyFake)
		title   string
		body    string
	}{
		{name: "response done", trigger: func(fake *mobileNotifyFake) { fake.add(mobileNotifyMessage(2, "done")) }, title: "chat", body: "応答が完了しました"},
		{name: "approval", trigger: func(fake *mobileNotifyFake) { fake.setPending("operation-1") }, title: "chat", body: "承認待ちがあります"},
		{name: "confirm", trigger: func(fake *mobileNotifyFake) {
			fake.add(mobileNotifyMessage(2, "【要確認】このままでよいですか"))
		}, title: "chat", body: "確認が必要です"},
		{name: "report", trigger: func(fake *mobileNotifyFake) { fake.add(mobileNotifyMessage(2, "【報告】終わりました")) }, title: "chat", body: "応答が完了しました"},
		{name: "failure", trigger: func(fake *mobileNotifyFake) { fake.add(mobileNotifyFailure(2)) }, title: "chat", body: "エラーが発生しました"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			h := mobileAPNsTestNewHome(t, "chat")
			fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
			mobileNotifyStreamWatch(t, h.bridge, fake)
			token := mobileAPNsTestToken(0xa1)
			mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))
			requests := make(chan mobileAPNsTestRequest, 4)
			server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
				requests <- mobileAPNsTestCapture(r)
				w.WriteHeader(http.StatusOK)
			})
			signer, _, _ := mobileAPNsTestSigner(t)
			mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
			mobileNotifyWaitAfter(t, fake, 1)
			row.trigger(fake)
			request := mobileAPNsTestNext(t, requests)
			want := mobileAPNsTestWantPayload(t, row.title, row.body, mobileSessionID(fake.state, fake.name))
			if request.Body != want {
				t.Fatalf("payload = %s, want %s", request.Body, want)
			}
		})
	}

	t.Run("title needs SafeText", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		token := mobileAPNsTestToken(0xa1)
		mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))
		requests := make(chan mobileAPNsTestRequest, 4)
		server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			requests <- mobileAPNsTestCapture(r)
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		// No list entry: observeReader is called directly with a name that
		// needs tui.SafeText (a ledger name holds only safe characters).
		n := newMobileNotifier(h.bridge)
		n.poll = 5 * time.Millisecond
		n.list = func(context.Context) ([]mobileSession, error) { return nil, nil }
		n.reader = func(string) mobileNotifyReader {
			return mobileNotifyFailReader{errors.New("no reader")}
		}
		h.bridge.notify = n
		mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
		mobileAPNsTestWait(t, "the push subscription", func() bool {
			_, push, running := mobileAPNsTestSubCounts(n)
			return running && push == 1
		})
		n.mu.Lock()
		run := n.run
		n.mu.Unlock()
		state := h.states["chat"]
		weird := "chat\u0007\u202e"
		fake := &mobileNotifyFake{state: state, name: weird, items: []host.HistoryItem{mobileAPNsTestSeed()}, generation: "generation-1", running: true}
		entry := mobileSession{name: weird, state: state, workspace: "/work", instance: "default"}
		states := map[string]*mobileNotifyState{}
		n.observeReader(t.Context(), run, states, entry, fake)
		fake.add(mobileNotifyMessage(2, "done"))
		n.observeReader(t.Context(), run, states, entry, fake)
		request := mobileAPNsTestNext(t, requests)
		want := mobileAPNsTestWantPayload(t, "chat", "応答が完了しました", mobileSessionID(state, weird))
		if request.Body != want {
			t.Fatalf("payload = %s, want %s", request.Body, want)
		}
	})

	for _, blank := range []struct {
		name    string
		session string
	}{
		{name: "blank session name", session: ""},
		{name: "whitespace session name", session: " \t "},
	} {
		t.Run(blank.name, func(t *testing.T) {
			h := mobileAPNsTestNewHome(t, "chat")
			fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
			mobileNotifyStreamWatch(t, h.bridge, fake)
			token := mobileAPNsTestToken(0xa1)
			mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))
			requests := make(chan mobileAPNsTestRequest, 4)
			server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
				requests <- mobileAPNsTestCapture(r)
				w.WriteHeader(http.StatusOK)
			})
			signer, _, _ := mobileAPNsTestSigner(t)
			sender := mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
			mobileNotifyWaitAfter(t, fake, 1)
			session := mobileSessionID(fake.state, fake.name)
			sender.deliver(t.Context(), mobilePushEvent{Kind: mobileNotifyTurn, Session: session, SessionName: blank.session, Body: "応答が完了しました"})
			request := mobileAPNsTestNext(t, requests)
			want := mobileAPNsTestWantPayload(t, session, "応答が完了しました", session)
			if request.Body != want {
				t.Fatalf("payload = %s, want %s", request.Body, want)
			}
		})
	}
}

// TestMobileAPNsSendExpiredProviderToken checks the single retry on an expired
// provider token.
func TestMobileAPNsSendExpiredProviderToken(t *testing.T) {
	base := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)

	t.Run("expired once is resent with a new JWT", func(t *testing.T) {
		token := mobileAPNsTestToken(0xa1)
		var mu sync.Mutex
		now := base
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		var attempts atomic.Int32
		h, fake, sender, server, requests, keySecrets := mobileAPNsTestOneDevice(t, token, 0, clock, func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				mu.Lock()
				now = now.Add(time.Second)
				mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"reason":"ExpiredProviderToken"}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		fake.add(mobileNotifyMessage(2, "done"))
		first := mobileAPNsTestNext(t, requests)
		second := mobileAPNsTestNext(t, requests)
		// The server hands out a request before it counts it.
		mobileAPNsTestWait(t, "the second attempt", func() bool { return attempts.Load() == 2 })
		jwtOne := mobileAPNsTestVerifyAuthorization(t, first, sender.signer.key, base.Unix())
		jwtTwo := mobileAPNsTestVerifyAuthorization(t, second, sender.signer.key, base.Add(time.Second).Unix())
		if jwtOne == jwtTwo {
			t.Fatal("the retry did not use a newly signed JWT")
		}
		if got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID); got == nil || got.Token != token {
			t.Fatalf("push token after the retry = %+v, want kept", got)
		}
		if output := mobileAPNsTestOutputText(h.output); output != "" {
			t.Fatalf("output after a successful retry = %q, want empty", output)
		}
		mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, token, server.URL, []mobileAPNsTestRequest{first, second})
	})

	t.Run("second expired is not resent", func(t *testing.T) {
		token := mobileAPNsTestToken(0xa1)
		var mu sync.Mutex
		now := base
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		var attempts atomic.Int32
		h, fake, _, server, requests, keySecrets := mobileAPNsTestOneDevice(t, token, 0, clock, func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				mu.Lock()
				now = now.Add(time.Second)
				mu.Unlock()
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"reason":"ExpiredProviderToken"}`)
		})
		fake.add(mobileNotifyMessage(2, "done"))
		first := mobileAPNsTestNext(t, requests)
		second := mobileAPNsTestNext(t, requests)
		lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
		if !strings.Contains(lines[0], "APNs answered 403 (ExpiredProviderToken)") {
			t.Fatalf("log line = %q, want APNs answered 403 (ExpiredProviderToken)", lines[0])
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2 (no third)", got)
		}
		jwtOne := strings.TrimPrefix(first.Authorization, "bearer ")
		jwtTwo := strings.TrimPrefix(second.Authorization, "bearer ")
		if jwtOne == jwtTwo || jwtOne == "" || jwtTwo == "" {
			t.Fatal("the second attempt did not use a newly signed JWT")
		}
		if got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID); got == nil || got.Token != token {
			t.Fatalf("push token after 403 = %+v, want kept", got)
		}
		mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, token, server.URL, []mobileAPNsTestRequest{first, second})
	})

	t.Run("another forbidden reason is not resent", func(t *testing.T) {
		token := mobileAPNsTestToken(0xa1)
		var attempts atomic.Int32
		h, fake, _, server, requests, keySecrets := mobileAPNsTestOneDevice(t, token, 0, nil, func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"reason":"InvalidProviderToken"}`)
		})
		fake.add(mobileNotifyMessage(2, "done"))
		first := mobileAPNsTestNext(t, requests)
		lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
		if !strings.Contains(lines[0], "APNs answered 403 (InvalidProviderToken)") {
			t.Fatalf("log line = %q, want APNs answered 403 (InvalidProviderToken)", lines[0])
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
		if got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID); got == nil || got.Token != token {
			t.Fatalf("push token after another 403 = %+v, want kept", got)
		}
		mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, token, server.URL, []mobileAPNsTestRequest{first})
	})
}

// TestMobileAPNsSendTargets checks deduplication and revoking a device between
// two sends of one event.
func TestMobileAPNsSendTargets(t *testing.T) {
	t.Run("same registration gets one request", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		mobileNotifyStreamWatch(t, h.bridge, fake)
		token := mobileAPNsTestToken(0xa1)
		mobileAPNsTestSetPush(t, h.auth, "3f9a1c2e", mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))
		mobileAPNsTestSetPush(t, h.auth, "4a8b2d3f", mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 2000))
		requests := make(chan mobileAPNsTestRequest, 16)
		server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			requests <- mobileAPNsTestCapture(r)
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
		mobileNotifyWaitAfter(t, fake, 1)
		session := mobileSessionID(fake.state, fake.name)
		wantDone := mobileAPNsTestWantPayload(t, "chat", "応答が完了しました", session)
		wantApproval := mobileAPNsTestWantPayload(t, "chat", "承認待ちがあります", session)
		fake.add(mobileNotifyMessage(2, "done"))
		fake.setPending("operation-1")
		firsts, seconds := mobileAPNsTestDrain(t, requests, wantDone, wantApproval, 1)
		if len(firsts) != 1 {
			t.Fatalf("done requests = %d, want 1 (one registration)", len(firsts))
		}
		if len(seconds) != 1 {
			t.Fatalf("approval requests = %d, want 1 (one registration)", len(seconds))
		}
		for _, request := range append(firsts, seconds...) {
			if want := "/3/device/" + token; request.Path != want {
				t.Fatalf("path = %q, want %q", request.Path, want)
			}
		}
	})

	t.Run("different registrations get two requests", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		mobileNotifyStreamWatch(t, h.bridge, fake)
		firstToken := mobileAPNsTestToken(0xa1)
		secondToken := mobileAPNsTestToken(0xb2)
		mobileAPNsTestSetPush(t, h.auth, "3f9a1c2e", mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, firstToken, 1000))
		mobileAPNsTestSetPush(t, h.auth, "4a8b2d3f", mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, secondToken, 1000))
		requests := make(chan mobileAPNsTestRequest, 16)
		server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			requests <- mobileAPNsTestCapture(r)
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
		mobileNotifyWaitAfter(t, fake, 1)
		session := mobileSessionID(fake.state, fake.name)
		wantDone := mobileAPNsTestWantPayload(t, "chat", "応答が完了しました", session)
		wantApproval := mobileAPNsTestWantPayload(t, "chat", "承認待ちがあります", session)
		fake.add(mobileNotifyMessage(2, "done"))
		fake.setPending("operation-1")
		firsts, seconds := mobileAPNsTestDrain(t, requests, wantDone, wantApproval, 2)
		if len(firsts) != 2 || len(seconds) != 2 {
			t.Fatalf("requests = %d done and %d approval, want 2 and 2", len(firsts), len(seconds))
		}
		paths := map[string]bool{"/3/device/" + firstToken: true, "/3/device/" + secondToken: true}
		for _, request := range append(firsts, seconds...) {
			if !paths[request.Path] {
				t.Fatalf("unexpected path %q", request.Path)
			}
		}
	})

	t.Run("device revoked between two sends gets none", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		mobileNotifyStreamWatch(t, h.bridge, fake)
		firstToken := mobileAPNsTestToken(0xa1)
		secondToken := mobileAPNsTestToken(0xb2)
		mobileAPNsTestSetPush(t, h.auth, "3f9a1c2e", mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, firstToken, 1000))
		mobileAPNsTestSetPush(t, h.auth, "4a8b2d3f", mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, secondToken, 1000))
		requests := make(chan mobileAPNsTestRequest, 16)
		session := mobileSessionID(fake.state, fake.name)
		wantDone := mobileAPNsTestWantPayload(t, "chat", "応答が完了しました", session)
		wantApproval := mobileAPNsTestWantPayload(t, "chat", "承認待ちがあります", session)
		var revoked atomic.Bool
		server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			request := mobileAPNsTestCapture(r)
			if request.Body == wantDone && revoked.CompareAndSwap(false, true) {
				// Another process revokes the second device while this request is in flight.
				err := mobileAuthFor(h.path).mobileUpdateState(func(state *mobileState) error {
					kept := state.Devices[:0]
					for _, device := range state.Devices {
						if device.ID != "4a8b2d3f" {
							kept = append(kept, device)
						}
					}
					state.Devices = kept
					return nil
				})
				if err != nil {
					t.Errorf("revoking the second device: %v", err)
				}
			}
			requests <- request
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
		mobileNotifyWaitAfter(t, fake, 1)
		fake.add(mobileNotifyMessage(2, "done"))
		fake.setPending("operation-1")
		firsts, seconds := mobileAPNsTestDrain(t, requests, wantDone, wantApproval, 1)
		if len(firsts) != 1 {
			t.Fatalf("done requests = %d, want 1 (revoked device gets none)", len(firsts))
		}
		if len(seconds) != 1 {
			t.Fatalf("approval requests = %d, want 1 (revoked device gets none)", len(seconds))
		}
		for _, request := range append(firsts, seconds...) {
			if want := "/3/device/" + firstToken; request.Path != want {
				t.Fatalf("path = %q, want only the first device %q", request.Path, want)
			}
		}
		state := mobileAPNsTestReadState(t, h.auth)
		for _, device := range state.Devices {
			if device.ID == "4a8b2d3f" {
				t.Fatal("the revoked device is still in devices.json")
			}
		}
	})
}

// TestMobileAPNsSendForget checks 410 and 400 removal rules.
func TestMobileAPNsSendForget(t *testing.T) {
	rows := []struct {
		name   string
		status int
		body   string
		remove bool
		reason string
	}{
		{name: "410 timestamp equal removes", status: http.StatusGone, body: `{"reason":"Unregistered","timestamp":1000}`, remove: true, reason: "Unregistered"},
		{name: "410 timestamp newer removes", status: http.StatusGone, body: `{"reason":"Unregistered","timestamp":1500}`, remove: true, reason: "Unregistered"},
		{name: "410 timestamp older keeps", status: http.StatusGone, body: `{"reason":"Unregistered","timestamp":999}`, remove: false},
		{name: "410 without timestamp removes", status: http.StatusGone, body: `{"reason":"Unregistered"}`, remove: true, reason: "Unregistered"},
		{name: "400 BadDeviceToken removes", status: http.StatusBadRequest, body: `{"reason":"BadDeviceToken"}`, remove: true, reason: "BadDeviceToken"},
		{name: "400 DeviceTokenNotForTopic removes", status: http.StatusBadRequest, body: `{"reason":"DeviceTokenNotForTopic"}`, remove: true, reason: "DeviceTokenNotForTopic"},
		{name: "400 other reason keeps", status: http.StatusBadRequest, body: `{"reason":"BadTopic"}`, remove: false},
	}
	for _, test := range rows {
		t.Run(test.name, func(t *testing.T) {
			h := mobileAPNsTestNewHome(t, "chat")
			fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
			notify := mobileNotifyStreamWatch(t, h.bridge, fake)
			token := mobileAPNsTestToken(0xa1)
			mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))
			requests := make(chan mobileAPNsTestRequest, 16)
			var count atomic.Int32
			server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
				request := mobileAPNsTestCapture(r)
				requests <- request
				if count.Add(1) == 1 {
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, test.body)
					return
				}
				w.WriteHeader(http.StatusOK)
			})
			signer, _, _ := mobileAPNsTestSigner(t)
			keySecrets := mobileAPNsTestKeySecrets(t, signer.key)
			mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
			mobileNotifyWaitAfter(t, fake, 1)
			session := mobileSessionID(fake.state, fake.name)
			wantDone := mobileAPNsTestWantPayload(t, "chat", "応答が完了しました", session)
			wantApproval := mobileAPNsTestWantPayload(t, "chat", "承認待ちがあります", session)
			fake.add(mobileNotifyMessage(2, "done"))
			fake.setPending("operation-1")
			if test.remove {
				first := mobileAPNsTestNext(t, requests)
				lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
				want := fmt.Sprintf("mobile: removed the push token of device %s: %s", mobileAPNsTestDeviceID, test.reason)
				if lines[0] != want {
					t.Fatalf("output line = %q, want %q", lines[0], want)
				}
				mobileAPNsTestWaitSubCounts(t, notify, 0, 0, false)
				if _, push, running := mobileAPNsTestSubCounts(notify); push != 0 || running {
					t.Fatalf("notifier running=%v push=%d after the last token was removed", running, push)
				}
				if got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID); got != nil {
					t.Fatalf("push token after removal = %+v, want nil", got)
				}
				mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, token, server.URL, []mobileAPNsTestRequest{first})
				return
			}
			firsts, seconds := mobileAPNsTestDrain(t, requests, wantDone, wantApproval, 1)
			if len(firsts) != 1 || len(seconds) != 1 {
				t.Fatalf("requests = %d done and %d approval, want 1 and 1", len(firsts), len(seconds))
			}
			got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID)
			if got == nil || got.Token != token {
				t.Fatalf("push token after a kept reply = %+v, want kept", got)
			}
			if test.status == http.StatusBadRequest {
				lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
				if !strings.Contains(lines[0], "APNs answered 400 (BadTopic)") {
					t.Fatalf("log line = %q, want APNs answered 400 (BadTopic)", lines[0])
				}
			} else if lines := mobileAPNsTestLines(mobileAPNsTestOutputText(h.output)); len(lines) != 0 {
				t.Fatalf("output after a kept 410 = %q, want empty", lines)
			}
			mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, token, server.URL, append(firsts, seconds...))
		})
	}

	t.Run("only exact registration is removed", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		mobileNotifyStreamWatch(t, h.bridge, fake)
		targetToken := mobileAPNsTestToken(0xa1)
		otherToken := mobileAPNsTestToken(0xb2)
		mobileAPNsTestSetPush(t, h.auth, "11111111", mobileAPNsTestPush("sandbox", "com.example.one", targetToken, 1000))
		mobileAPNsTestSetPush(t, h.auth, "22222222", mobileAPNsTestPush("sandbox", "com.example.two", targetToken, 1000))
		mobileAPNsTestSetPush(t, h.auth, "33333333", mobileAPNsTestPush("production", "com.example.one", targetToken, 1000))
		mobileAPNsTestSetPush(t, h.auth, "44444444", mobileAPNsTestPush("sandbox", "com.example.one", otherToken, 1000))

		requests := make(chan mobileAPNsTestRequest, 32)
		sandboxServer := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			request := mobileAPNsTestCapture(r)
			requests <- request
			if request.Topic == "com.example.one" && strings.HasSuffix(request.Path, "/"+targetToken) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"reason":"BadDeviceToken"}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		productionServer := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			requests <- mobileAPNsTestCapture(r)
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		keySecrets := mobileAPNsTestKeySecrets(t, signer.key)
		mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, sandboxServer), sandboxServer.URL, productionServer.URL, 0)
		mobileNotifyWaitAfter(t, fake, 1)
		session := mobileSessionID(fake.state, fake.name)
		wantDone := mobileAPNsTestWantPayload(t, "chat", "応答が完了しました", session)
		wantConfirm := mobileAPNsTestWantPayload(t, "chat", "確認が必要です", session)
		fake.add(mobileNotifyMessage(2, "done"))
		fake.add(mobileNotifyMessage(3, "【要確認】まだですか"))
		firsts, seconds := mobileAPNsTestDrain(t, requests, wantDone, wantConfirm, 3)
		if len(firsts) != 4 {
			t.Fatalf("first event requests = %d, want 4 registrations", len(firsts))
		}
		if len(seconds) != 3 {
			t.Fatalf("second event requests = %d, want 3 remaining registrations", len(seconds))
		}
		lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
		const wantLine = "mobile: removed the push token of device 11111111: BadDeviceToken"
		if lines[0] != wantLine {
			t.Fatalf("output line = %q, want %q", lines[0], wantLine)
		}
		state := mobileAPNsTestReadState(t, h.auth)
		remaining := map[string]bool{}
		for _, device := range state.Devices {
			if device.PushToken != nil {
				remaining[device.ID] = true
			}
		}
		if remaining["11111111"] {
			t.Fatal("the exact matching device was not removed")
		}
		for _, id := range []string{"22222222", "33333333", "44444444"} {
			if !remaining[id] {
				t.Fatalf("device %s with a different registration was removed", id)
			}
		}
		seen := append(firsts, seconds...)
		for _, check := range []struct {
			token string
			url   string
		}{
			{token: targetToken, url: sandboxServer.URL},
			{token: targetToken, url: productionServer.URL},
			{token: otherToken, url: sandboxServer.URL},
		} {
			mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, check.token, check.url, seen)
		}
	})

	t.Run("new token while old request is in flight is kept", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		mobileNotifyStreamWatch(t, h.bridge, fake)
		oldToken := mobileAPNsTestToken(0xa1)
		newToken := mobileAPNsTestToken(0xc3)
		mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, oldToken, 1000))
		requests := make(chan mobileAPNsTestRequest, 16)
		server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			request := mobileAPNsTestCapture(r)
			if strings.HasSuffix(request.Path, "/"+oldToken) {
				// The app registers a new token while the old request is in flight.
				err := mobileAuthFor(h.path).mobileUpdateState(func(state *mobileState) error {
					for index := range state.Devices {
						if state.Devices[index].ID == mobileAPNsTestDeviceID {
							state.Devices[index].PushToken = &mobilePushToken{
								Token: newToken, Environment: "sandbox", BundleID: mobileAPNsTestBundle, RegisteredAt: 2000,
							}
						}
					}
					return nil
				})
				if err != nil {
					t.Errorf("mobileUpdateState: %v", err)
				}
				requests <- request
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"reason":"BadDeviceToken"}`)
				return
			}
			requests <- request
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		keySecrets := mobileAPNsTestKeySecrets(t, signer.key)
		mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
		mobileNotifyWaitAfter(t, fake, 1)
		session := mobileSessionID(fake.state, fake.name)
		wantDone := mobileAPNsTestWantPayload(t, "chat", "応答が完了しました", session)
		wantApproval := mobileAPNsTestWantPayload(t, "chat", "承認待ちがあります", session)
		fake.add(mobileNotifyMessage(2, "done"))
		fake.setPending("operation-1")
		firsts, seconds := mobileAPNsTestDrain(t, requests, wantDone, wantApproval, 1)
		if len(firsts) != 1 || len(seconds) != 1 {
			t.Fatalf("requests = %d done and %d approval, want 1 and 1", len(firsts), len(seconds))
		}
		if want := "/3/device/" + oldToken; firsts[0].Path != want {
			t.Fatalf("first path = %q, want %q", firsts[0].Path, want)
		}
		if want := "/3/device/" + newToken; seconds[0].Path != want {
			t.Fatalf("second path = %q, want %q (the new token)", seconds[0].Path, want)
		}
		got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID)
		if got == nil || got.Token != newToken || got.RegisteredAt != 2000 {
			t.Fatalf("push registration = %+v, want the new registration", got)
		}
		if lines := mobileAPNsTestLines(mobileAPNsTestOutputText(h.output)); len(lines) != 0 {
			t.Fatalf("output after keeping the new token = %q, want empty", lines)
		}
		seen := []mobileAPNsTestRequest{firsts[0], seconds[0]}
		mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, oldToken, server.URL, seen)
		mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, newToken, server.URL, seen)
	})
}

// TestMobileAPNsSendFailures checks that every failure logs once, keeps the
// token and lets the next event through.
func TestMobileAPNsSendFailures(t *testing.T) {
	statuses := []struct {
		name   string
		status int
		body   string
		reason string
	}{
		{name: "429", status: http.StatusTooManyRequests, body: `{"reason":"TooManyRequests"}`, reason: "TooManyRequests"},
		{name: "500", status: http.StatusInternalServerError, body: `{"reason":"InternalServerError"}`, reason: "InternalServerError"},
		{name: "503", status: http.StatusServiceUnavailable, body: `{"reason":"ServiceUnavailable"}`, reason: "ServiceUnavailable"},
		{name: "302", status: http.StatusFound, body: ``, reason: "unknown reason"},
	}
	for _, test := range statuses {
		t.Run(test.name, func(t *testing.T) {
			token := mobileAPNsTestToken(0xa1)
			var attempts atomic.Int32
			h, fake, _, server, requests, keySecrets := mobileAPNsTestOneDevice(t, token, 0, nil, func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					if test.status == http.StatusFound {
						w.Header().Set("Location", "/redirected")
					}
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, test.body)
					return
				}
				w.WriteHeader(http.StatusOK)
			})
			session := mobileSessionID(fake.state, fake.name)
			wantDone := mobileAPNsTestWantPayload(t, "chat", "応答が完了しました", session)
			wantApproval := mobileAPNsTestWantPayload(t, "chat", "承認待ちがあります", session)
			fake.add(mobileNotifyMessage(2, "done"))
			fake.setPending("operation-1")
			firsts, seconds := mobileAPNsTestDrain(t, requests, wantDone, wantApproval, 1)
			if len(firsts) != 1 || len(seconds) != 1 {
				t.Fatalf("requests = %d done and %d approval, want 1 and 1", len(firsts), len(seconds))
			}
			lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
			wantReason := fmt.Sprintf("APNs answered %d (%s)", test.status, test.reason)
			if !strings.Contains(lines[0], "mobile: sending a push notification to device 3f9a1c2e failed:") {
				t.Fatalf("log line = %q, want the failure line", lines[0])
			}
			if !strings.Contains(lines[0], wantReason) {
				t.Fatalf("log line = %q, want %q", lines[0], wantReason)
			}
			mobileAPNsTestWait(t, "two attempts after the next event", func() bool { return attempts.Load() == 2 })
			if got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID); got == nil || got.Token != token {
				t.Fatalf("token after %d = %+v, want kept", test.status, got)
			}
			mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, token, server.URL, append(firsts, seconds...))
		})
	}

	t.Run("closed server", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		mobileNotifyStreamWatch(t, h.bridge, fake)
		token := mobileAPNsTestToken(0xa1)
		mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))
		closedServer := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {})
		client := mobileAPNsTestClient(t, closedServer)
		counting := &mobileAPNsTestCountingTransport{base: client.Transport}
		client.Transport = counting
		closedURL := closedServer.URL
		closedServer.Close()
		signer, _, _ := mobileAPNsTestSigner(t)
		keySecrets := mobileAPNsTestKeySecrets(t, signer.key)
		mobileAPNsTestStartSender(t, h, signer, client, closedURL, closedURL, 0)
		mobileNotifyWaitAfter(t, fake, 1)
		fake.add(mobileNotifyMessage(2, "done"))
		lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
		if !strings.Contains(lines[0], "mobile: sending a push notification to device 3f9a1c2e failed:") {
			t.Fatalf("log line = %q, want the failure line", lines[0])
		}
		if got := counting.count.Load(); got != 1 {
			t.Fatalf("round trips to the closed server = %d, want 1 (no retry)", got)
		}
		if got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID); got == nil || got.Token != token {
			t.Fatalf("token after the closed server = %+v, want kept", got)
		}
		cachedJWT, err := signer.provider()
		if err != nil {
			t.Fatalf("provider: %v", err)
		}
		secrets := mobileAPNsTestWithSecret(keySecrets, cachedJWT)
		mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), secrets, token, closedURL, nil)

		// The next event is still attempted and fails the same way.
		fake.setPending("operation-1")
		lines = mobileAPNsTestOutputLineCount(t, h.output, 2)
		for _, line := range lines {
			if !strings.Contains(line, "mobile: sending a push notification to device 3f9a1c2e failed:") {
				t.Fatalf("log line = %q, want the failure line", line)
			}
		}
		if got := counting.count.Load(); got != 2 {
			t.Fatalf("round trips after the next event = %d, want 2", got)
		}
		mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), secrets, token, closedURL, nil)
	})

	t.Run("timeout over the limit", func(t *testing.T) {
		token := mobileAPNsTestToken(0xa1)
		var attempts atomic.Int32
		// Long enough for the TLS handshake on a loaded machine.
		h, fake, sender, server, requests, keySecrets := mobileAPNsTestOneDevice(t, token, 500*time.Millisecond, nil, func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				<-r.Context().Done()
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		session := mobileSessionID(fake.state, fake.name)
		wantApproval := mobileAPNsTestWantPayload(t, "chat", "承認待ちがあります", session)
		fake.add(mobileNotifyMessage(2, "done"))
		first := mobileAPNsTestNext(t, requests)
		lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
		if !strings.Contains(lines[0], "mobile: sending a push notification to device 3f9a1c2e failed:") {
			t.Fatalf("log line = %q, want the failure line", lines[0])
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts after the timeout = %d, want 1 (no retry)", got)
		}
		if got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID); got == nil || got.Token != token {
			t.Fatalf("token after the timeout = %+v, want kept", got)
		}
		cachedJWT, err := sender.signer.provider()
		if err != nil {
			t.Fatalf("provider: %v", err)
		}
		secrets := mobileAPNsTestWithSecret(keySecrets, cachedJWT)
		mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), secrets, token, server.URL, []mobileAPNsTestRequest{first})

		fake.setPending("operation-1")
		second := mobileAPNsTestNext(t, requests)
		if second.Body != wantApproval {
			t.Fatalf("next event payload = %s, want %s", second.Body, wantApproval)
		}
		mobileAPNsTestWait(t, "two attempts after the next event", func() bool { return attempts.Load() == 2 })
		if lines := mobileAPNsTestLines(mobileAPNsTestOutputText(h.output)); len(lines) != 1 {
			t.Fatalf("output after the next event = %q, want one line", lines)
		}
	})
}

// TestMobileAPNsSendReplySecrets checks replies that echo the token, carry a
// non-letter reason, are not JSON or exceed the 4 KiB reply limit.
func TestMobileAPNsSendReplySecrets(t *testing.T) {
	lettersToken := mobileAPNsTestLettersToken()
	hexToken := mobileAPNsTestToken(0xa1)
	rows := []struct {
		name       string
		token      string
		body       string
		wantReason string
		extraCheck func(t *testing.T, output string)
	}{
		{
			name:       "reason echoes a letters token",
			token:      lettersToken,
			body:       fmt.Sprintf(`{"reason":"%s"}`, lettersToken),
			wantReason: "APNs answered 500 ([hidden])",
		},
		{
			name:       "reason echoes a token with digits",
			token:      hexToken,
			body:       fmt.Sprintf(`{"reason":"%s"}`, hexToken),
			wantReason: "APNs answered 500 (unknown reason)",
		},
		{
			name:       "reason is not letters",
			token:      hexToken,
			body:       `{"reason":"Bad!Reason 42"}`,
			wantReason: "APNs answered 500 (unknown reason)",
			extraCheck: func(t *testing.T, output string) {
				t.Helper()
				if strings.Contains(output, "Bad!Reason") {
					t.Fatalf("output %q holds the rejected reason", output)
				}
			},
		},
		{
			name:       "reply body is not JSON",
			token:      hexToken,
			body:       "not json " + hexToken,
			wantReason: "APNs answered 500 (unknown reason)",
			extraCheck: func(t *testing.T, output string) {
				t.Helper()
				if strings.Contains(output, "not json") {
					t.Fatalf("output %q holds the reply body", output)
				}
			},
		},
		{
			name:       "reply body longer than 4 KiB",
			token:      hexToken,
			body:       `{"reason":"` + strings.Repeat("A", 5000) + `","token":"` + hexToken + `"}`,
			wantReason: "APNs answered 500 (unknown reason)",
			extraCheck: func(t *testing.T, output string) {
				t.Helper()
				if strings.Contains(output, strings.Repeat("A", 64)) {
					t.Fatalf("output %q holds the long reply body", output)
				}
			},
		},
	}
	for _, test := range rows {
		t.Run(test.name, func(t *testing.T) {
			var attempts atomic.Int32
			h, fake, _, server, requests, keySecrets := mobileAPNsTestOneDevice(t, test.token, 0, nil, func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, test.body)
			})
			fake.add(mobileNotifyMessage(2, "done"))
			first := mobileAPNsTestNext(t, requests)
			lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
			if !strings.Contains(lines[0], test.wantReason) {
				t.Fatalf("log line = %q, want %q", lines[0], test.wantReason)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("attempts = %d, want 1", got)
			}
			if got := mobileAPNsTestDevicePush(t, h.auth, mobileAPNsTestDeviceID); got == nil || got.Token != test.token {
				t.Fatalf("push token after the reply = %+v, want kept", got)
			}
			mobileAPNsTestNoSecrets(t, mobileAPNsTestOutputText(h.output), keySecrets, test.token, server.URL, []mobileAPNsTestRequest{first})
			if test.extraCheck != nil {
				test.extraCheck(t, mobileAPNsTestOutputText(h.output))
			}
		})
	}
}

// mobileAPNsTestCountingTransport counts round trips without changing how the
// server client behaves.
type mobileAPNsTestCountingTransport struct {
	base  http.RoundTripper
	count atomic.Int64
}

func (t *mobileAPNsTestCountingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.count.Add(1)
	return t.base.RoundTrip(r)
}

func (t *mobileAPNsTestCountingTransport) CloseIdleConnections() {
	if closable, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closable.CloseIdleConnections()
	}
}
