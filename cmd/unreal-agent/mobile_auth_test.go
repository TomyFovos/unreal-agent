//go:build linux || darwin

package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mobileTestAuth returns an auth for a temporary home.
func mobileTestAuth(t *testing.T) (mobileAuth, string) {
	t.Helper()
	home := t.TempDir()
	return mobileAuthFor(home), home
}

// mobileTestAuthDirectory is the state directory a test home must produce (3.1).
func mobileTestAuthDirectory(home string) string {
	return filepath.Join(home, ".local", "state", "unreal-agent-mobile")
}

// mobileTestReader hands out fixed bytes and then ends like an empty file.
type mobileTestReader struct {
	data []byte
}

func (r *mobileTestReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// mobileTestRand returns a reader of the given bytes.
func mobileTestRand(data ...byte) *mobileTestReader {
	return &mobileTestReader{data: append([]byte(nil), data...)}
}

// mobileTestAuthFailure requires err to be a mobile failure and returns its code.
func mobileTestAuthFailure(t *testing.T, err error) string {
	t.Helper()
	var failure *mobileFailure
	if !errors.As(err, &failure) {
		t.Fatalf("error %v is not a mobile failure", err)
	}
	return failure.code
}

// mobileTestSeed stores one waiting code and one device in a test home.
func mobileTestSeed(t *testing.T, auth mobileAuth, token string) mobileDevice {
	t.Helper()
	device := mobileDevice{
		ID:        "3f9a1c2e",
		Name:      "iPhone",
		TokenHash: mobileTokenHash(token),
		PairedAt:  time.Date(2026, 11, 25, 12, 40, 12, 0, time.UTC),
	}
	err := auth.mobileUpdateState(func(state *mobileState) error {
		state.Pairing = &mobilePairing{
			CodeHash:  mobilePairHash("7KQ2M9XD"),
			ExpiresAt: time.Date(2026, 11, 25, 12, 47, 0, 0, time.UTC),
		}
		state.Devices = append(state.Devices, device)
		return nil
	})
	if err != nil {
		t.Fatalf("seeding state: %v", err)
	}
	return device
}

// mobileTestReplaceWithSymlink replaces a state file with a symlink to a private file.
func mobileTestReplaceWithSymlink(t *testing.T, path, content string) {
	t.Helper()
	target := filepath.Join(filepath.Dir(path), "target-"+filepath.Base(path))
	if err := os.WriteFile(target, []byte(content), 0600); err != nil {
		t.Fatalf("writing symlink target: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("removing %s: %v", path, err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatalf("linking %s: %v", path, err)
	}
}

// TestMobilePairNormalize checks the reading of a typed code (T7).
func TestMobilePairNormalize(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
		ok    bool
	}{
		{name: "canonical", input: "7KQ2M9XD", want: "7KQ2M9XD", ok: true},
		{name: "lowercase and hyphen", input: "7kq2-m9xd", want: "7KQ2M9XD", ok: true},
		{name: "spaces", input: " 7kq2 m9xd\t", want: "7KQ2M9XD", ok: true},
		{name: "wide space", input: "7KQ2\u3000M9XD", want: "7KQ2M9XD", ok: true},
		{name: "confusable letters", input: "OIL2-3456", want: "01123456", ok: true},
		{name: "confusable lowercase", input: "oi-l2 3456", want: "01123456", ok: true},
		{name: "short", input: "7KQ2M9X", ok: false},
		{name: "long", input: "7KQ2M9XD0", ok: false},
		{name: "empty", input: "", ok: false},
		{name: "only separators", input: "-- --", ok: false},
		{name: "excluded letter", input: "7KQ2M9XU", ok: false},
		{name: "other character", input: "7KQ2M9X#", ok: false},
		{name: "full-width digit", input: "７KQ2M9XD", ok: false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			code, ok := mobileNormalizePairCode(test.input)
			if ok != test.ok {
				t.Fatalf("mobileNormalizePairCode(%q) ok = %v, want %v", test.input, ok, test.ok)
			}
			if code != test.want {
				t.Fatalf("mobileNormalizePairCode(%q) = %q, want %q", test.input, code, test.want)
			}
		})
	}
}

// TestMobilePairCode checks the shape and the display of a generated code (4.1).
func TestMobilePairCode(t *testing.T) {
	auth, _ := mobileTestAuth(t)
	auth.rand = mobileTestRand(0, 0, 0, 0, 0)
	code, err := auth.mobilePairCode()
	if err != nil {
		t.Fatalf("mobilePairCode: %v", err)
	}
	if code != "00000000" {
		t.Fatalf("mobilePairCode = %q, want %q", code, "00000000")
	}
	if display := mobilePairDisplay(code); display != "0000-0000" {
		t.Fatalf("mobilePairDisplay(%q) = %q", code, display)
	}

	auth.rand = mobileTestRand(0xff, 0xff, 0xff, 0xff, 0xff)
	code, err = auth.mobilePairCode()
	if err != nil {
		t.Fatalf("mobilePairCode: %v", err)
	}
	if code != "ZZZZZZZZ" {
		t.Fatalf("mobilePairCode = %q, want %q", code, "ZZZZZZZZ")
	}

	auth.rand = mobileTestRand(1, 2, 3, 4, 5)
	code, err = auth.mobilePairCode()
	if err != nil {
		t.Fatalf("mobilePairCode: %v", err)
	}
	if code != "04106105" {
		t.Fatalf("mobilePairCode = %q, want %q", code, "04106105")
	}

	auth.rand = rand.Reader
	code, err = auth.mobilePairCode()
	if err != nil {
		t.Fatalf("mobilePairCode: %v", err)
	}
	if len(code) != 8 {
		t.Fatalf("mobilePairCode = %q, want 8 characters", code)
	}
	for _, character := range code {
		if !strings.ContainsRune(mobilePairAlphabet, character) {
			t.Fatalf("mobilePairCode = %q, character %q is not in the alphabet", code, character)
		}
	}
	normalized, ok := mobileNormalizePairCode(mobilePairDisplay(code))
	if !ok || normalized != code {
		t.Fatalf("mobileNormalizePairCode(mobilePairDisplay(%q)) = %q, %v", code, normalized, ok)
	}

	auth.rand = mobileTestRand()
	if _, err = auth.mobilePairCode(); err == nil {
		t.Fatal("mobilePairCode read no random bytes without an error")
	}
}

// TestMobilePairHash checks the hash of a code and the constant-time compare (4.2).
func TestMobilePairHash(t *testing.T) {
	// SHA-256 of "abc", a published vector.
	if got := mobilePairHash("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("mobilePairHash(abc) = %q", got)
	}
	code := "7KQ2M9XD"
	sum := sha256.Sum256([]byte(code))
	if got, want := mobilePairHash(code), hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("mobilePairHash(%q) = %q, want %q", code, got, want)
	}
	if !mobileHashEqual(mobilePairHash(code), mobilePairHash(code)) {
		t.Fatal("mobileHashEqual rejected equal hashes")
	}
	if mobileHashEqual(mobilePairHash(code), mobilePairHash("7KQ2M9XE")) {
		t.Fatal("mobileHashEqual accepted different hashes")
	}
	if mobileHashEqual("abc", "abcd") {
		t.Fatal("mobileHashEqual accepted hashes of different lengths")
	}
}

// TestMobileTokenShape checks the token of 5.1 and its hash.
func TestMobileTokenShape(t *testing.T) {
	auth, _ := mobileTestAuth(t)
	auth.rand = mobileTestRand(0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15,
		16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31)
	token, err := auth.mobileToken()
	if err != nil {
		t.Fatalf("mobileToken: %v", err)
	}
	if want := "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"; token != want {
		t.Fatalf("mobileToken = %q, want %q", token, want)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("decoding the token: %v", err)
	}
	if len(decoded) != 32 {
		t.Fatalf("the token holds %d bytes, want 32", len(decoded))
	}
	sum := sha256.Sum256([]byte(token))
	if got, want := mobileTokenHash(token), hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("mobileTokenHash = %q, want %q", got, want)
	}

	auth.rand = rand.Reader
	token, err = auth.mobileToken()
	if err != nil {
		t.Fatalf("mobileToken: %v", err)
	}
	if len(token) != 43 || !mobileTokenShape(token) {
		t.Fatalf("mobileToken = %q, want 43 base64url characters", token)
	}

	auth.rand = mobileTestRand()
	if _, err = auth.mobileToken(); err == nil {
		t.Fatal("mobileToken read no random bytes without an error")
	}
}

// TestMobileAuthMissingState checks that reading a missing directory is empty state (3.1, 3.3).
func TestMobileAuthMissingState(t *testing.T) {
	auth, home := mobileTestAuth(t)
	state, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState: %v", err)
	}
	if state.Pairing != nil || len(state.Devices) != 0 {
		t.Fatalf("mobileReadState = %+v, want empty state", state)
	}
	if _, err = os.Stat(mobileTestAuthDirectory(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mobileReadState created the state directory: %v", err)
	}
	device, ok, err := auth.mobileAuthenticate("Bearer " + strings.Repeat("A", 43))
	if err != nil {
		t.Fatalf("mobileAuthenticate: %v", err)
	}
	if ok || device.ID != "" {
		t.Fatalf("mobileAuthenticate accepted a token of empty state: %+v", device)
	}
}

// TestMobileAuthWritesPrivateState checks the permissions of a write (T12).
func TestMobileAuthWritesPrivateState(t *testing.T) {
	auth, home := mobileTestAuth(t)
	token := strings.Repeat("A", 43)
	device := mobileTestSeed(t, auth, token)
	directory := mobileTestAuthDirectory(home)

	info, err := os.Stat(directory)
	if err != nil {
		t.Fatalf("stat of the state directory: %v", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("state directory mode = %v, want a directory 0700", info.Mode())
	}
	for _, name := range []string{"pairing.json", "devices.json", "state.lock"} {
		fileInfo, err := os.Lstat(filepath.Join(directory, name))
		if err != nil {
			t.Fatalf("stat of %s: %v", name, err)
		}
		if !fileInfo.Mode().IsRegular() || fileInfo.Mode().Perm() != 0600 {
			t.Fatalf("%s mode = %v, want a regular file 0600", name, fileInfo.Mode())
		}
	}

	state, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState: %v", err)
	}
	if state.Pairing == nil || state.Pairing.CodeHash != mobilePairHash("7KQ2M9XD") {
		t.Fatalf("pairing = %+v, want the seeded hash", state.Pairing)
	}
	if len(state.Devices) != 1 || state.Devices[0].ID != device.ID ||
		state.Devices[0].Name != device.Name || state.Devices[0].TokenHash != device.TokenHash {
		t.Fatalf("devices = %+v, want the seeded device", state.Devices)
	}

	devicesData, err := os.ReadFile(filepath.Join(directory, "devices.json"))
	if err != nil {
		t.Fatalf("reading devices.json: %v", err)
	}
	if !strings.HasPrefix(string(devicesData), `{"devices":[`) {
		t.Fatalf("devices.json = %s, want the object of 3.2", devicesData)
	}
	if strings.Contains(string(devicesData), token) {
		t.Fatalf("devices.json holds the token: %s", devicesData)
	}
	pairingData, err := os.ReadFile(filepath.Join(directory, "pairing.json"))
	if err != nil {
		t.Fatalf("reading pairing.json: %v", err)
	}
	if strings.Contains(string(pairingData), "7KQ2M9XD") {
		t.Fatalf("pairing.json holds the code: %s", pairingData)
	}
}

// TestMobileAuthTimestamps checks that stored times are UTC RFC 3339 to the second (3.2).
func TestMobileAuthTimestamps(t *testing.T) {
	auth, home := mobileTestAuth(t)
	location := time.FixedZone("JST", 9*60*60)
	now := time.Date(2026, 11, 25, 12, 40, 12, 987654321, location)
	expires := now.Add(7 * time.Minute)
	auth.now = func() time.Time { return now }
	err := auth.mobileUpdateState(func(state *mobileState) error {
		state.Pairing = &mobilePairing{CodeHash: mobilePairHash("7KQ2M9XD"), ExpiresAt: expires}
		state.Devices = append(state.Devices, mobileDevice{
			ID:        "3f9a1c2e",
			Name:      "iPhone",
			TokenHash: mobileTokenHash(strings.Repeat("A", 43)),
			PairedAt:  now,
		})
		return nil
	})
	if err != nil {
		t.Fatalf("mobileUpdateState: %v", err)
	}
	directory := mobileTestAuthDirectory(home)
	want := map[string]string{
		"pairing.json": `"expiresAt":"2026-11-25T03:47:12Z"`,
		"devices.json": `"pairedAt":"2026-11-25T03:40:12Z"`,
	}
	for name, text := range want {
		data, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		if !strings.Contains(string(data), text) {
			t.Fatalf("%s = %s, want it to hold %s", name, data, text)
		}
	}
	state, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState: %v", err)
	}
	if state.Pairing == nil || !state.Pairing.ExpiresAt.Equal(expires.Truncate(time.Second)) {
		t.Fatalf("expiresAt = %v, want %v", state.Pairing, expires.Truncate(time.Second))
	}
	if len(state.Devices) != 1 || !state.Devices[0].PairedAt.Equal(now.Truncate(time.Second)) {
		t.Fatalf("pairedAt = %+v, want %v", state.Devices, now.Truncate(time.Second))
	}
}

// TestMobileAuthUpdateWritesOnError checks that a failed fn is still written (3.3).
func TestMobileAuthUpdateWritesOnError(t *testing.T) {
	auth, home := mobileTestAuth(t)
	stop := errors.New("stop")
	code := "7KQ2M9XD"
	expires := time.Date(2026, 11, 25, 12, 47, 0, 0, time.UTC)
	err := auth.mobileUpdateState(func(state *mobileState) error {
		state.Pairing = &mobilePairing{CodeHash: mobilePairHash(code), ExpiresAt: expires}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("mobileUpdateState = %v, want %v", err, stop)
	}
	state, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState: %v", err)
	}
	if state.Pairing == nil || state.Pairing.CodeHash != mobilePairHash(code) {
		t.Fatalf("pairing = %+v, want the change of the failed fn", state.Pairing)
	}

	err = auth.mobileUpdateState(func(state *mobileState) error {
		state.Pairing = nil
		return nil
	})
	if err != nil {
		t.Fatalf("mobileUpdateState: %v", err)
	}
	state, err = auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState: %v", err)
	}
	if state.Pairing != nil {
		t.Fatalf("pairing = %+v, want none", state.Pairing)
	}
	if _, err = os.Stat(filepath.Join(mobileTestAuthDirectory(home), "pairing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pairing.json was not removed: %v", err)
	}
}

// TestMobileAuthRejectsUnsafeStateFiles checks the file conditions of 3.3 (T12).
func TestMobileAuthRejectsUnsafeStateFiles(t *testing.T) {
	token := strings.Repeat("A", 43)
	cases := []struct {
		name    string
		prepare func(t *testing.T, directory string)
	}{
		{
			name: "devices symlink",
			prepare: func(t *testing.T, directory string) {
				mobileTestReplaceWithSymlink(t, filepath.Join(directory, "devices.json"), `{"devices":[]}`)
			},
		},
		{
			name: "pairing symlink",
			prepare: func(t *testing.T, directory string) {
				mobileTestReplaceWithSymlink(t, filepath.Join(directory, "pairing.json"), `{}`)
			},
		},
		{
			name: "devices readable by others",
			prepare: func(t *testing.T, directory string) {
				if err := os.Chmod(filepath.Join(directory, "devices.json"), 0644); err != nil {
					t.Fatalf("chmod of devices.json: %v", err)
				}
			},
		},
		{
			name: "pairing readable by others",
			prepare: func(t *testing.T, directory string) {
				if err := os.Chmod(filepath.Join(directory, "pairing.json"), 0644); err != nil {
					t.Fatalf("chmod of pairing.json: %v", err)
				}
			},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			auth, home := mobileTestAuth(t)
			mobileTestSeed(t, auth, token)
			test.prepare(t, mobileTestAuthDirectory(home))

			_, err := auth.mobileReadState()
			if code := mobileTestAuthFailure(t, err); code != "auth_failed" {
				t.Fatalf("mobileReadState failure = %q, want auth_failed", code)
			}
			if strings.Contains(err.Error(), "launcher") {
				t.Fatalf("mobileReadState error mentions the launcher: %v", err)
			}
			device, ok, err := auth.mobileAuthenticate("Bearer " + token)
			if code := mobileTestAuthFailure(t, err); code != "auth_failed" {
				t.Fatalf("mobileAuthenticate failure = %q, want auth_failed", code)
			}
			if ok || device.ID != "" {
				t.Fatalf("mobileAuthenticate accepted unsafe state: %+v", device)
			}
		})
	}
}

// TestMobileAuthRejectsUnsafeDirectory checks the directory conditions of 3.1 (T12).
func TestMobileAuthRejectsUnsafeDirectory(t *testing.T) {
	auth, home := mobileTestAuth(t)
	mobileTestSeed(t, auth, strings.Repeat("A", 43))
	directory := mobileTestAuthDirectory(home)
	if err := os.Chmod(directory, 0755); err != nil {
		t.Fatalf("chmod of the state directory: %v", err)
	}
	if _, err := auth.mobileReadState(); mobileTestAuthFailure(t, err) != "auth_failed" {
		t.Fatalf("mobileReadState accepted a directory 0755: %v", err)
	}
}

// TestMobileAuthRejectsBrokenDevicesJSON checks that invalid JSON is an error (T17).
func TestMobileAuthRejectsBrokenDevicesJSON(t *testing.T) {
	auth, home := mobileTestAuth(t)
	token := strings.Repeat("A", 43)
	mobileTestSeed(t, auth, token)
	path := filepath.Join(mobileTestAuthDirectory(home), "devices.json")
	broken := []byte(`{"devices": [`)
	if err := os.WriteFile(path, broken, 0600); err != nil {
		t.Fatalf("writing devices.json: %v", err)
	}

	_, err := auth.mobileReadState()
	if code := mobileTestAuthFailure(t, err); code != "auth_failed" {
		t.Fatalf("mobileReadState failure = %q, want auth_failed", code)
	}
	_, ok, authErr := auth.mobileAuthenticate("Bearer " + token)
	if ok {
		t.Fatal("mobileAuthenticate accepted a broken devices.json")
	}
	if code := mobileTestAuthFailure(t, authErr); code != "auth_failed" {
		t.Fatalf("mobileAuthenticate failure = %q, want auth_failed", code)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("reading devices.json: %v", readErr)
	}
	if string(data) != string(broken) {
		t.Fatalf("mobileReadState changed devices.json: %s", data)
	}
}

// TestMobileAuthIgnoresUnknownMembers checks that reading ignores unknown keys (3.2).
func TestMobileAuthIgnoresUnknownMembers(t *testing.T) {
	auth, home := mobileTestAuth(t)
	token := strings.Repeat("A", 43)
	directory := mobileTestAuthDirectory(home)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatalf("creating the state directory: %v", err)
	}
	pairing := `{"codeHash":"` + mobilePairHash("7KQ2M9XD") + `","expiresAt":"2026-11-25T12:47:00Z","unknown":true}`
	if err := os.WriteFile(filepath.Join(directory, "pairing.json"), []byte(pairing), 0600); err != nil {
		t.Fatalf("writing pairing.json: %v", err)
	}
	devices := `{"devices":[{"id":"3f9a1c2e","name":"iPhone","tokenHash":"` +
		mobileTokenHash(token) + `","pairedAt":"2026-11-25T12:40:12Z","unknown":"x"}],"unknown":1}`
	if err := os.WriteFile(filepath.Join(directory, "devices.json"), []byte(devices), 0600); err != nil {
		t.Fatalf("writing devices.json: %v", err)
	}

	state, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("mobileReadState: %v", err)
	}
	if state.Pairing == nil || state.Pairing.CodeHash != mobilePairHash("7KQ2M9XD") {
		t.Fatalf("pairing = %+v, want the stored hash", state.Pairing)
	}
	if len(state.Devices) != 1 || state.Devices[0].ID != "3f9a1c2e" {
		t.Fatalf("devices = %+v, want the stored device", state.Devices)
	}
}

// TestMobileAuthDeviceID checks the ID and the retry on a collision (5.1).
func TestMobileAuthDeviceID(t *testing.T) {
	auth, _ := mobileTestAuth(t)
	auth.rand = mobileTestRand(0xaa, 0xbb, 0xcc, 0xdd)
	id, err := auth.mobileDeviceID(nil)
	if err != nil {
		t.Fatalf("mobileDeviceID: %v", err)
	}
	if id != "aabbccdd" {
		t.Fatalf("mobileDeviceID = %q, want %q", id, "aabbccdd")
	}

	auth.rand = mobileTestRand(0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x44)
	id, err = auth.mobileDeviceID([]mobileDevice{{ID: "aabbccdd"}})
	if err != nil {
		t.Fatalf("mobileDeviceID: %v", err)
	}
	if id != "11223344" {
		t.Fatalf("mobileDeviceID = %q, want the next ID %q", id, "11223344")
	}

	auth.rand = mobileTestRand(0xaa, 0xbb, 0xcc, 0xdd)
	if _, err = auth.mobileDeviceID([]mobileDevice{{ID: "aabbccdd"}}); err == nil {
		t.Fatal("mobileDeviceID returned a taken ID without an error")
	}

	auth.rand = rand.Reader
	id, err = auth.mobileDeviceID(nil)
	if err != nil {
		t.Fatalf("mobileDeviceID: %v", err)
	}
	if len(id) != 8 {
		t.Fatalf("mobileDeviceID = %q, want 8 characters", id)
	}
	for _, character := range id {
		if !strings.ContainsRune("0123456789abcdef", character) {
			t.Fatalf("mobileDeviceID = %q, character %q is not lower-case hex", id, character)
		}
	}
}

// TestMobileAuthenticate checks the Authorization header and the per-request read (5.2).
func TestMobileAuthenticate(t *testing.T) {
	auth, _ := mobileTestAuth(t)
	token := strings.Repeat("A", 43)
	device := mobileTestSeed(t, auth, token)
	cases := []struct {
		name   string
		header string
		ok     bool
	}{
		{name: "bearer", header: "Bearer " + token, ok: true},
		{name: "lowercase scheme", header: "bearer " + token, ok: true},
		{name: "uppercase scheme", header: "BEARER " + token, ok: true},
		{name: "no header", header: "", ok: false},
		{name: "scheme only", header: "Bearer", ok: false},
		{name: "other scheme", header: "Token " + token, ok: false},
		{name: "short token", header: "Bearer " + token[:42], ok: false},
		{name: "long token", header: "Bearer " + token + "A", ok: false},
		{name: "not base64url", header: "Bearer " + strings.Repeat("!", 43), ok: false},
		{name: "unknown token", header: "Bearer " + strings.Repeat("B", 43), ok: false},
		{name: "double space", header: "Bearer  " + token, ok: false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, ok, err := auth.mobileAuthenticate(test.header)
			if err != nil {
				t.Fatalf("mobileAuthenticate(%q): %v", test.header, err)
			}
			if ok != test.ok {
				t.Fatalf("mobileAuthenticate(%q) ok = %v, want %v", test.header, ok, test.ok)
			}
			if !ok {
				if got.ID != "" {
					t.Fatalf("mobileAuthenticate(%q) = %+v, want no device", test.header, got)
				}
				return
			}
			if got.ID != device.ID || got.Name != device.Name || got.TokenHash != device.TokenHash {
				t.Fatalf("mobileAuthenticate(%q) = %+v, want %+v", test.header, got, device)
			}
		})
	}

	// devices.json is read again on every request: a removal is visible at once.
	if err := auth.mobileUpdateState(func(state *mobileState) error {
		state.Devices = nil
		return nil
	}); err != nil {
		t.Fatalf("removing the device: %v", err)
	}
	if _, ok, err := auth.mobileAuthenticate("Bearer " + token); err != nil || ok {
		t.Fatalf("mobileAuthenticate after removal = %v, %v, want no error and no device", ok, err)
	}
}
