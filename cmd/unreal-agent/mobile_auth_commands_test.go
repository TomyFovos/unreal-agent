//go:build linux || darwin

package main

import (
	"bytes"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// mobileTestCommandsAuth returns the auth of a temporary home (14.1).
func mobileTestCommandsAuth(t *testing.T) (mobileAuth, string) {
	t.Helper()
	home := t.TempDir()
	return mobileAuthFor(home), home
}

// mobileTestPairNoTailscale replaces the tailscale lookups of 3.2 with a
// machine that has neither tailscale on PATH nor the macOS app, so a test of
// mobile pair never runs the real tailscale. A serve status call fails the
// test.
func mobileTestPairNoTailscale(t *testing.T) {
	t.Helper()
	mobileQRTestTailscaleHooks(t,
		func(file string) (string, error) {
			return "", errors.New("tailscale is not installed")
		},
		func(path string) bool { return false },
		func(executable string) ([]byte, error) {
			t.Errorf("unexpected tailscale serve status call: %s", executable)
			return nil, errors.New("unexpected tailscale serve status call")
		})
}

// mobileTestCommandsPairFiveLines is the five lines mobile pair prints for a
// display code and an expiry time (6.1).
func mobileTestCommandsPairFiveLines(display, expiry string) string {
	return "ペアリングコード: " + display + "\n" +
		"期限: " + expiry + " まで（10分）\n" +
		"iPhone のアプリに、接続先の URL とこのコードを入れてください。\n" +
		"URL は、Tailscale を動かしている側で tailscale serve status を実行すると出る https の URL です。\n" +
		"ブリッジを --tailscale で起動したときは、ブリッジが起動時に出す https の URL です。\n"
}

// mobileTestCommandsPairUnknownTarget is the line of 3.1 when no connection
// target is known.
const mobileTestCommandsPairUnknownTarget = "接続先が分からないため QR を出せません。--url <接続先の URL> を付けて実行してください\n"

// mobileTestCommandsDevicesFile is the devices.json of a test home (3.2).
func mobileTestCommandsDevicesFile(home string) string {
	return filepath.Join(home, ".local", "state", "unreal-agent-mobile", "devices.json")
}

// mobileTestCommandsSeedDevices stores devices in a test home (3.2).
func mobileTestCommandsSeedDevices(t *testing.T, auth mobileAuth, devices ...mobileDevice) {
	t.Helper()
	err := auth.mobileUpdateState(func(state *mobileState) error {
		state.Devices = append(state.Devices, devices...)
		return nil
	})
	if err != nil {
		t.Fatalf("seeding devices: %v", err)
	}
}

// TestMobileCommandsPair checks the five lines of mobile pair, the line of
// 3.1 when no connection target is known, and the waiting code it writes
// (6.1).
func TestMobileCommandsPair(t *testing.T) {
	auth, _ := mobileTestCommandsAuth(t)
	mobileTestPairNoTailscale(t)
	now := time.Date(2026, 11, 25, 21, 37, 12, 0, time.Local)
	auth.now = func() time.Time { return now }
	auth.rand = bytes.NewReader([]byte{1, 2, 3, 4, 5})
	var output strings.Builder
	if err := mobileRunPair(auth, "", &output); err != nil {
		t.Fatalf("mobileRunPair: %v", err)
	}
	want := "ペアリングコード: 0410-6105\n" +
		"期限: 21:47 まで（10分）\n" +
		"iPhone のアプリに、接続先の URL とこのコードを入れてください。\n" +
		"URL は、Tailscale を動かしている側で tailscale serve status を実行すると出る https の URL です。\n" +
		"ブリッジを --tailscale で起動したときは、ブリッジが起動時に出す https の URL です。\n" +
		mobileTestCommandsPairUnknownTarget
	if output.String() != want {
		t.Fatalf("mobileRunPair output = %q, want %q", output.String(), want)
	}
	if strings.Contains(output.String(), "://") {
		t.Fatalf("mobileRunPair printed a URL: %q", output.String())
	}
	state, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("reading state: %v", err)
	}
	if state.Pairing == nil {
		t.Fatal("mobileRunPair wrote no pairing")
	}
	if got, want := state.Pairing.CodeHash, mobilePairHash("04106105"); got != want {
		t.Fatalf("pairing CodeHash = %q, want %q", got, want)
	}
	if got, want := state.Pairing.ExpiresAt, now.Add(10*time.Minute); !got.Equal(want) {
		t.Fatalf("pairing ExpiresAt = %v, want %v", got, want)
	}
	if len(state.Devices) != 0 {
		t.Fatalf("mobileRunPair changed devices: %v", state.Devices)
	}
}

// TestMobileCommandsDevices checks the lines of mobile devices: oldest pairing
// first, the ID, the safe name and the local time, with no token or hash (T10).
func TestMobileCommandsDevices(t *testing.T) {
	t.Run("oldest first", func(t *testing.T) {
		auth, _ := mobileTestCommandsAuth(t)
		token := "mobile-test-token-3f9a"
		devices := []mobileDevice{
			{ID: "7b0d5e91", Name: "iPad mini", TokenHash: mobileTokenHash("mobile-test-token-7b0d"),
				PairedAt: time.Date(2026, 11, 26, 8, 2, 0, 0, time.Local)},
			{ID: "9c2e4a10", Name: "\x07iPhone\x1b[31m", TokenHash: mobileTokenHash("mobile-test-token-9c2e"),
				PairedAt: time.Date(2026, 11, 26, 9, 15, 0, 0, time.Local)},
			{ID: "3f9a1c2e", Name: "iPhone", TokenHash: mobileTokenHash(token),
				PairedAt: time.Date(2026, 11, 25, 21, 40, 0, 0, time.Local)},
		}
		mobileTestCommandsSeedDevices(t, auth, devices...)
		var output strings.Builder
		if err := mobileRunDevices(auth, &output); err != nil {
			t.Fatalf("mobileRunDevices: %v", err)
		}
		want := "3f9a1c2e  iPhone      2026-11-25 21:40\n" +
			"7b0d5e91  iPad mini   2026-11-26 08:02\n" +
			"9c2e4a10  iPhone[31m  2026-11-26 09:15\n"
		if output.String() != want {
			t.Fatalf("mobileRunDevices output = %q, want %q", output.String(), want)
		}
		if strings.Contains(output.String(), token) {
			t.Fatalf("mobileRunDevices printed a token: %q", output.String())
		}
		for _, device := range devices {
			if strings.Contains(output.String(), device.TokenHash) {
				t.Fatalf("mobileRunDevices printed a token hash: %q", output.String())
			}
		}
		if strings.ContainsAny(output.String(), "\x07\x1b") {
			t.Fatalf("mobileRunDevices printed a control character: %q", output.String())
		}
		if !strings.Contains(output.String(), "iPhone[31m") {
			t.Fatalf("mobileRunDevices lost the safe name: %q", output.String())
		}
	})

	t.Run("no devices", func(t *testing.T) {
		auth, _ := mobileTestCommandsAuth(t)
		var output strings.Builder
		if err := mobileRunDevices(auth, &output); err != nil {
			t.Fatalf("mobileRunDevices: %v", err)
		}
		if want := "ペアリングした端末はありません\n"; output.String() != want {
			t.Fatalf("mobileRunDevices output = %q, want %q", output.String(), want)
		}
	})
}

// TestMobileCommandsRevoke checks the two lines of mobile revoke and the state
// it leaves (6.3, T11).
func TestMobileCommandsRevoke(t *testing.T) {
	t.Run("removes the device", func(t *testing.T) {
		auth, home := mobileTestCommandsAuth(t)
		revoked := mobileDevice{ID: "3f9a1c2e", Name: "iPhone",
			TokenHash: mobileTokenHash("mobile-test-token-3f9a"),
			PairedAt:  time.Date(2026, 11, 25, 21, 40, 0, 0, time.Local)}
		kept := mobileDevice{ID: "7b0d5e91", Name: "iPad mini",
			TokenHash: mobileTokenHash("mobile-test-token-7b0d"),
			PairedAt:  time.Date(2026, 11, 26, 8, 2, 0, 0, time.Local)}
		mobileTestCommandsSeedDevices(t, auth, kept, revoked)
		var output strings.Builder
		if err := mobileRunRevoke(auth, revoked.ID, &output); err != nil {
			t.Fatalf("mobileRunRevoke: %v", err)
		}
		want := "3f9a1c2e（iPhone）を無効にしました。\n" +
			"この端末の配信は次の登録確認時に終了します。\n"
		if output.String() != want {
			t.Fatalf("mobileRunRevoke output = %q, want %q", output.String(), want)
		}
		if strings.Contains(output.String(), revoked.TokenHash) {
			t.Fatalf("mobileRunRevoke printed a token hash: %q", output.String())
		}
		state, err := auth.mobileReadState()
		if err != nil {
			t.Fatalf("reading state: %v", err)
		}
		if len(state.Devices) != 1 || state.Devices[0].ID != kept.ID {
			t.Fatalf("devices after revoke = %v, want only %s", state.Devices, kept.ID)
		}
		data, err := os.ReadFile(mobileTestCommandsDevicesFile(home))
		if err != nil {
			t.Fatalf("reading devices.json: %v", err)
		}
		if strings.Contains(string(data), revoked.ID) {
			t.Fatalf("devices.json still holds the revoked device: %s", data)
		}
		if strings.Contains(string(data), revoked.TokenHash) {
			t.Fatalf("devices.json still holds the revoked token hash: %s", data)
		}
		if !strings.Contains(string(data), kept.ID) {
			t.Fatalf("devices.json lost the kept device: %s", data)
		}
	})

	t.Run("control characters in the name", func(t *testing.T) {
		auth, _ := mobileTestCommandsAuth(t)
		device := mobileDevice{ID: "9c2e4a10", Name: "\x07iPad\x1b[2m",
			TokenHash: mobileTokenHash("mobile-test-token-9c2e"),
			PairedAt:  time.Date(2026, 11, 26, 9, 15, 0, 0, time.Local)}
		mobileTestCommandsSeedDevices(t, auth, device)
		var output strings.Builder
		if err := mobileRunRevoke(auth, device.ID, &output); err != nil {
			t.Fatalf("mobileRunRevoke: %v", err)
		}
		want := "9c2e4a10（iPad[2m）を無効にしました。\n" +
			"この端末の配信は次の登録確認時に終了します。\n"
		if output.String() != want {
			t.Fatalf("mobileRunRevoke output = %q, want %q", output.String(), want)
		}
		if strings.ContainsAny(output.String(), "\x07\x1b") {
			t.Fatalf("mobileRunRevoke printed a control character: %q", output.String())
		}
	})

	t.Run("unknown ID", func(t *testing.T) {
		auth, home := mobileTestCommandsAuth(t)
		kept := mobileDevice{ID: "7b0d5e91", Name: "iPad mini",
			TokenHash: mobileTokenHash("mobile-test-token-7b0d"),
			PairedAt:  time.Date(2026, 11, 26, 8, 2, 0, 0, time.Local)}
		mobileTestCommandsSeedDevices(t, auth, kept)
		path := mobileTestCommandsDevicesFile(home)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading devices.json: %v", err)
		}
		var output strings.Builder
		err = mobileRunRevoke(auth, "00000000", &output)
		if err == nil {
			t.Fatal("mobileRunRevoke accepted an unknown ID")
		}
		if want := "端末 00000000 はありません。unreal-agent mobile devices で ID を確かめてください"; err.Error() != want {
			t.Fatalf("mobileRunRevoke error = %q, want %q", err.Error(), want)
		}
		if output.Len() != 0 {
			t.Fatalf("mobileRunRevoke printed %q for an unknown ID", output.String())
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading devices.json: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("devices.json changed: %s, want %s", after, before)
		}
		state, err := auth.mobileReadState()
		if err != nil {
			t.Fatalf("reading state: %v", err)
		}
		if len(state.Devices) != 1 || state.Devices[0].ID != kept.ID {
			t.Fatalf("devices after an unknown revoke = %v, want only %s", state.Devices, kept.ID)
		}
	})
}

// TestMobileCommandsPairWithURL checks the QR code and the line under it for
// --url (3.1, 3.2), and that the pairing link carries the URL and the display
// code in the shape of chapter 2.
func TestMobileCommandsPairWithURL(t *testing.T) {
	auth, _ := mobileTestCommandsAuth(t)
	mobileTestPairNoTailscale(t)
	now := time.Date(2026, 11, 25, 21, 37, 12, 0, time.Local)
	auth.now = func() time.Time { return now }
	auth.rand = bytes.NewReader([]byte{1, 2, 3, 4, 5})
	const baseURL = "https://phone.example.ts.net"
	var output strings.Builder
	if err := mobileRunPair(auth, baseURL, &output); err != nil {
		t.Fatalf("mobileRunPair: %v", err)
	}
	const display = "0410-6105"
	link := mobileQRPairLink(baseURL, display)
	qrText, err := mobileQRCode(link)
	if err != nil {
		t.Fatalf("mobileQRCode: %v", err)
	}
	want := mobileTestCommandsPairFiveLines(display, "21:47") +
		qrText + "QR の接続先: " + baseURL + "\n"
	if output.String() != want {
		t.Fatalf("mobileRunPair output = %q, want %q", output.String(), want)
	}
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatalf("parsing the pairing link %q: %v", link, err)
	}
	if parsed.Scheme != "unreal-agent-mobile" || parsed.Host != "pair" {
		t.Errorf("pairing link = %q, want the unreal-agent-mobile://pair scheme", link)
	}
	query := parsed.Query()
	if len(query) != 2 || query.Get("url") != baseURL || query.Get("code") != display {
		t.Errorf("pairing link query = %v, want url=%q code=%q only", query, baseURL, display)
	}
	state, err := auth.mobileReadState()
	if err != nil {
		t.Fatalf("reading state: %v", err)
	}
	if state.Pairing == nil || state.Pairing.CodeHash != mobilePairHash("04106105") {
		t.Errorf("pairing = %+v, want the hash of the display code", state.Pairing)
	}
}

// TestMobileCommandsPairFromListenURL checks that mobile pair uses the https
// URL kept by a --tailscale bridge (3.1, 3.2, 3.3).
func TestMobileCommandsPairFromListenURL(t *testing.T) {
	auth, _ := mobileTestCommandsAuth(t)
	mobileTestPairNoTailscale(t)
	auth.now = func() time.Time { return time.Date(2026, 11, 25, 21, 37, 12, 0, time.Local) }
	auth.rand = bytes.NewReader([]byte{1, 2, 3, 4, 5})
	const baseURL = "https://phone.example.ts.net"
	if err := auth.mobileWriteListen(8787, baseURL); err != nil {
		t.Fatalf("mobileWriteListen: %v", err)
	}
	var output strings.Builder
	if err := mobileRunPair(auth, "", &output); err != nil {
		t.Fatalf("mobileRunPair: %v", err)
	}
	qrText, err := mobileQRCode(mobileQRPairLink(baseURL, "0410-6105"))
	if err != nil {
		t.Fatalf("mobileQRCode: %v", err)
	}
	want := mobileTestCommandsPairFiveLines("0410-6105", "21:47") +
		qrText + "QR の接続先: " + baseURL + "\n"
	if output.String() != want {
		t.Fatalf("mobileRunPair output = %q, want %q", output.String(), want)
	}
}

// TestMobileCommandsPairFromListenPort checks that mobile pair asks the serve
// status for the port kept in listen.json (3.1, 3.2, 3.3).
func TestMobileCommandsPairFromListenPort(t *testing.T) {
	const baseURL = "https://phone.example.ts.net"
	probes := []struct {
		name       string
		listenPort int
		servePort  int
		wantURL    bool
	}{
		{name: "matching port", listenPort: 9999, servePort: 9999, wantURL: true},
		{name: "other port", listenPort: 9998, servePort: 9999, wantURL: false},
	}
	for _, probe := range probes {
		t.Run(probe.name, func(t *testing.T) {
			auth, _ := mobileTestCommandsAuth(t)
			auth.now = func() time.Time { return time.Date(2026, 11, 25, 21, 37, 12, 0, time.Local) }
			auth.rand = bytes.NewReader([]byte{1, 2, 3, 4, 5})
			if err := auth.mobileWriteListen(probe.listenPort, ""); err != nil {
				t.Fatalf("mobileWriteListen: %v", err)
			}
			status := `{"Web":{"phone.example.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:` + strconv.Itoa(probe.servePort) + `"}}}}}`
			mobileQRTestTailscaleHooks(t,
				func(file string) (string, error) {
					if file != "tailscale" {
						t.Errorf("tailscale lookup = %q, want tailscale", file)
					}
					return "/usr/local/bin/tailscale", nil
				},
				func(path string) bool {
					t.Errorf("unexpected tailscale path check for %q", path)
					return false
				},
				func(executable string) ([]byte, error) {
					if executable != "/usr/local/bin/tailscale" {
						t.Errorf("tailscale executable = %q, want /usr/local/bin/tailscale", executable)
					}
					return []byte(status), nil
				})
			var output strings.Builder
			if err := mobileRunPair(auth, "", &output); err != nil {
				t.Fatalf("mobileRunPair: %v", err)
			}
			five := mobileTestCommandsPairFiveLines("0410-6105", "21:47")
			if probe.wantURL {
				qrText, err := mobileQRCode(mobileQRPairLink(baseURL, "0410-6105"))
				if err != nil {
					t.Fatalf("mobileQRCode: %v", err)
				}
				want := five + qrText + "QR の接続先: " + baseURL + "\n"
				if output.String() != want {
					t.Fatalf("mobileRunPair output = %q, want %q", output.String(), want)
				}
				return
			}
			if want := five + mobileTestCommandsPairUnknownTarget; output.String() != want {
				t.Fatalf("mobileRunPair output = %q, want %q", output.String(), want)
			}
		})
	}
}

// TestMobileCommandsPairRejectsInvalidURL checks that a --url that is not an
// absolute http or https URL is the usage error, writes no pairing.json and
// makes no code (3.2).
func TestMobileCommandsPairRejectsInvalidURL(t *testing.T) {
	probes := []string{"not a url", "ftp://example.test", "https://", "/relative", "https://exa mple.test"}
	for _, value := range probes {
		t.Run(value, func(t *testing.T) {
			auth, home := mobileTestCommandsAuth(t)
			mobileTestPairNoTailscale(t)
			// No bytes: reading them would make the error of mobilePairCode, not
			// the usage error.
			auth.rand = bytes.NewReader(nil)
			var output strings.Builder
			err := mobileRunPair(auth, value, &output)
			if err == nil || err.Error() != mobileUsage {
				t.Fatalf("mobileRunPair(%q) error = %v, want %q", value, err, mobileUsage)
			}
			if output.Len() != 0 {
				t.Errorf("mobileRunPair(%q) printed %q, want nothing", value, output.String())
			}
			pairingPath := filepath.Join(home, ".local", "state", "unreal-agent-mobile", "pairing.json")
			if _, statErr := os.Stat(pairingPath); statErr == nil || !os.IsNotExist(statErr) {
				t.Errorf("pairing.json exists after invalid --url %q: %v", value, statErr)
			}
		})
	}
}
