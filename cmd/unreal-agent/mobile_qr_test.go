//go:build linux || darwin

package main

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rsc.io/qr"
)

// mobileQRTestTailscaleHooks replaces the tailscale lookups of
// mobileResolvePairBaseURL for one test and restores them afterwards.
func mobileQRTestTailscaleHooks(t *testing.T,
	lookPath func(string) (string, error),
	exists func(string) bool,
	status func(string) ([]byte, error),
) {
	t.Helper()
	oldLookPath, oldExists, oldStatus := mobileTailscaleLookPath, mobileTailscalePathExists, mobileTailscaleServeStatus
	mobileTailscaleLookPath = lookPath
	mobileTailscalePathExists = exists
	mobileTailscaleServeStatus = status
	t.Cleanup(func() {
		mobileTailscaleLookPath = oldLookPath
		mobileTailscalePathExists = oldExists
		mobileTailscaleServeStatus = oldStatus
	})
}

// mobileQRTestNoTailscale fails the test when anything tries to find or run
// tailscale.
func mobileQRTestNoTailscale(t *testing.T) {
	t.Helper()
	mobileQRTestTailscaleHooks(t,
		func(file string) (string, error) {
			t.Fatalf("unexpected tailscale lookup for %q", file)
			return "", errors.New("unexpected tailscale lookup")
		},
		func(path string) bool {
			t.Fatalf("unexpected tailscale path check for %q", path)
			return false
		},
		func(executable string) ([]byte, error) {
			t.Fatalf("unexpected tailscale invocation %q", executable)
			return nil, errors.New("unexpected tailscale invocation")
		})
}

// TestMobileQRPairLink checks the content of the pairing QR code (2章).
func TestMobileQRPairLink(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
		code    string
		want    string
	}{
		{
			name:    "tailnet URL",
			baseURL: "https://example.tailnet.ts.net",
			code:    "ABCD-EFGH",
			want:    "unreal-agent-mobile://pair?url=https%3A%2F%2Fexample.tailnet.ts.net&code=ABCD-EFGH",
		},
		{
			name:    "port, path and query",
			baseURL: "https://example.ts.net:8443/base?x=1&y=a b",
			code:    "0000-0000",
			want:    "unreal-agent-mobile://pair?url=https%3A%2F%2Fexample.ts.net%3A8443%2Fbase%3Fx%3D1%26y%3Da+b&code=0000-0000",
		},
		{
			name:    "http URL and display code",
			baseURL: "http://127.0.0.1:8787",
			code:    "7KQ2-M9XD",
			want:    "unreal-agent-mobile://pair?url=http%3A%2F%2F127.0.0.1%3A8787&code=7KQ2-M9XD",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			link := mobileQRPairLink(test.baseURL, test.code)
			if link != test.want {
				t.Fatalf("mobileQRPairLink(%q, %q) = %q, want %q", test.baseURL, test.code, link, test.want)
			}
			if !strings.HasPrefix(link, "unreal-agent-mobile://pair?url=") {
				t.Fatalf("link %q does not start with the pairing URL of 2章", link)
			}
			parsed, err := url.Parse(link)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", link, err)
			}
			if parsed.Scheme != "unreal-agent-mobile" || parsed.Host != "pair" || parsed.Path != "" {
				t.Fatalf("link %q parses as scheme %q host %q path %q, want unreal-agent-mobile pair /", link, parsed.Scheme, parsed.Host, parsed.Path)
			}
			values, err := url.ParseQuery(parsed.RawQuery)
			if err != nil {
				t.Fatalf("url.ParseQuery(%q): %v", parsed.RawQuery, err)
			}
			if len(values) != 2 {
				t.Fatalf("link %q has query items %v, want only url and code", link, values)
			}
			if got := values.Get("url"); got != test.baseURL {
				t.Errorf("link url = %q, want %q", got, test.baseURL)
			}
			if got := values.Get("code"); got != test.code {
				t.Errorf("link code = %q, want %q", got, test.code)
			}
			if !strings.HasPrefix(parsed.RawQuery, "url=") {
				t.Errorf("link query %q does not put url first", parsed.RawQuery)
			}
			if strings.Contains(link, "token") || strings.Contains(link, "device") {
				t.Errorf("link %q carries an item other than url and code", link)
			}
		})
	}
}

// mobileQRTestStateDirectory is the state directory of a test home.
func mobileQRTestStateDirectory(home string) string {
	return filepath.Join(home, ".local", "state", "unreal-agent-mobile")
}

// TestMobileQRListenRecord checks the writing and reading of listen.json
// (3.3, 3.2).
func TestMobileQRListenRecord(t *testing.T) {
	home := t.TempDir()
	auth := mobileAuthFor(home)
	path := filepath.Join(mobileQRTestStateDirectory(home), "listen.json")

	record, found, err := auth.mobileReadListen()
	if err != nil || found || record != (mobileListenRecord{}) {
		t.Fatalf("mobileReadListen with no state directory = (%+v, %v, %v), want zero, false, nil", record, found, err)
	}

	if err := auth.mobileWriteListen(8787, "https://mac.tailnet.ts.net"); err != nil {
		t.Fatalf("mobileWriteListen: %v", err)
	}
	directoryInfo, err := os.Stat(mobileQRTestStateDirectory(home))
	if err != nil {
		t.Fatalf("stat state directory: %v", err)
	}
	if directoryInfo.Mode().Perm() != 0700 {
		t.Errorf("state directory mode = %o, want 0700", directoryInfo.Mode().Perm())
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat listen.json: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Errorf("listen.json mode = %v, want regular file 0600", info.Mode())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read listen.json: %v", err)
	}
	if want := `{"port":8787,"url":"https://mac.tailnet.ts.net"}`; string(data) != want {
		t.Errorf("listen.json = %q, want %q", data, want)
	}
	entries, err := os.ReadDir(mobileQRTestStateDirectory(home))
	if err != nil {
		t.Fatalf("read state directory: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "listen.json" {
		t.Errorf("state directory entries = %v, want only listen.json", entries)
	}
	record, found, err = auth.mobileReadListen()
	if err != nil || !found || record.Port != 8787 || record.URL != "https://mac.tailnet.ts.net" {
		t.Fatalf("mobileReadListen = (%+v, %v, %v), want port 8787 and saved URL", record, found, err)
	}

	if err := auth.mobileWriteListen(9000, ""); err != nil {
		t.Fatalf("mobileWriteListen without URL: %v", err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read rewritten listen.json: %v", err)
	}
	if want := `{"port":9000}`; string(data) != want {
		t.Errorf("listen.json without URL = %q, want %q", data, want)
	}
	record, found, err = auth.mobileReadListen()
	if err != nil || !found || record.Port != 9000 || record.URL != "" {
		t.Fatalf("mobileReadListen after rewrite = (%+v, %v, %v), want port 9000 without URL", record, found, err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("stat rewritten listen.json: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("rewritten listen.json mode = %o, want 0600", info.Mode().Perm())
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove listen.json: %v", err)
	}
	record, found, err = auth.mobileReadListen()
	if err != nil || found || record != (mobileListenRecord{}) {
		t.Fatalf("mobileReadListen without listen.json = (%+v, %v, %v), want zero, false, nil", record, found, err)
	}

	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatalf("write invalid listen.json: %v", err)
	}
	if _, _, err := auth.mobileReadListen(); err == nil {
		t.Fatal("mobileReadListen accepted invalid JSON, want an error")
	}
	if err := os.WriteFile(path, []byte(`{"port":8787}`), 0600); err != nil {
		t.Fatalf("write listen.json: %v", err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatalf("chmod listen.json: %v", err)
	}
	if _, _, err := auth.mobileReadListen(); err == nil {
		t.Fatal("mobileReadListen accepted 0644 listen.json, want an error")
	}

	otherHome := t.TempDir()
	otherAuth := mobileAuthFor(otherHome)
	otherDirectory := mobileQRTestStateDirectory(otherHome)
	if err := os.MkdirAll(otherDirectory, 0700); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	if err := os.Chmod(otherDirectory, 0755); err != nil {
		t.Fatalf("chmod state directory: %v", err)
	}
	if err := otherAuth.mobileWriteListen(8787, ""); err == nil {
		t.Fatal("mobileWriteListen accepted a 0755 state directory, want an error")
	}
}

// mobileQRTestDecodeANSI interprets the ANSI colors and half-block characters
// of mobileQRCode as a grid of black and white modules.
func mobileQRTestDecodeANSI(t *testing.T, output string) [][]bool {
	t.Helper()
	if output == "" {
		t.Fatal("mobileQRCode returned empty output")
	}
	if !strings.HasSuffix(output, "\n") {
		t.Fatalf("mobileQRCode output does not end with a newline: %q", output)
	}
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	var grid [][]bool
	width := -1
	for lineIndex, line := range lines {
		runes := []rune(line)
		fgBlack, bgWhite := false, false
		sawBlackForeground, sawWhiteBackground := false, false
		reset := false
		upperRow := make([]bool, 0, len(runes))
		lowerRow := make([]bool, 0, len(runes))
		for index := 0; index < len(runes); {
			if runes[index] == '\x1b' {
				if index+1 >= len(runes) || runes[index+1] != '[' {
					t.Fatalf("line %d: malformed escape at %q", lineIndex, string(runes[index:]))
				}
				end := index + 2
				for end < len(runes) && ((runes[end] >= '0' && runes[end] <= '9') || runes[end] == ';') {
					end++
				}
				if end >= len(runes) || runes[end] != 'm' {
					t.Fatalf("line %d: malformed escape at %q", lineIndex, string(runes[index:end]))
				}
				for _, parameter := range strings.Split(string(runes[index+2:end]), ";") {
					switch parameter {
					case "0":
						fgBlack, bgWhite = false, false
						reset = true
					case "30":
						fgBlack = true
						sawBlackForeground = true
					case "47":
						bgWhite = true
						sawWhiteBackground = true
					default:
						t.Fatalf("line %d: unexpected SGR parameter %q", lineIndex, parameter)
					}
				}
				index = end + 1
				continue
			}
			if reset {
				t.Fatalf("line %d: character after reset", lineIndex)
			}
			if !sawBlackForeground || !sawWhiteBackground {
				t.Fatalf("line %d: QR cell drawn without explicit black foreground and white background", lineIndex)
			}
			backgroundBlack := !bgWhite
			var upperBlack, lowerBlack bool
			switch runes[index] {
			case ' ':
				upperBlack, lowerBlack = backgroundBlack, backgroundBlack
			case '█':
				upperBlack, lowerBlack = fgBlack, fgBlack
			case '▀':
				upperBlack, lowerBlack = fgBlack, backgroundBlack
			case '▄':
				upperBlack, lowerBlack = backgroundBlack, fgBlack
			default:
				t.Fatalf("line %d: unexpected character %q", lineIndex, runes[index])
			}
			upperRow = append(upperRow, upperBlack)
			lowerRow = append(lowerRow, lowerBlack)
			index++
		}
		if !reset || fgBlack || bgWhite {
			t.Fatalf("line %d: line does not end with a reset", lineIndex)
		}
		if len(upperRow) == 0 {
			t.Fatalf("line %d has no cells", lineIndex)
		}
		if width < 0 {
			width = len(upperRow)
		} else if len(upperRow) != width {
			t.Fatalf("line %d has %d cells, want %d", lineIndex, len(upperRow), width)
		}
		grid = append(grid, upperRow, lowerRow)
	}
	return grid
}

// TestMobileQRCodeMatchesLibraryMatrix checks that the drawn characters are
// the black and white modules of qr.Encode with error correction M and a
// four-module quiet zone (3.1).
func TestMobileQRCodeMatchesLibraryMatrix(t *testing.T) {
	texts := map[string]string{
		"pair link": "unreal-agent-mobile://pair?url=https%3A%2F%2Fexample.tailnet.ts.net&code=7KQ2-M9XD",
		"short":     "hello",
	}
	for name, text := range texts {
		t.Run(name, func(t *testing.T) {
			output, err := mobileQRCode(text)
			if err != nil {
				t.Fatalf("mobileQRCode(%q): %v", text, err)
			}
			grid := mobileQRTestDecodeANSI(t, output)
			code, err := qr.Encode(text, qr.M)
			if err != nil {
				t.Fatalf("qr.Encode(%q, qr.M): %v", text, err)
			}
			const quietZone = 4
			wantWidth := code.Size + 2*quietZone
			wantRows := wantWidth
			if wantRows%2 != 0 {
				wantRows++
			}
			if len(grid[0]) != wantWidth {
				t.Fatalf("drawn width = %d, want %d", len(grid[0]), wantWidth)
			}
			if len(grid) != wantRows {
				t.Fatalf("drawn module rows = %d, want %d", len(grid), wantRows)
			}
			blackCount := 0
			for y := range grid {
				if len(grid[y]) != wantWidth {
					t.Fatalf("row %d width = %d, want %d", y, len(grid[y]), wantWidth)
				}
				for x := range grid[y] {
					want := false
					qx, qy := x-quietZone, y-quietZone
					if qx >= 0 && qx < code.Size && qy >= 0 && qy < code.Size {
						want = code.Black(qx, qy)
					}
					if grid[y][x] != want {
						t.Fatalf("module (%d,%d) = %v, want %v", x, y, grid[y][x], want)
					}
					if want {
						blackCount++
					}
				}
			}
			if blackCount == 0 {
				t.Fatal("drawn QR code has no black modules")
			}
		})
	}
}

// TestMobileQRCodeError checks that an unencodable text is an error (3.1).
func TestMobileQRCodeError(t *testing.T) {
	output, err := mobileQRCode(strings.Repeat("x", 10000))
	if err == nil {
		t.Fatal("mobileQRCode accepted a text too long for a QR code, want an error")
	}
	if output != "" {
		t.Fatalf("mobileQRCode returned %q with an error, want empty output", output)
	}
}

// TestMobileResolvePairBaseURLFlag checks that --url is used as is and only
// accepts absolute http and https URLs (3.2).
func TestMobileResolvePairBaseURLFlag(t *testing.T) {
	auth := mobileAuthFor(t.TempDir())
	mobileQRTestNoTailscale(t)
	accepted := []string{
		"http://example.tailnet.ts.net",
		"https://example.tailnet.ts.net",
		"https://example.tailnet.ts.net:8443/base?x=1&y=two",
		"http://127.0.0.1:8787/",
	}
	for _, flagURL := range accepted {
		t.Run("accept "+flagURL, func(t *testing.T) {
			baseURL, found, err := mobileResolvePairBaseURL(flagURL, auth)
			if err != nil || !found || baseURL != flagURL {
				t.Fatalf("mobileResolvePairBaseURL(%q) = (%q, %v, %v), want (%q, true, nil)", flagURL, baseURL, found, err, flagURL)
			}
		})
	}
	rejected := []string{
		"example.tailnet.ts.net",
		"/local",
		"//example.tailnet.ts.net",
		"ftp://example.tailnet.ts.net",
		"ws://example.tailnet.ts.net",
		"https://",
		"http:///path",
		"http:example.tailnet.ts.net",
		"mailto:user@example.tailnet.ts.net",
		"://",
	}
	for _, flagURL := range rejected {
		t.Run("reject "+flagURL, func(t *testing.T) {
			baseURL, found, err := mobileResolvePairBaseURL(flagURL, auth)
			if err == nil {
				t.Fatalf("mobileResolvePairBaseURL(%q) = (%q, %v, nil), want an error", flagURL, baseURL, found)
			}
			if found || baseURL != "" {
				t.Fatalf("mobileResolvePairBaseURL(%q) = (%q, %v, %v), want empty and false with an error", flagURL, baseURL, found, err)
			}
		})
	}

	home := t.TempDir()
	withListen := mobileAuthFor(home)
	if err := withListen.mobileWriteListen(8787, "https://saved.tailnet.ts.net"); err != nil {
		t.Fatalf("mobileWriteListen: %v", err)
	}
	const flagURL = "http://flag.example"
	baseURL, found, err := mobileResolvePairBaseURL(flagURL, withListen)
	if err != nil || !found || baseURL != flagURL {
		t.Fatalf("mobileResolvePairBaseURL(%q) = (%q, %v, %v), want --url before listen.json", flagURL, baseURL, found, err)
	}
}

// TestMobileResolvePairBaseURLListenURL checks that the URL saved by
// --tailscale is used before looking at tailscale serve status (3.2, 3.3).
func TestMobileResolvePairBaseURLListenURL(t *testing.T) {
	auth := mobileAuthFor(t.TempDir())
	mobileQRTestNoTailscale(t)
	const saved = "https://mac.tailnet.ts.net"
	if err := auth.mobileWriteListen(9443, saved); err != nil {
		t.Fatalf("mobileWriteListen: %v", err)
	}
	baseURL, found, err := mobileResolvePairBaseURL("", auth)
	if err != nil || !found || baseURL != saved {
		t.Fatalf("mobileResolvePairBaseURL = (%q, %v, %v), want (%q, true, nil)", baseURL, found, err, saved)
	}
}

// mobileQRTestServeJSON returns a tailscale serve status JSON with one Web
// entry.
func mobileQRTestServeJSON(key, proxy string) string {
	return `{"Web":{"` + key + `":{"Handlers":{"/":{"Proxy":"` + proxy + `"}}}}}`
}

// TestMobileResolvePairBaseURLTailscaleServe checks the tailscale serve
// status reading of 3.2.
func TestMobileResolvePairBaseURLTailscaleServe(t *testing.T) {
	const host = "mac.tailnet.ts.net"
	cases := []struct {
		name       string
		listenPort int
		haveListen bool
		status     string
		want       string
		wantFound  bool
	}{
		{
			name:      "default port 8787",
			status:    mobileQRTestServeJSON(host+":8787", "http://127.0.0.1:8787"),
			want:      "https://" + host + ":8787",
			wantFound: true,
		},
		{
			name:       "saved listen port",
			listenPort: 9123,
			haveListen: true,
			status:     mobileQRTestServeJSON(host+":9123", "http://127.0.0.1:9123"),
			want:       "https://" + host + ":9123",
			wantFound:  true,
		},
		{
			name:       "saved listen port ignores other port",
			listenPort: 9123,
			haveListen: true,
			status:     mobileQRTestServeJSON(host+":8787", "http://127.0.0.1:8787"),
			wantFound:  false,
		},
		{
			name:      "localhost with trailing slash",
			status:    mobileQRTestServeJSON(host+":8787", "http://localhost:8787/"),
			want:      "https://" + host + ":8787",
			wantFound: true,
		},
		{
			name:      "127.0.0.1 with trailing slash",
			status:    mobileQRTestServeJSON(host+":8787", "http://127.0.0.1:8787/"),
			want:      "https://" + host + ":8787",
			wantFound: true,
		},
		{
			name:       "port 443 URL omits the port",
			listenPort: 8787,
			haveListen: true,
			status:     mobileQRTestServeJSON(host+":443", "http://127.0.0.1:8787/"),
			want:       "https://" + host,
			wantFound:  true,
		},
		{
			name:       "443 URL with localhost proxy",
			listenPort: 8787,
			haveListen: true,
			status:     mobileQRTestServeJSON(host+":443", "http://localhost:8787"),
			want:       "https://" + host,
			wantFound:  true,
		},
		{
			name: "several matches use dictionary order",
			status: `{"Web":{` +
				`"b.tailnet.ts.net:8787":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8787"}}},` +
				`"a.tailnet.ts.net:8787":{"Handlers":{"/":{"Proxy":"http://localhost:8787"}}},` +
				`"0.tailnet.ts.net:8787":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:9999"}}}}}`,
			want:      "https://a.tailnet.ts.net:8787",
			wantFound: true,
		},
		{
			name:      "Proxy port differs",
			status:    mobileQRTestServeJSON(host+":8787", "http://127.0.0.1:9999"),
			wantFound: false,
		},
		{
			name:      "Web key port is external and may differ from bridge port",
			status:    mobileQRTestServeJSON(host+":9999", "http://127.0.0.1:8787"),
			want:      "https://" + host + ":9999",
			wantFound: true,
		},
		{
			name:      "other handler only",
			status:    `{"Web":{"` + host + `:8787":{"Handlers":{"/other":{"Proxy":"http://127.0.0.1:8787"}}}}}`,
			wantFound: false,
		},
		{
			name:      "root handler without proxy",
			status:    `{"Web":{"` + host + `:8787":{"Handlers":{"/":{"Path":"/tmp"}}}}}`,
			wantFound: false,
		},
		{
			name: "wrong proxy hosts and shapes",
			status: `{"Web":{` +
				`"a.tailnet.ts.net:8787":{"Handlers":{"/":{"Proxy":"http://10.0.0.1:8787"}}},` +
				`"b.tailnet.ts.net:8787":{"Handlers":{"/":{"Proxy":"https://127.0.0.1:8787"}}},` +
				`"c.tailnet.ts.net:8787":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8787/path"}}},` +
				`"d.tailnet.ts.net:8787":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8787//"}}},` +
				`"e.tailnet.ts.net:8787":{"Handlers":{"/":{"Proxy":"http://[::1]:8787"}}}}}`,
			wantFound: false,
		},
		{
			name:      "real status with extra fields",
			status:    `{"TCP":{"8787":{"HTTPS":true}},"Web":{"` + host + `:8787":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8787"}}}},"AllowFunnel":{"` + host + `:8787":true}}`,
			want:      "https://" + host + ":8787",
			wantFound: true,
		},
		{
			name:      "no web entries",
			status:    `{}`,
			wantFound: false,
		},
		{
			name:      "invalid JSON",
			status:    `not json`,
			wantFound: false,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			auth := mobileAuthFor(t.TempDir())
			if test.haveListen {
				if err := auth.mobileWriteListen(test.listenPort, ""); err != nil {
					t.Fatalf("mobileWriteListen: %v", err)
				}
			}
			looked := ""
			mobileQRTestTailscaleHooks(t,
				func(file string) (string, error) {
					looked = file
					return "/fake/tailscale", nil
				},
				func(path string) bool {
					t.Fatalf("unexpected Mac path check for %q after PATH lookup succeeded", path)
					return false
				},
				func(executable string) ([]byte, error) {
					if executable != "/fake/tailscale" {
						t.Errorf("tailscale executable = %q, want the one from PATH", executable)
					}
					return []byte(test.status), nil
				})
			baseURL, found, err := mobileResolvePairBaseURL("", auth)
			if err != nil {
				t.Fatalf("mobileResolvePairBaseURL: %v", err)
			}
			if looked != "tailscale" {
				t.Errorf("looked up %q, want tailscale", looked)
			}
			if found != test.wantFound || baseURL != test.want {
				t.Fatalf("mobileResolvePairBaseURL = (%q, %v, nil), want (%q, %v, nil)", baseURL, found, test.want, test.wantFound)
			}
		})
	}
}

// TestMobileResolvePairBaseURLTailscaleLookup checks the PATH lookup, the
// macOS fallback and the failures of tailscale (3.2).
func TestMobileResolvePairBaseURLTailscaleLookup(t *testing.T) {
	const host = "mac.tailnet.ts.net"
	statusJSON := mobileQRTestServeJSON(host+":8787", "http://127.0.0.1:8787")

	t.Run("PATH executable is used", func(t *testing.T) {
		auth := mobileAuthFor(t.TempDir())
		var executableSeen string
		mobileQRTestTailscaleHooks(t,
			func(file string) (string, error) {
				if file != "tailscale" {
					t.Errorf("LookPath(%q), want tailscale", file)
				}
				return "/opt/tailscale", nil
			},
			func(path string) bool {
				t.Fatalf("unexpected macOS path check %q after PATH lookup succeeded", path)
				return false
			},
			func(executable string) ([]byte, error) {
				executableSeen = executable
				return []byte(statusJSON), nil
			})
		baseURL, found, err := mobileResolvePairBaseURL("", auth)
		if err != nil || !found || baseURL != "https://"+host+":8787" {
			t.Fatalf("mobileResolvePairBaseURL = (%q, %v, %v), want the PATH tailscale URL", baseURL, found, err)
		}
		if executableSeen != "/opt/tailscale" {
			t.Errorf("tailscale executable = %q, want /opt/tailscale", executableSeen)
		}
	})

	t.Run("macOS fallback is used", func(t *testing.T) {
		auth := mobileAuthFor(t.TempDir())
		var existsPath, executableSeen string
		mobileQRTestTailscaleHooks(t,
			func(file string) (string, error) {
				if file != "tailscale" {
					t.Errorf("LookPath(%q), want tailscale", file)
				}
				return "", errors.New("not found on PATH")
			},
			func(path string) bool {
				existsPath = path
				return true
			},
			func(executable string) ([]byte, error) {
				executableSeen = executable
				return []byte(statusJSON), nil
			})
		baseURL, found, err := mobileResolvePairBaseURL("", auth)
		if err != nil || !found || baseURL != "https://"+host+":8787" {
			t.Fatalf("mobileResolvePairBaseURL = (%q, %v, %v), want the macOS fallback URL", baseURL, found, err)
		}
		if existsPath != mobileTailscaleMacExecutable {
			t.Errorf("path exists check = %q, want %q", existsPath, mobileTailscaleMacExecutable)
		}
		if executableSeen != mobileTailscaleMacExecutable {
			t.Errorf("tailscale executable = %q, want %q", executableSeen, mobileTailscaleMacExecutable)
		}
	})

	t.Run("tailscale not found", func(t *testing.T) {
		auth := mobileAuthFor(t.TempDir())
		mobileQRTestTailscaleHooks(t,
			func(file string) (string, error) { return "", errors.New("not found on PATH") },
			func(path string) bool {
				if path != mobileTailscaleMacExecutable {
					t.Errorf("path exists check = %q, want %q", path, mobileTailscaleMacExecutable)
				}
				return false
			},
			func(executable string) ([]byte, error) {
				t.Fatalf("tailscale ran %q even though it was not found", executable)
				return nil, errors.New("unexpected")
			})
		baseURL, found, err := mobileResolvePairBaseURL("", auth)
		if err != nil || found || baseURL != "" {
			t.Fatalf("mobileResolvePairBaseURL = (%q, %v, %v), want no target and no error", baseURL, found, err)
		}
	})

	t.Run("status failure", func(t *testing.T) {
		auth := mobileAuthFor(t.TempDir())
		mobileQRTestTailscaleHooks(t,
			func(file string) (string, error) { return "/opt/tailscale", nil },
			func(path string) bool {
				t.Fatalf("unexpected macOS path check %q", path)
				return false
			},
			func(executable string) ([]byte, error) {
				return nil, errors.New("tailscale serve status failed")
			})
		baseURL, found, err := mobileResolvePairBaseURL("", auth)
		if err != nil || found || baseURL != "" {
			t.Fatalf("mobileResolvePairBaseURL = (%q, %v, %v), want no target and no error", baseURL, found, err)
		}
	})

	t.Run("no matching target", func(t *testing.T) {
		auth := mobileAuthFor(t.TempDir())
		mobileQRTestTailscaleHooks(t,
			func(file string) (string, error) { return "/opt/tailscale", nil },
			func(path string) bool {
				t.Fatalf("unexpected macOS path check %q", path)
				return false
			},
			func(executable string) ([]byte, error) {
				return []byte(`{"Web":{}}`), nil
			})
		baseURL, found, err := mobileResolvePairBaseURL("", auth)
		if err != nil || found || baseURL != "" {
			t.Fatalf("mobileResolvePairBaseURL = (%q, %v, %v), want no target and no error", baseURL, found, err)
		}
	})
}

// TestMobileResolvePairBaseURLListenErrorFallsBack checks that an unreadable
// listen.json is treated like a missing one, using the default port 8787
// (3.2, 3.3).
func TestMobileResolvePairBaseURLListenErrorFallsBack(t *testing.T) {
	const host = "mac.tailnet.ts.net"
	for _, test := range []struct {
		name      string
		status    string
		want      string
		wantFound bool
	}{
		{
			name:      "serve status matches default port",
			status:    mobileQRTestServeJSON(host+":8787", "http://127.0.0.1:8787"),
			want:      "https://" + host + ":8787",
			wantFound: true,
		},
		{
			name:      "serve status has no match",
			status:    `{"Web":{}}`,
			wantFound: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			auth := mobileAuthFor(home)
			directory := mobileQRTestStateDirectory(home)
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatalf("create state directory: %v", err)
			}
			if err := os.WriteFile(filepath.Join(directory, "listen.json"), []byte("{"), 0600); err != nil {
				t.Fatalf("write invalid listen.json: %v", err)
			}
			if _, _, err := auth.mobileReadListen(); err == nil {
				t.Fatal("mobileReadListen accepted invalid JSON, want an error")
			}
			mobileQRTestTailscaleHooks(t,
				func(file string) (string, error) { return "/opt/tailscale", nil },
				func(path string) bool {
					t.Fatalf("unexpected macOS path check %q", path)
					return false
				},
				func(executable string) ([]byte, error) {
					return []byte(test.status), nil
				})
			baseURL, found, err := mobileResolvePairBaseURL("", auth)
			if err != nil {
				t.Fatalf("mobileResolvePairBaseURL returned error %v, want listen error ignored", err)
			}
			if found != test.wantFound || baseURL != test.want {
				t.Fatalf("mobileResolvePairBaseURL = (%q, %v, nil), want (%q, %v, nil)", baseURL, found, test.want, test.wantFound)
			}
		})
	}
}
