//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"rsc.io/qr"
)

// mobileListenRecord is the content of listen.json, the connection way the
// bridge last listened on (3.3).
type mobileListenRecord struct {
	Port int    `json:"port"`
	URL  string `json:"url,omitempty"`
}

// mobileWriteListen replaces listen.json in the state directory with the
// connection way of this run (3.3). The directory is 0700 and the file is
// 0600, written through a temporary file and rename like the other state
// files.
func (auth mobileAuth) mobileWriteListen(port int, baseURL string) error {
	directory := mobileStateDirectory(auth.home)
	if err := mobileMakePrivateDirectory(directory); err != nil {
		return fmt.Errorf("mobile cannot prepare state directory %s: %w", directory, err)
	}
	record := mobileListenRecord{Port: port, URL: baseURL}
	if err := mobileWriteStateFile(filepath.Join(directory, "listen.json"), record); err != nil {
		return err
	}
	return nil
}

// mobileReadListen reads listen.json (3.3). A missing state directory or file
// is no record and no error.
func (auth mobileAuth) mobileReadListen() (mobileListenRecord, bool, error) {
	directory := mobileStateDirectory(auth.home)
	if err := mobileCheckPrivateDirectory(directory); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return mobileListenRecord{}, false, nil
		}
		return mobileListenRecord{}, false, fmt.Errorf("mobile cannot check state directory %s: %w", directory, err)
	}
	data, found, err := mobileReadStateFile(filepath.Join(directory, "listen.json"))
	if err != nil {
		return mobileListenRecord{}, false, err
	}
	if !found {
		return mobileListenRecord{}, false, nil
	}
	var record mobileListenRecord
	if err = json.Unmarshal(data, &record); err != nil {
		return mobileListenRecord{}, false, fmt.Errorf("mobile state file listen.json is not valid JSON: %w", err)
	}
	return record, true, nil
}

// mobileQRPairLink returns the URL encoded in the pairing QR code (2章): the
// connection URL and the display form of the pairing code, percent-encoded,
// with no other items.
func mobileQRPairLink(baseURL, displayCode string) string {
	return "unreal-agent-mobile://pair?url=" + url.QueryEscape(baseURL) +
		"&code=" + url.QueryEscape(displayCode)
}

// mobileQRQuietZone is the number of white modules around the QR code (3.1).
const mobileQRQuietZone = 4

// mobileQRCode draws text as a QR code with error correction level M for a
// terminal (3.1). Two rows of modules share one line of half-block characters.
// The white background and black foreground are set explicitly so that the
// code stays black on white on a dark terminal, and reset at the end of each
// line.
func mobileQRCode(text string) (string, error) {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		return "", err
	}
	size := code.Size
	width := size + 2*mobileQRQuietZone
	height := width
	if height%2 != 0 {
		// Every QR code has an odd number of modules, so one white row keeps
		// the two-rows-per-line drawing square without eating the quiet zone.
		height++
	}
	black := func(x, y int) bool {
		qx := x - mobileQRQuietZone
		qy := y - mobileQRQuietZone
		if qx < 0 || qx >= size || qy < 0 || qy >= size {
			return false
		}
		return code.Black(qx, qy)
	}
	var out strings.Builder
	for y := 0; y < height; y += 2 {
		out.WriteString("\x1b[47m\x1b[30m")
		for x := 0; x < width; x++ {
			upper := black(x, y)
			lower := black(x, y+1)
			switch {
			case upper && lower:
				out.WriteRune('█')
			case upper:
				out.WriteRune('▀')
			case lower:
				out.WriteRune('▄')
			default:
				out.WriteRune(' ')
			}
		}
		out.WriteString("\x1b[0m\n")
	}
	return out.String(), nil
}

// mobileTailscaleMacExecutable is where the macOS Tailscale app installs its
// CLI when it is not on PATH (3.2).
const mobileTailscaleMacExecutable = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// The tailscale lookups of mobileResolvePairBaseURL (3.2) are package
// variables so that tests never run the real tailscale.
var mobileTailscaleLookPath = exec.LookPath
var mobileTailscalePathExists = func(path string) bool { _, err := os.Stat(path); return err == nil }
var mobileTailscaleServeStatus = func(executable string) ([]byte, error) {
	return exec.Command(executable, "serve", "status", "--json").Output()
}

// mobileTailscaleServeConfig is the part of `tailscale serve status --json`
// that names the https connection target (3.2).
type mobileTailscaleServeConfig struct {
	Web map[string]struct {
		Handlers map[string]struct {
			Proxy string `json:"Proxy"`
		} `json:"Handlers"`
	} `json:"Web"`
}

// mobileTailscaleServeBaseURL reads the https connection target that proxies
// to the loopback port from the JSON of `tailscale serve status --json` (3.2).
// Only the "/" handler is used. The Proxy must point at 127.0.0.1 or localhost
// on the bridge's port (a trailing slash is allowed); the Web key's port is
// the external https port and may differ from the bridge's port. When several
// entries match, the first Web key in dictionary order is used.
func mobileTailscaleServeBaseURL(data []byte, port int) (string, bool) {
	var config mobileTailscaleServeConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return "", false
	}
	portText := strconv.Itoa(port)
	proxies := map[string]bool{
		"http://127.0.0.1:" + portText: true,
		"http://localhost:" + portText: true,
	}
	keys := make([]string, 0, len(config.Web))
	for key, server := range config.Web {
		host, externalPortText, err := net.SplitHostPort(key)
		if err != nil || host == "" {
			continue
		}
		if _, err := strconv.Atoi(externalPortText); err != nil {
			continue
		}
		handler, ok := server.Handlers["/"]
		if !ok {
			continue
		}
		if !proxies[strings.TrimSuffix(handler.Proxy, "/")] {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return "", false
	}
	sort.Strings(keys)
	host, externalPortText, err := net.SplitHostPort(keys[0])
	if err != nil {
		return "", false
	}
	if externalPortText == "443" {
		return "https://" + host, true
	}
	return "https://" + net.JoinHostPort(host, externalPortText), true
}

// mobileResolvePairBaseURL decides the connection target to put in the QR
// code (3.2): --url, the https URL the bridge kept from --tailscale, or the
// target that `tailscale serve status --json` proxies to the bridge's port.
// A missing or unreadable listen record falls back to the default port 8787.
func mobileResolvePairBaseURL(flagURL string, auth mobileAuth) (baseURL string, found bool, err error) {
	if flagURL != "" {
		parsed, parseErr := url.Parse(flagURL)
		if parseErr != nil || parsed.Host == "" ||
			(!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
			return "", false, fmt.Errorf("--url must be an absolute http or https URL: %q", flagURL)
		}
		return flagURL, true, nil
	}
	port := 8787
	record, haveRecord, readErr := auth.mobileReadListen()
	if readErr == nil && haveRecord {
		if record.URL != "" {
			return record.URL, true, nil
		}
		if record.Port > 0 {
			port = record.Port
		}
	}
	executable, err := mobileTailscaleLookPath("tailscale")
	if err != nil {
		if !mobileTailscalePathExists(mobileTailscaleMacExecutable) {
			return "", false, nil
		}
		executable = mobileTailscaleMacExecutable
	}
	status, err := mobileTailscaleServeStatus(executable)
	if err != nil {
		return "", false, nil
	}
	if baseURL, ok := mobileTailscaleServeBaseURL(status, port); ok {
		return baseURL, true, nil
	}
	return "", false, nil
}
