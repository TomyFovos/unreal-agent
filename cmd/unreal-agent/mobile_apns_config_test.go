//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// mobileTestPushPatience is how long a test waits for something that must
// happen. It costs nothing when the code works, and a loaded machine needs it.
const mobileTestPushPatience = 10 * time.Second

// mobileTestPushKey is a generated P-256 key with the PEM and the base64 line
// the tests check no message holds.
type mobileTestPushKey struct {
	key  *ecdsa.PrivateKey
	pem  []byte
	body string
}

// mobileTestPushPEMBody returns the first base64 line of a PEM. A single line
// is found in a leak whether its line breaks are raw, quoted or JSON escaped.
func mobileTestPushPEMBody(data []byte) string {
	return strings.Split(string(data), "\n")[1]
}

// mobileTestPushPEM wraps one DER key in a PEM block of blockType.
func mobileTestPushPEM(t *testing.T, blockType string, der []byte) []byte {
	t.Helper()
	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	if data == nil {
		t.Fatalf("encoding a %s PEM block failed", blockType)
	}
	return data
}

// mobileTestPushP256 generates a P-256 key and its PKCS#8 PRIVATE KEY PEM in
// the test, so no real key is ever read.
func mobileTestPushP256(t *testing.T) mobileTestPushKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating a P-256 key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshalling a PKCS#8 key: %v", err)
	}
	data := mobileTestPushPEM(t, "PRIVATE KEY", der)
	return mobileTestPushKey{key: key, pem: data, body: mobileTestPushPEMBody(data)}
}

// mobileTestPushKeySecrets is every form of the key a message must never hold:
// the keyFile value, the PEM and its first base64 line.
func mobileTestPushKeySecrets(keyFile string, keys ...mobileTestPushKey) []string {
	secrets := []string{keyFile}
	for _, key := range keys {
		secrets = append(secrets, string(key.pem), key.body)
	}
	return secrets
}

// mobileTestPushHoldsSecret reports whether text carries any of the secrets.
func mobileTestPushHoldsSecret(text string, secrets ...string) bool {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			return true
		}
	}
	return false
}

// mobileTestPushWrite writes one test file with exact permissions.
func mobileTestPushWrite(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatalf("writing a test file: %v", err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("chmod of a test file: %v", err)
	}
}

// mobileTestPushKeyFile writes a key file in keyDir and returns its path.
func mobileTestPushKeyFile(t *testing.T, keyDir, name string, data []byte, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(keyDir, name)
	mobileTestPushWrite(t, path, data, perm)
	return path
}

// mobileTestPushStateDir creates the private state directory of home.
func mobileTestPushStateDir(t *testing.T, home string) string {
	t.Helper()
	dir := mobileStateDirectory(home)
	if err := mobileMakePrivateDirectory(dir); err != nil {
		t.Fatalf("creating the state directory: %v", err)
	}
	return dir
}

// mobileTestPushStateFiles creates a home with its private state directory and
// a key directory next to it.
func mobileTestPushStateFiles(t *testing.T) (home, stateDir, keyDir string) {
	t.Helper()
	home = t.TempDir()
	stateDir = mobileTestPushStateDir(t, home)
	keyDir = filepath.Join(home, "keys")
	if err := os.Mkdir(keyDir, 0700); err != nil {
		t.Fatalf("creating the key directory: %v", err)
	}
	return home, stateDir, keyDir
}

// mobileTestPushConfigJSON encodes one apns.json image.
func mobileTestPushConfigJSON(t *testing.T, keyID, teamID, keyFile string) []byte {
	t.Helper()
	data, err := json.Marshal(mobileAPNsConfig{KeyID: keyID, TeamID: teamID, KeyFile: keyFile})
	if err != nil {
		t.Fatalf("encoding apns.json: %v", err)
	}
	return data
}

// mobileTestPushWriteConfig writes a valid apns.json 0600 in stateDir.
func mobileTestPushWriteConfig(t *testing.T, stateDir, keyID, teamID, keyFile string) string {
	t.Helper()
	path := filepath.Join(stateDir, "apns.json")
	mobileTestPushWrite(t, path, mobileTestPushConfigJSON(t, keyID, teamID, keyFile), 0600)
	return path
}

// mobileTestPushWriteRawConfig writes raw apns.json bytes 0600 in stateDir.
func mobileTestPushWriteRawConfig(t *testing.T, stateDir string, data []byte) string {
	t.Helper()
	path := filepath.Join(stateDir, "apns.json")
	mobileTestPushWrite(t, path, data, 0600)
	return path
}

// mobileTestPushRawJSON encodes one JSON object of string members.
func mobileTestPushRawJSON(t *testing.T, members map[string]string) []byte {
	t.Helper()
	data, err := json.Marshal(members)
	if err != nil {
		t.Fatalf("encoding a JSON object: %v", err)
	}
	return data
}

// mobileTestPushEnv is an injected getenv of the given variable values.
func mobileTestPushEnv(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

// mobileTestPushClearEnv blanks the APNs environment variables of runMobile's
// process environment.
func mobileTestPushClearEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"UNREAL_MOBILE_APNS_KEY_ID", "UNREAL_MOBILE_APNS_TEAM_ID", "UNREAL_MOBILE_APNS_KEY_FILE"} {
		t.Setenv(name, "")
	}
}

// mobileTestPushLoad calls mobileLoadAPNs in a goroutine, so a key file that
// would block (a FIFO) fails the test instead of hanging it.
func mobileTestPushLoad(t *testing.T, home string, flags *mobileAPNsConfig, getenv func(string) string, output io.Writer) (*mobileAPNsSigner, error) {
	t.Helper()
	type loaded struct {
		signer *mobileAPNsSigner
		err    error
	}
	done := make(chan loaded, 1)
	go func() {
		signer, err := mobileLoadAPNs(home, flags, getenv, output)
		done <- loaded{signer, err}
	}()
	select {
	case result := <-done:
		return result.signer, result.err
	case <-time.After(mobileTestPushPatience):
		t.Fatal("mobileLoadAPNs did not return")
		return nil, nil
	}
}

// mobileTestPushWarning checks that text is the one warning line of an
// unusable settings source and holds no secret.
func mobileTestPushWarning(t *testing.T, where, text, source, wantContains string, secrets ...string) {
	t.Helper()
	if mobileTestPushHoldsSecret(text, secrets...) {
		mobileTestPushAbsent(t, where, text, secrets...)
		return
	}
	prefix := "警告: APNs の設定（" + source + "）を使えないため、プッシュ通知を送りません: "
	if !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, "\n") || strings.Count(text, "\n") != 1 {
		t.Errorf("%s = %q, want one warning line with the %s prefix", where, text, source)
		return
	}
	if wantContains != "" && !strings.Contains(text, wantContains) {
		t.Errorf("%s = %q, want a reason containing %q", where, text, wantContains)
	}
}

// mobileTestPushWantFlagError checks the returned error of unusable flags: no
// warning is printed and the key material stays out of the error and output.
func mobileTestPushWantFlagError(t *testing.T, err error, output, wantContains string, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("mobileLoadAPNs error = nil, want the command-line settings error")
	}
	if mobileTestPushHoldsSecret(output, secrets...) {
		mobileTestPushAbsent(t, "the output", output, secrets...)
		return
	}
	if mobileTestPushHoldsSecret(err.Error(), secrets...) {
		mobileTestPushAbsent(t, "the error", err.Error(), secrets...)
		return
	}
	if output != "" {
		t.Errorf("output = %q, want no warning line for command-line settings", output)
	}
	if !strings.HasPrefix(err.Error(), "APNs の設定（コマンドの引数）を使えません: ") {
		t.Errorf("error = %q, want the command-line settings prefix", err.Error())
		return
	}
	if wantContains != "" && !strings.Contains(err.Error(), wantContains) {
		t.Errorf("error = %q, want a reason containing %q", err.Error(), wantContains)
	}
}

// mobileTestPushCheckSigner checks the settings and key a loaded signer holds.
func mobileTestPushCheckSigner(t *testing.T, signer *mobileAPNsSigner, keyID, teamID string, key *ecdsa.PrivateKey) {
	t.Helper()
	if signer == nil {
		t.Fatal("signer = nil, want a signer")
	}
	if signer.keyID != keyID || signer.teamID != teamID {
		t.Errorf("signer = keyId %q teamId %q, want %q and %q", signer.keyID, signer.teamID, keyID, teamID)
	}
	if signer.key == nil || !signer.key.Equal(key) {
		t.Error("signer holds another key than the key file")
	}
	if signer.now == nil {
		t.Error("signer.now = nil, want the wall clock")
	}
}

// mobileTestPushRunMobile runs runMobile in a goroutine and waits for it at
// most mobileTestPushPatience, so a command that wrongly starts serving fails the test.
func mobileTestPushRunMobile(t *testing.T, args []string, output io.Writer) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- runMobile(t.Context(), args, output) }()
	select {
	case err := <-done:
		return err
	case <-time.After(mobileTestPushPatience):
		t.Fatal("runMobile did not return")
		return nil
	}
}

// mobileTestPushBusyPort holds one loopback port busy, so a runMobile that
// wrongly reaches the listen fails with a bind error instead of the settings
// error. It returns the port as text.
func mobileTestPushBusyPort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening on a busy port: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("address = %T, want *net.TCPAddr", listener.Addr())
	}
	return strconv.Itoa(address.Port)
}

// mobileTestPushWaitLine waits for a complete output line.
func mobileTestPushWaitLine(t *testing.T, output *mobileTestOutput, prefix string) string {
	t.Helper()
	deadline := time.Now().Add(mobileTestPushPatience)
	for {
		if line, ok := output.mobileTestFind(prefix); ok {
			return line
		}
		if time.Now().After(deadline) {
			t.Fatalf("output has no %q line", prefix)
		}
		time.Sleep(time.Millisecond)
	}
}

// The fixed Key IDs and Team IDs of each settings source.
const (
	mobileTestPushFileKeyID  = "FILE123456"
	mobileTestPushFileTeamID = "FILETEAM1"
	mobileTestPushEnvKeyID   = "ENVK123456"
	mobileTestPushEnvTeamID  = "ENVTEAM01"
	mobileTestPushFlagKeyID  = "FLAG123456"
	mobileTestPushFlagTeamID = "FLAGTEAM1"
)

// mobileTestPushFileRow is one source-level case of an apns.json or a key
// file. setup writes the files and either returns the config it wants in
// apns.json (nil when it wrote apns.json itself) and the secrets to check.
type mobileTestPushFileRow struct {
	name         string
	setup        func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string)
	wantSigner   bool
	wantKeyID    string
	wantTeamID   string
	wantKey      *ecdsa.PrivateKey
	wantOutput   string // exact output of a loaded signer
	wantContains string // part of the warning reason
}

// mobileTestPushRunFileRow prepares and checks one apns.json source case.
func mobileTestPushRunFileRow(t *testing.T, row mobileTestPushFileRow) {
	t.Helper()
	home, stateDir, keyDir := mobileTestPushStateFiles(t)
	config, secrets := row.setup(t, stateDir, keyDir)
	if config != nil {
		mobileTestPushWriteConfig(t, stateDir, config.KeyID, config.TeamID, config.KeyFile)
		if config.KeyFile != "" {
			secrets = append(secrets, config.KeyFile)
		}
	}
	var output bytes.Buffer
	signer, err := mobileTestPushLoad(t, home, nil, mobileTestPushEnv(nil), &output)
	text := output.String()
	if mobileTestPushHoldsSecret(text, secrets...) {
		mobileTestPushAbsent(t, "the output", text, secrets...)
		return
	}
	if err != nil {
		if mobileTestPushHoldsSecret(err.Error(), secrets...) {
			mobileTestPushAbsent(t, "the error", err.Error(), secrets...)
			return
		}
		t.Fatalf("mobileLoadAPNs for an apns.json source = %v, want a warning and no error", err)
	}
	if row.wantSigner {
		mobileTestPushCheckSigner(t, signer, row.wantKeyID, row.wantTeamID, row.wantKey)
		if text != row.wantOutput {
			secrets = append(secrets, row.wantOutput)
			t.Errorf("output length = %d, want the %d-byte output of the guarded key", len(text), len(row.wantOutput))
		}
		return
	}
	if signer != nil {
		t.Fatalf("mobileLoadAPNs returned a signer for an unusable apns.json")
	}
	mobileTestPushWarning(t, "the output", text, "apns.json", row.wantContains, secrets...)
}

// Apns.json loads a valid key, silently skips an absent one
// and turns every broken file, key and setting into one warning line that
// names apns.json and never holds the key material.
func TestMobileAPNsConfigFile(t *testing.T) {
	validKey := mobileTestPushP256(t)
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("generating a P-384 key: %v", err)
	}
	p384DER, err := x509.MarshalPKCS8PrivateKey(p384)
	if err != nil {
		t.Fatalf("marshalling a P-384 key: %v", err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generating an RSA key: %v", err)
	}
	rsaDER, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatalf("marshalling an RSA key: %v", err)
	}
	ecDER, err := x509.MarshalECPrivateKey(validKey.key)
	if err != nil {
		t.Fatalf("marshalling a SEC1 EC key: %v", err)
	}
	const permWarning = "警告: APNs の秘密鍵ファイルを他の利用者も読めます。chmod 600 で権限を絞ってください\n"

	rows := []mobileTestPushFileRow{
		{
			name: "valid 0600 key",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					mobileTestPushKeySecrets(path, validKey)
			},
			wantSigner: true,
			wantKeyID:  mobileTestPushFileKeyID,
			wantTeamID: mobileTestPushFileTeamID,
			wantKey:    validKey.key,
		},
		{
			name: "apns.json 0644",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0600)
				config := mobileTestPushConfigJSON(t, mobileTestPushFileKeyID, mobileTestPushFileTeamID, path)
				apns := filepath.Join(stateDir, "apns.json")
				mobileTestPushWrite(t, apns, config, 0644)
				return nil, mobileTestPushKeySecrets(path, validKey)
			},
			wantContains: "apns.json",
		},
		{
			name: "apns.json symlink",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0600)
				target := filepath.Join(keyDir, "real-apns.json")
				mobileTestPushWrite(t, target, mobileTestPushConfigJSON(t, mobileTestPushFileKeyID, mobileTestPushFileTeamID, path), 0600)
				if err := os.Symlink(target, filepath.Join(stateDir, "apns.json")); err != nil {
					t.Fatalf("linking apns.json: %v", err)
				}
				return nil, mobileTestPushKeySecrets(path, validKey)
			},
			wantContains: "apns.json",
		},
		{
			name: "broken JSON holding the key",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				data := append([]byte(`{"keyId":"`+mobileTestPushFileKeyID+`","teamId":"`+mobileTestPushFileTeamID+`","keyFile":"`), validKey.pem...)
				mobileTestPushWriteRawConfig(t, stateDir, data)
				return nil, []string{string(validKey.pem), validKey.body}
			},
			wantContains: "正しい JSON",
		},
		{
			name: "missing keyFile member",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				mobileTestPushWriteRawConfig(t, stateDir, mobileTestPushRawJSON(t, map[string]string{
					"keyId": mobileTestPushFileKeyID, "teamId": mobileTestPushFileTeamID,
				}))
				return nil, nil
			},
			wantContains: "3 つが必要",
		},
		{
			name: "missing teamId member",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0600)
				mobileTestPushWriteRawConfig(t, stateDir, mobileTestPushRawJSON(t, map[string]string{
					"keyId": mobileTestPushFileKeyID, "keyFile": path,
				}))
				return nil, mobileTestPushKeySecrets(path, validKey)
			},
			wantContains: "3 つが必要",
		},
		{
			name: "missing keyId member",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0600)
				mobileTestPushWriteRawConfig(t, stateDir, mobileTestPushRawJSON(t, map[string]string{
					"teamId": mobileTestPushFileTeamID, "keyFile": path,
				}))
				return nil, mobileTestPushKeySecrets(path, validKey)
			},
			wantContains: "3 つが必要",
		},
		{
			name: "keyId of 9 characters",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0600)
				return &mobileAPNsConfig{KeyID: "ABCDE1234", TeamID: mobileTestPushFileTeamID, KeyFile: path},
					mobileTestPushKeySecrets(path, validKey)
			},
			wantContains: "keyId",
		},
		{
			name: "keyId of 11 characters",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0600)
				return &mobileAPNsConfig{KeyID: "ABCDE123456", TeamID: mobileTestPushFileTeamID, KeyFile: path},
					mobileTestPushKeySecrets(path, validKey)
			},
			wantContains: "keyId",
		},
		{
			name: "keyId with a hyphen",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0600)
				return &mobileAPNsConfig{KeyID: "ABCDE-1234", TeamID: mobileTestPushFileTeamID, KeyFile: path},
					mobileTestPushKeySecrets(path, validKey)
			},
			wantContains: "keyId",
		},
		{
			name: "non-ASCII teamId",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: "チーム123456", KeyFile: path},
					mobileTestPushKeySecrets(path, validKey)
			},
			wantContains: "teamId",
		},
		{
			name: "missing .p8",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := filepath.Join(keyDir, "missing.p8")
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					[]string{path}
			},
			wantContains: "秘密鍵ファイル",
		},
		{
			name: ".p8 is a directory",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := filepath.Join(keyDir, "keydir.p8")
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatalf("making a key directory: %v", err)
				}
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					[]string{path}
			},
			wantContains: "通常のファイル",
		},
		{
			name: ".p8 is a FIFO",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := filepath.Join(keyDir, "fifo.p8")
				if err := syscall.Mkfifo(path, 0600); err != nil {
					t.Fatalf("making a FIFO: %v", err)
				}
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					[]string{path}
			},
			wantContains: "通常のファイル",
		},
		{
			name: ".p8 is not PEM",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "notpem.p8", []byte("this is not pem at all\n"), 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					[]string{path}
			},
			wantContains: "PEM",
		},
		{
			name: ".p8 has the wrong PEM type",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				data := mobileTestPushPEM(t, "EC PRIVATE KEY", ecDER)
				path := mobileTestPushKeyFile(t, keyDir, "wrongtype.p8", data, 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					append([]string{path}, mobileTestPushKeySecrets("", mobileTestPushKey{pem: data, body: mobileTestPushPEMBody(data)})...)
			},
			wantContains: "PEM",
		},
		{
			name: ".p8 is broken PKCS#8",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				data := mobileTestPushPEM(t, "PRIVATE KEY", []byte("this is not DER"))
				path := mobileTestPushKeyFile(t, keyDir, "broken.p8", data, 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					append([]string{path}, mobileTestPushKeySecrets("", mobileTestPushKey{pem: data, body: mobileTestPushPEMBody(data)})...)
			},
			wantContains: "PKCS#8",
		},
		{
			name: ".p8 holds an RSA key",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				data := mobileTestPushPEM(t, "PRIVATE KEY", rsaDER)
				path := mobileTestPushKeyFile(t, keyDir, "rsa.p8", data, 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					append([]string{path}, mobileTestPushKeySecrets("", mobileTestPushKey{pem: data, body: mobileTestPushPEMBody(data)})...)
			},
			wantContains: "P-256",
		},
		{
			name: ".p8 holds a P-384 key",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				data := mobileTestPushPEM(t, "PRIVATE KEY", p384DER)
				path := mobileTestPushKeyFile(t, keyDir, "p384.p8", data, 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					append([]string{path}, mobileTestPushKeySecrets("", mobileTestPushKey{pem: data, body: mobileTestPushPEMBody(data)})...)
			},
			wantContains: "P-256",
		},
		{
			name: ".p8 is larger than 64 KiB",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				data := append(append([]byte{}, validKey.pem...), bytes.Repeat([]byte("# padding\n"), (64<<10)/10+1)...)
				path := mobileTestPushKeyFile(t, keyDir, "large.p8", data, 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					append([]string{path}, mobileTestPushKeySecrets("", validKey)...)
			},
			wantContains: "大きすぎます",
		},
		{
			name: "keyFile is a pasted PEM text",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				pasted := string(validKey.pem)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: pasted},
					append([]string{pasted}, mobileTestPushKeySecrets("", validKey)...)
			},
			wantContains: "秘密鍵ファイル",
		},
		{
			name: "key file 0644 loads with a warning",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "AuthKey.p8", validKey.pem, 0644)
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					mobileTestPushKeySecrets(path, validKey)
			},
			wantSigner: true,
			wantKeyID:  mobileTestPushFileKeyID,
			wantTeamID: mobileTestPushFileTeamID,
			wantKey:    validKey.key,
			wantOutput: permWarning,
		},
		{
			name: "symlink to a regular .p8 loads",
			setup: func(t *testing.T, stateDir, keyDir string) (*mobileAPNsConfig, []string) {
				real := mobileTestPushKeyFile(t, keyDir, "real.p8", validKey.pem, 0600)
				path := filepath.Join(keyDir, "link.p8")
				if err := os.Symlink(real, path); err != nil {
					t.Fatalf("linking the key file: %v", err)
				}
				return &mobileAPNsConfig{KeyID: mobileTestPushFileKeyID, TeamID: mobileTestPushFileTeamID, KeyFile: path},
					append(mobileTestPushKeySecrets(path, validKey), real)
			},
			wantSigner: true,
			wantKeyID:  mobileTestPushFileKeyID,
			wantTeamID: mobileTestPushFileTeamID,
			wantKey:    validKey.key,
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			mobileTestPushRunFileRow(t, row)
		})
	}

	t.Run("absent apns.json", func(t *testing.T) {
		home, _, _ := mobileTestPushStateFiles(t)
		var output bytes.Buffer
		signer, err := mobileTestPushLoad(t, home, nil, mobileTestPushEnv(nil), &output)
		if signer != nil || err != nil || output.Len() != 0 {
			t.Errorf("absent apns.json: signer %t, err %v, output length %d, want nil, nil, 0", signer != nil, err, output.Len())
		}
	})
}

// The environment is used alone when any of its variables is
// set: all three selects it, an incomplete one warns with the environment as
// the source and never falls back to a valid apns.json.
func TestMobileAPNsConfigEnvironment(t *testing.T) {
	key := mobileTestPushP256(t)
	t.Run("valid environment wins over apns.json", func(t *testing.T) {
		home, stateDir, keyDir := mobileTestPushStateFiles(t)
		envKeyFile := mobileTestPushKeyFile(t, keyDir, "env.p8", key.pem, 0600)
		fileKey := mobileTestPushP256(t)
		fileKeyFile := mobileTestPushKeyFile(t, keyDir, "file.p8", fileKey.pem, 0600)
		mobileTestPushWriteConfig(t, stateDir, mobileTestPushFileKeyID, mobileTestPushFileTeamID, fileKeyFile)
		env := mobileTestPushEnv(map[string]string{
			"UNREAL_MOBILE_APNS_KEY_ID":   mobileTestPushEnvKeyID,
			"UNREAL_MOBILE_APNS_TEAM_ID":  mobileTestPushEnvTeamID,
			"UNREAL_MOBILE_APNS_KEY_FILE": envKeyFile,
		})
		var output bytes.Buffer
		signer, err := mobileTestPushLoad(t, home, nil, env, &output)
		if err != nil {
			t.Fatalf("mobileLoadAPNs with a valid environment = %v, want nil", err)
		}
		secrets := mobileTestPushKeySecrets(envKeyFile, key)
		if mobileTestPushHoldsSecret(output.String(), secrets...) {
			mobileTestPushAbsent(t, "the output", output.String(), secrets...)
			return
		}
		mobileTestPushCheckSigner(t, signer, mobileTestPushEnvKeyID, mobileTestPushEnvTeamID, key.key)
		if output.Len() != 0 {
			t.Errorf("output length = %d, want none for a valid environment", output.Len())
		}
	})

	partial := []struct {
		name   string
		member string
	}{
		{name: "only keyId", member: "UNREAL_MOBILE_APNS_KEY_ID"},
		{name: "only teamId", member: "UNREAL_MOBILE_APNS_TEAM_ID"},
		{name: "only keyFile", member: "UNREAL_MOBILE_APNS_KEY_FILE"},
	}
	for _, test := range partial {
		t.Run("incomplete environment "+test.name+" warns and ignores apns.json", func(t *testing.T) {
			home, stateDir, keyDir := mobileTestPushStateFiles(t)
			envKeyFile := mobileTestPushKeyFile(t, keyDir, "env.p8", key.pem, 0600)
			fileKeyFile := mobileTestPushKeyFile(t, keyDir, "file.p8", key.pem, 0600)
			mobileTestPushWriteConfig(t, stateDir, mobileTestPushFileKeyID, mobileTestPushFileTeamID, fileKeyFile)
			values := map[string]string{
				"UNREAL_MOBILE_APNS_KEY_ID":   mobileTestPushEnvKeyID,
				"UNREAL_MOBILE_APNS_TEAM_ID":  mobileTestPushEnvTeamID,
				"UNREAL_MOBILE_APNS_KEY_FILE": envKeyFile,
			}
			env := mobileTestPushEnv(map[string]string{test.member: values[test.member]})
			var output bytes.Buffer
			signer, err := mobileTestPushLoad(t, home, nil, env, &output)
			if err != nil {
				t.Fatalf("mobileLoadAPNs with an incomplete environment = %v, want nil", err)
			}
			if signer != nil {
				t.Fatal("mobileLoadAPNs returned a signer for an incomplete environment, want nil")
			}
			secrets := append(mobileTestPushKeySecrets(envKeyFile, key), fileKeyFile)
			mobileTestPushWarning(t, "the output", output.String(), "環境変数", "3 つが必要", secrets...)
			if strings.Contains(output.String(), "apns.json") {
				t.Errorf("output names apns.json, want the environment alone")
			}
		})
	}
}

// Flags win over the environment and apns.json; an incomplete
// or bad flag set is a returned error that prints no warning line.
func TestMobileAPNsConfigFlags(t *testing.T) {
	key := mobileTestPushP256(t)
	t.Run("valid flags win over environment and apns.json", func(t *testing.T) {
		home, stateDir, keyDir := mobileTestPushStateFiles(t)
		flagKeyFile := mobileTestPushKeyFile(t, keyDir, "flag.p8", key.pem, 0600)
		envKeyFile := mobileTestPushKeyFile(t, keyDir, "env.p8", key.pem, 0600)
		fileKeyFile := mobileTestPushKeyFile(t, keyDir, "file.p8", key.pem, 0600)
		mobileTestPushWriteConfig(t, stateDir, mobileTestPushFileKeyID, mobileTestPushFileTeamID, fileKeyFile)
		env := mobileTestPushEnv(map[string]string{
			"UNREAL_MOBILE_APNS_KEY_ID":   mobileTestPushEnvKeyID,
			"UNREAL_MOBILE_APNS_TEAM_ID":  mobileTestPushEnvTeamID,
			"UNREAL_MOBILE_APNS_KEY_FILE": envKeyFile,
		})
		flags := &mobileAPNsConfig{KeyID: mobileTestPushFlagKeyID, TeamID: mobileTestPushFlagTeamID, KeyFile: flagKeyFile}
		var output bytes.Buffer
		signer, err := mobileTestPushLoad(t, home, flags, env, &output)
		if err != nil {
			t.Fatalf("mobileLoadAPNs with valid flags = %v, want nil", err)
		}
		secrets := mobileTestPushKeySecrets(flagKeyFile, key)
		if mobileTestPushHoldsSecret(output.String(), secrets...) {
			mobileTestPushAbsent(t, "the output", output.String(), secrets...)
			return
		}
		mobileTestPushCheckSigner(t, signer, mobileTestPushFlagKeyID, mobileTestPushFlagTeamID, key.key)
		if output.Len() != 0 {
			t.Errorf("output length = %d, want none for valid flags", output.Len())
		}
	})

	bad := []struct {
		name  string
		flags func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string)
	}{
		{
			name: "one flag alone keyId",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				return &mobileAPNsConfig{KeyID: mobileTestPushFlagKeyID}, nil
			},
		},
		{
			name: "one flag alone teamId",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				return &mobileAPNsConfig{TeamID: mobileTestPushFlagTeamID}, nil
			},
		},
		{
			name: "one flag alone keyFile",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "flag.p8", key.pem, 0600)
				return &mobileAPNsConfig{KeyFile: path}, []string{path}
			},
		},
		{
			name: "empty values with every flag given",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				return &mobileAPNsConfig{}, nil
			},
		},
		{
			name: "empty keyFile with the other flags given",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				return &mobileAPNsConfig{KeyID: mobileTestPushFlagKeyID, TeamID: mobileTestPushFlagTeamID}, nil
			},
		},
		{
			name: "bad keyId",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "flag.p8", key.pem, 0600)
				return &mobileAPNsConfig{KeyID: "bad", TeamID: mobileTestPushFlagTeamID, KeyFile: path}, []string{path}
			},
		},
		{
			name: "bad teamId",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "flag.p8", key.pem, 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFlagKeyID, TeamID: "チーム", KeyFile: path}, []string{path}
			},
		},
		{
			name: "missing key file",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				path := filepath.Join(keyDir, "missing.p8")
				return &mobileAPNsConfig{KeyID: mobileTestPushFlagKeyID, TeamID: mobileTestPushFlagTeamID, KeyFile: path}, []string{path}
			},
		},
		{
			name: "key file is not PEM",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				path := mobileTestPushKeyFile(t, keyDir, "flag.p8", []byte("not pem\n"), 0600)
				return &mobileAPNsConfig{KeyID: mobileTestPushFlagKeyID, TeamID: mobileTestPushFlagTeamID, KeyFile: path}, []string{path}
			},
		},
		{
			name: "keyFile is a pasted PEM text",
			flags: func(t *testing.T, keyDir string) (*mobileAPNsConfig, []string) {
				pasted := string(key.pem)
				return &mobileAPNsConfig{KeyID: mobileTestPushFlagKeyID, TeamID: mobileTestPushFlagTeamID, KeyFile: pasted},
					append([]string{pasted}, mobileTestPushKeySecrets("", key)...)
			},
		},
	}
	for _, test := range bad {
		t.Run(test.name, func(t *testing.T) {
			home, stateDir, keyDir := mobileTestPushStateFiles(t)
			// A valid apns.json and environment must not rescue bad flags.
			fileKeyFile := mobileTestPushKeyFile(t, keyDir, "file.p8", key.pem, 0600)
			mobileTestPushWriteConfig(t, stateDir, mobileTestPushFileKeyID, mobileTestPushFileTeamID, fileKeyFile)
			env := mobileTestPushEnv(map[string]string{
				"UNREAL_MOBILE_APNS_KEY_ID":   mobileTestPushEnvKeyID,
				"UNREAL_MOBILE_APNS_TEAM_ID":  mobileTestPushEnvTeamID,
				"UNREAL_MOBILE_APNS_KEY_FILE": fileKeyFile,
			})
			flags, secrets := test.flags(t, keyDir)
			secrets = append(secrets, mobileTestPushKeySecrets("", key)...)
			var output bytes.Buffer
			signer, err := mobileTestPushLoad(t, home, flags, env, &output)
			if signer != nil {
				t.Error("mobileLoadAPNs returned a signer for bad flags, want nil")
			}
			mobileTestPushWantFlagError(t, err, output.String(), "", secrets...)
		})
	}
}

// runMobile with one APNs flag alone, an empty value or a bad
// key returns the settings error before it listens; the error and the output
// carry no key material.
func TestMobileAPNsConfigRunMobileFlags(t *testing.T) {
	key := mobileTestPushP256(t)
	home := mobileTestHome(t)
	mobileTestPushClearEnv(t)
	t.Setenv("HOME", home)
	_, _, keyDir := mobileTestPushStateFiles(t)
	goodKeyFile := mobileTestPushKeyFile(t, keyDir, "good.p8", key.pem, 0600)
	badKeyFile := mobileTestPushKeyFile(t, keyDir, "bad.p8", []byte("not pem\n"), 0600)

	rows := []struct {
		name    string
		args    func(port string) []string
		secrets []string
	}{
		{
			name: "one flag alone",
			args: func(port string) []string {
				return []string{"--port", port, "--apns-key-id", mobileTestPushFlagKeyID}
			},
		},
		{
			name: "empty flag value",
			args: func(port string) []string {
				return []string{"--port", port, "--apns-key-id", "", "--apns-team-id", mobileTestPushFlagTeamID, "--apns-key-file", goodKeyFile}
			},
			secrets: []string{goodKeyFile},
		},
		{
			name: "bad keyId",
			args: func(port string) []string {
				return []string{"--port", port, "--apns-key-id", "bad", "--apns-team-id", mobileTestPushFlagTeamID, "--apns-key-file", goodKeyFile}
			},
			secrets: []string{goodKeyFile},
		},
		{
			name: "key file is not PEM",
			args: func(port string) []string {
				return []string{"--port", port, "--apns-key-id", mobileTestPushFlagKeyID, "--apns-team-id", mobileTestPushFlagTeamID, "--apns-key-file", badKeyFile}
			},
			secrets: []string{badKeyFile},
		},
		{
			name: "keyFile is a pasted PEM text",
			args: func(port string) []string {
				return []string{"--port", port, "--apns-key-id", mobileTestPushFlagKeyID, "--apns-team-id", mobileTestPushFlagTeamID, "--apns-key-file", string(key.pem)}
			},
			secrets: mobileTestPushKeySecrets("", key),
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			port := mobileTestPushBusyPort(t)
			var output bytes.Buffer
			err := mobileTestPushRunMobile(t, row.args(port), &output)
			secrets := append(row.secrets, mobileTestPushKeySecrets("", key)...)
			mobileTestPushWantFlagError(t, err, output.String(), "", secrets...)
		})
	}
}

// runMobile with a broken apns.json warns once and keeps
// serving until the context is canceled.
func TestMobileAPNsConfigRunMobileServesWithBrokenFile(t *testing.T) {
	key := mobileTestPushP256(t)
	home := mobileTestHome(t)
	mobileTestPushClearEnv(t)
	t.Setenv("HOME", home)
	stateDir := mobileTestPushStateDir(t, home)
	broken := append([]byte(`{"keyId":"`+mobileTestPushFileKeyID+`","teamId":"`+mobileTestPushFileTeamID+`","keyFile":"`), key.pem...)
	mobileTestPushWriteRawConfig(t, stateDir, broken)

	ctx, cancel := context.WithCancel(t.Context())
	output := newMobileTestOutput()
	done := make(chan error, 1)
	go func() { done <- runMobile(ctx, []string{"--port", "0"}, output) }()
	stopped := false
	t.Cleanup(func() {
		cancel()
		if stopped {
			return
		}
		select {
		case <-done:
		case <-time.After(mobileTestPushPatience):
		}
	})
	line := mobileTestPushWaitLine(t, output, "listening on http://")
	warningLine := mobileTestPushWaitLine(t, output, "警告: APNs の設定（apns.json）を使えないため、プッシュ通知を送りません: ")
	if !strings.Contains(warningLine, "正しい JSON") {
		t.Errorf("warning line does not name the broken JSON")
	}
	output.mu.Lock()
	text := output.buffer.String()
	output.mu.Unlock()
	if count := strings.Count(text, "警告: APNs の設定"); count != 1 {
		t.Errorf("warning lines = %d, want 1", count)
	}
	secrets := mobileTestPushKeySecrets("", key)
	if mobileTestPushHoldsSecret(text, secrets...) {
		mobileTestPushAbsent(t, "the output", text, secrets...)
		return
	}
	baseURL := strings.TrimPrefix(line, "listening on ")
	request, err := http.NewRequest(http.MethodGet, baseURL+"/sessions", nil)
	if err != nil {
		t.Fatalf("building GET /sessions: %v", err)
	}
	response, err := (&http.Client{Timeout: mobileTestPushPatience}).Do(request)
	if err != nil {
		t.Fatalf("GET /sessions on the serving bridge: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /sessions status = %d, want %d", response.StatusCode, http.StatusUnauthorized)
	}
	cancel()
	select {
	case err := <-done:
		stopped = true
		if err != nil {
			t.Errorf("runMobile returned %v, want nil after cancellation", err)
		}
	case <-time.After(mobileTestPushPatience):
		t.Fatal("runMobile did not return after cancellation")
	}
}

// runMobile with a valid apns.json starts the sender: it holds apns.lock while
// it serves and releases it at the end. No device has a token, so nothing is
// sent.
func TestMobileAPNsConfigRunMobileStartsSender(t *testing.T) {
	key := mobileTestPushP256(t)
	home := mobileTestHome(t)
	mobileTestPushClearEnv(t)
	t.Setenv("HOME", home)
	stateDir := mobileTestPushStateDir(t, home)
	path := mobileTestPushKeyFile(t, home, "AuthKey.p8", key.pem, 0600)
	mobileTestPushWriteConfig(t, stateDir, mobileTestPushFileKeyID, mobileTestPushFileTeamID, path)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	output := newMobileTestOutput()
	done := make(chan error, 1)
	go func() { done <- runMobile(ctx, []string{"--port", "0"}, output) }()
	mobileTestPushWaitLine(t, output, "listening on http://")
	if lock, err := mobileLockAPNs(home); err == nil {
		_ = lock.Close()
		t.Error("apns.lock is free while runMobile serves, want the sender to hold it")
	}
	if text := mobileTestPushText(output); strings.Contains(text, "警告") || strings.Contains(text, path) {
		t.Errorf("output = %q, want no warning and no key path", text)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("runMobile returned %v, want nil after cancellation", err)
		}
	case <-time.After(mobileTestPushPatience):
		t.Fatal("runMobile did not return after cancellation")
	}
	lock, err := mobileLockAPNs(home)
	if err != nil {
		t.Fatalf("apns.lock after runMobile: %v", err)
	}
	_ = lock.Close()
}

// mobileLockAPNs holds one lock per home, fails a second lock
// with the fixed text, and works again after the first is closed.
func TestMobileAPNsConfigLock(t *testing.T) {
	home := t.TempDir()
	first, err := mobileLockAPNs(home)
	if err != nil {
		t.Fatalf("first mobileLockAPNs: %v", err)
	}
	path := filepath.Join(mobileStateDirectory(home), "apns.lock")
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat apns.lock: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Errorf("apns.lock mode = %v, want a regular file 0600", info.Mode())
	}
	second, err := mobileLockAPNs(home)
	if err == nil {
		_ = mobileTestPushUnlock(second)
		t.Fatal("second mobileLockAPNs succeeded, want the busy error")
	}
	if err.Error() != "別のブリッジがプッシュ通知を送信中です" {
		t.Errorf("second mobileLockAPNs error = %q, want the fixed busy text", err.Error())
	}
	if second != nil {
		t.Errorf("second mobileLockAPNs returned a file with its error, want nil")
	}
	if err := mobileTestPushUnlock(first); err != nil {
		t.Fatalf("unlocking the first lock: %v", err)
	}
	third, err := mobileLockAPNs(home)
	if err != nil {
		t.Fatalf("mobileLockAPNs after the first was closed: %v", err)
	}
	if err := mobileTestPushUnlock(third); err != nil {
		t.Fatalf("unlocking the third lock: %v", err)
	}
}

// A second bridge in one home warns and stays without push,
// and a third bridge starts after the first one closes.
func TestMobileAPNsConfigSecondBridgeWarns(t *testing.T) {
	key := mobileTestPushP256(t)
	home := t.TempDir()
	const busyWarning = "警告: このブリッジからはプッシュ通知を送りません: 別のブリッジがプッシュ通知を送信中です\n"

	guard1, bridge1, _ := mobileTestPushGuard(t, home, nil)
	signer1 := newMobileAPNsSigner(mobileTestPushFlagKeyID, mobileTestPushFlagTeamID, key.key)
	a1 := newMobileAPNs(bridge1, guard1.auth, signer1)
	bridge1.startAPNs(a1)
	if bridge1.apns != a1 {
		t.Fatalf("first bridge.apns = %p, want the started sender", bridge1.apns)
	}

	guard2, bridge2, output2 := mobileTestPushGuard(t, home, nil)
	signer2 := newMobileAPNsSigner(mobileTestPushFlagKeyID, mobileTestPushFlagTeamID, key.key)
	a2 := newMobileAPNs(bridge2, guard2.auth, signer2)
	bridge2.startAPNs(a2)
	if bridge2.apns != nil {
		t.Errorf("second bridge.apns = %p, want nil while the first holds the lock", bridge2.apns)
	}
	if got := mobileTestPushText(output2); got != busyWarning {
		t.Errorf("second bridge output = %q, want %q", got, busyWarning)
	}

	bridge1.close()
	guard3, bridge3, _ := mobileTestPushGuard(t, home, nil)
	signer3 := newMobileAPNsSigner(mobileTestPushFlagKeyID, mobileTestPushFlagTeamID, key.key)
	a3 := newMobileAPNs(bridge3, guard3.auth, signer3)
	bridge3.startAPNs(a3)
	if bridge3.apns != a3 {
		t.Errorf("third bridge.apns = %p, want the started sender after the first closed", bridge3.apns)
	}
}

// mobileTestPushUnlock releases a lock taken by mobileLockAPNs and closes it.
func mobileTestPushUnlock(file *os.File) error {
	if file == nil {
		return nil
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}
