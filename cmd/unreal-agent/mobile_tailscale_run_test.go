//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests of this file replace newMobileTailnet (3.7), so none of them joins
// a real tailnet.
//
// T1: --tailscale is off by default, and the bridge stays on loopback (3.1).
// T4: the loopback listen and the tailnet listen share the guard and the routes
// (3.3).
// T5: the tailnet listen is announced as listening on https://... (3.1, 3.7).
// T6: a failing newMobileTailnet or Listen stops the whole bridge with the
// "tailscale: " text (3.4).
// T7: a canceled context closes both listens and then the tailnet, and the
// login wait stops without an error (3.4, 3.7).
// T8: mobile pair names the https URL of a --tailscale bridge (3.6).

// mobileTestRunTailnet is the tailnet that replaces newMobileTailnet in these
// tests (3.7). It never joins a real tailnet: Listen hands out a loopback
// listener, a failure, or the login wait, as the test asks.
type mobileTestRunTailnet struct {
	listener  net.Listener
	url       string
	listenErr error
	waitLogin bool

	entered chan struct{}
	closed  chan struct{}

	mu       sync.Mutex
	isClosed bool
}

// mobileTestRunTailnetNew returns a tailnet whose Listen hands out a loopback
// listener and the complete https URL of name (3.7).
func mobileTestRunTailnetNew(t *testing.T, name string) *mobileTestRunTailnet {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tailnet listener: %v", err)
	}
	return &mobileTestRunTailnet{
		listener: listener,
		url:      "https://" + name + ".example.ts.net",
		entered:  make(chan struct{}),
		closed:   make(chan struct{}),
	}
}

// mobileTestRunTailnetFailing returns a tailnet whose Listen fails with err
// (3.4).
func mobileTestRunTailnetFailing(err error) *mobileTestRunTailnet {
	return &mobileTestRunTailnet{listenErr: err, entered: make(chan struct{}), closed: make(chan struct{})}
}

// mobileTestRunTailnetWaiting returns a tailnet whose Listen waits for ctx, as
// the login wait of 3.7 does.
func mobileTestRunTailnetWaiting() *mobileTestRunTailnet {
	return &mobileTestRunTailnet{waitLogin: true, entered: make(chan struct{}), closed: make(chan struct{})}
}

// Listen signals its call and then waits for ctx, fails, or hands out the
// listener (3.7).
func (m *mobileTestRunTailnet) Listen(ctx context.Context) (net.Listener, string, error) {
	close(m.entered)
	if m.waitLogin {
		<-ctx.Done()
		return nil, "", ctx.Err()
	}
	if m.listenErr != nil {
		return nil, "", m.listenErr
	}
	return m.listener, m.url, nil
}

// Close records the call and closes the listener, as tsnet.Server.Close does
// (3.4).
func (m *mobileTestRunTailnet) Close() error {
	m.mu.Lock()
	already := m.isClosed
	m.isClosed = true
	m.mu.Unlock()
	if already {
		return nil
	}
	if m.listener != nil {
		_ = m.listener.Close()
	}
	close(m.closed)
	return nil
}

// mobileTestRunBase is the http address of the loopback listener of the fake
// tailnet. The fake ends no TLS; the tests check the guard and the routes over
// plain http (3.3).
func (m *mobileTestRunTailnet) mobileTestRunBase(t *testing.T) string {
	t.Helper()
	if m.listener == nil {
		t.Fatal("the fake tailnet has no listener")
	}
	return "http://" + m.listener.Addr().String()
}

// mobileTestRunReplaceTailnet puts replace in place of newMobileTailnet and
// restores the previous function after the test (3.7).
func mobileTestRunReplaceTailnet(t *testing.T, replace func(home, name string, output io.Writer) (mobileTailnet, error)) {
	t.Helper()
	previous := newMobileTailnet
	newMobileTailnet = replace
	t.Cleanup(func() { newMobileTailnet = previous })
}

// mobileTestRunBridge is a runMobile of this file that keeps its output, so
// that a test reads both listening lines (3.3).
type mobileTestRunBridge struct {
	output *mobileTestOutput
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// mobileTestRunStart starts runMobile in the background and stops it with the
// test (3.4).
func mobileTestRunStart(t *testing.T, args ...string) *mobileTestRunBridge {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	bridge := &mobileTestRunBridge{output: newMobileTestOutput(), cancel: cancel, done: make(chan struct{})}
	go func() {
		bridge.err = runMobile(ctx, args, bridge.output)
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
	return bridge
}

// mobileTestRunLine waits for the complete output line that starts with prefix.
func (b *mobileTestRunBridge) mobileTestRunLine(t *testing.T, prefix string) string {
	t.Helper()
	line, err := b.output.mobileTestLine(prefix)
	if err != nil {
		t.Fatal(err)
	}
	return line
}

// mobileTestRunLoopback waits for the loopback line and returns its URL (3.1).
func (b *mobileTestRunBridge) mobileTestRunLoopback(t *testing.T) string {
	t.Helper()
	return strings.TrimPrefix(b.mobileTestRunLine(t, "listening on http://"), "listening on ")
}

// mobileTestRunWait waits for runMobile to return (3.4).
func (b *mobileTestRunBridge) mobileTestRunWait(t *testing.T) error {
	t.Helper()
	select {
	case <-b.done:
		return b.err
	case <-time.After(30 * time.Second):
		t.Fatal("runMobile did not return")
		return nil
	}
}

// mobileTestRunStop cancels the bridge and returns what runMobile returned
// (3.4).
func (b *mobileTestRunBridge) mobileTestRunStop(t *testing.T) error {
	t.Helper()
	b.cancel()
	return b.mobileTestRunWait(t)
}

// mobileTestRunGet performs a GET and sets the token header only when token is
// not empty, so that a test sends no Authorization header at all (3.3).
func mobileTestRunGet(t *testing.T, baseURL, path, token string) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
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

// mobileTestRunClosed fails when address still takes a connection.
func mobileTestRunClosed(t *testing.T, where, address string) {
	t.Helper()
	connection, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		return
	}
	_ = connection.Close()
	t.Errorf("%s still accepts a connection after the stop", where)
}

// T1: without --tailscale the bridge builds no tailnet and serves as before
// (3.1).
func TestMobileTailscaleT1LeavesTheBridgeOnLoopback(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("HOME", home)
	token, _ := mobileTestDevice(t, home)
	mobileTestRunReplaceTailnet(t, func(home, name string, output io.Writer) (mobileTailnet, error) {
		t.Errorf("newMobileTailnet was called with name %q, want no call without --tailscale", name)
		return nil, errors.New("the tailnet must not be built without --tailscale")
	})

	bridge := mobileTestStartBridge(t, "--port", "0")
	response, _ := mobileTestGet(t, bridge.baseURL, "/sessions", token)
	if response.StatusCode != http.StatusOK {
		t.Errorf("GET /sessions status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if err := bridge.mobileTestStop(t); err != nil {
		t.Errorf("runMobile returned %v, want nil", err)
	}
}

// T5: the tailnet listen is announced with the complete https URL, and the name
// reaches newMobileTailnet unchanged (3.1, 3.7).
func TestMobileTailscaleT5AnnouncesTheTailnetURL(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("HOME", home)
	tailnet := mobileTestRunTailnetNew(t, "phone")
	mobileTestRunReplaceTailnet(t, func(gotHome, name string, output io.Writer) (mobileTailnet, error) {
		if gotHome != home {
			t.Errorf("newMobileTailnet home = %q, want %q", gotHome, home)
		}
		if name != "phone" {
			t.Errorf("newMobileTailnet name = %q, want %q", name, "phone")
		}
		return tailnet, nil
	})

	bridge := mobileTestRunStart(t, "--port", "0", "--tailscale", "phone")
	bridge.mobileTestRunLoopback(t)
	want := "listening on " + tailnet.url
	if line := bridge.mobileTestRunLine(t, want); line != want {
		t.Errorf("tailnet line = %q, want %q", line, want)
	}
	if err := bridge.mobileTestRunStop(t); err != nil {
		t.Errorf("runMobile returned %v, want nil", err)
	}
}

// T4: the loopback listen and the tailnet listen answer with the same guard and
// the same routes (3.3).
func TestMobileTailscaleT4ServesBothListens(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("HOME", home)
	token, _ := mobileTestDevice(t, home)
	tailnet := mobileTestRunTailnetNew(t, "phone")
	mobileTestRunReplaceTailnet(t, func(home, name string, output io.Writer) (mobileTailnet, error) {
		return tailnet, nil
	})

	bridge := mobileTestRunStart(t, "--port", "0", "--tailscale", "phone")
	loopback := bridge.mobileTestRunLoopback(t)
	bridge.mobileTestRunLine(t, "listening on "+tailnet.url)
	for _, probe := range []struct{ name, baseURL string }{
		{name: "loopback", baseURL: loopback},
		{name: "tailnet", baseURL: tailnet.mobileTestRunBase(t)},
	} {
		t.Run(probe.name, func(t *testing.T) {
			response, body := mobileTestRunGet(t, probe.baseURL, "/sessions", "")
			if response.StatusCode != http.StatusUnauthorized {
				t.Errorf("GET /sessions without a token status = %d, want %d", response.StatusCode, http.StatusUnauthorized)
			}
			if errorBody := mobileTestErrorBody(t, body); errorBody["error"] != "unauthorized" {
				t.Errorf("GET /sessions without a token error = %q, want %q", errorBody["error"], "unauthorized")
			}
			response, _ = mobileTestGet(t, probe.baseURL, "/sessions", token)
			if response.StatusCode != http.StatusOK {
				t.Errorf("GET /sessions status = %d, want %d", response.StatusCode, http.StatusOK)
			}
		})
	}
	if err := bridge.mobileTestRunStop(t); err != nil {
		t.Errorf("runMobile returned %v, want nil", err)
	}
}

// T6: a failing newMobileTailnet or Listen stops the whole bridge with the
// "tailscale: " text, the loopback listen included (3.4).
func TestMobileTailscaleT6FailsTheWholeBridge(t *testing.T) {
	tsnetError := errors.New("tsnet: MagicDNS or HTTPS is not available")
	probes := []struct {
		name    string
		replace func(home, name string, output io.Writer) (mobileTailnet, error)
	}{
		{
			name: "building the tailnet",
			replace: func(home, name string, output io.Writer) (mobileTailnet, error) {
				return nil, tsnetError
			},
		},
		{
			name: "Listen",
			replace: func(home, name string, output io.Writer) (mobileTailnet, error) {
				return mobileTestRunTailnetFailing(tsnetError), nil
			},
		},
	}
	for _, probe := range probes {
		t.Run(probe.name, func(t *testing.T) {
			home := mobileTestHome(t)
			t.Setenv("HOME", home)
			mobileTestRunReplaceTailnet(t, probe.replace)

			bridge := mobileTestRunStart(t, "--port", "0", "--tailscale", "phone")
			loopback := bridge.mobileTestRunLoopback(t)
			err := bridge.mobileTestRunWait(t)
			if err == nil {
				t.Fatal("runMobile = nil, want the tailnet error")
			}
			if want := "tailscale: " + tsnetError.Error(); err.Error() != want {
				t.Errorf("runMobile = %q, want %q", err, want)
			}
			mobileTestRunClosed(t, "the loopback listen", strings.TrimPrefix(loopback, "http://"))
		})
	}
}

// T7: a canceled context closes both listens and then the tailnet, and a login
// wait stops without an error (3.4, 3.7).
func TestMobileTailscaleT7StopsBothListensAndTheTailnet(t *testing.T) {
	t.Run("both listens", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("HOME", home)
		tailnet := mobileTestRunTailnetNew(t, "phone")
		mobileTestRunReplaceTailnet(t, func(home, name string, output io.Writer) (mobileTailnet, error) {
			return tailnet, nil
		})

		bridge := mobileTestRunStart(t, "--port", "0", "--tailscale", "phone")
		loopback := bridge.mobileTestRunLoopback(t)
		bridge.mobileTestRunLine(t, "listening on "+tailnet.url)
		tailBase := tailnet.mobileTestRunBase(t)
		if err := bridge.mobileTestRunStop(t); err != nil {
			t.Fatalf("runMobile = %v, want nil", err)
		}
		select {
		case <-tailnet.closed:
		case <-time.After(30 * time.Second):
			t.Error("Close of the tailnet was not called")
		}
		mobileTestRunClosed(t, "the loopback listen", strings.TrimPrefix(loopback, "http://"))
		mobileTestRunClosed(t, "the tailnet listen", strings.TrimPrefix(tailBase, "http://"))
	})
	t.Run("while the login is pending", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("HOME", home)
		token, _ := mobileTestDevice(t, home)
		tailnet := mobileTestRunTailnetWaiting()
		mobileTestRunReplaceTailnet(t, func(home, name string, output io.Writer) (mobileTailnet, error) {
			return tailnet, nil
		})

		bridge := mobileTestRunStart(t, "--port", "0", "--tailscale", "phone")
		loopback := bridge.mobileTestRunLoopback(t)
		select {
		case <-tailnet.entered:
		case <-time.After(30 * time.Second):
			t.Fatal("Listen was not called")
		}
		// Contract 4: the loopback listen works while Listen waits.
		if response, _ := mobileTestGet(t, loopback, "/sessions", token); response.StatusCode != http.StatusOK {
			t.Errorf("GET /sessions on loopback during the login wait status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		if err := bridge.mobileTestRunStop(t); err != nil {
			t.Fatalf("runMobile = %v, want nil", err)
		}
		select {
		case <-tailnet.closed:
		case <-time.After(30 * time.Second):
			t.Error("Close of the tailnet was not called")
		}
		mobileTestRunClosed(t, "the loopback listen", strings.TrimPrefix(loopback, "http://"))
	})
}

// T8: mobile pair names the https URL that a --tailscale bridge prints (3.6).
// The T13 check of the code and the token stays in TestMobileTokenT13.
func TestMobileTailscaleT8PairMentionsTheTailnetURL(t *testing.T) {
	auth, _ := mobileTestCommandsAuth(t)
	mobileTestPairNoTailscale(t)
	auth.now = func() time.Time { return time.Date(2026, 11, 25, 21, 37, 12, 0, time.Local) }
	auth.rand = bytes.NewReader([]byte{1, 2, 3, 4, 5})
	var output strings.Builder
	if err := mobileRunPair(auth, "", &output); err != nil {
		t.Fatalf("mobileRunPair: %v", err)
	}

	const serve = "URL は、Tailscale を動かしている側で tailscale serve status を実行すると出る https の URL です。"
	const tailscale = "ブリッジを --tailscale で起動したときは、ブリッジが起動時に出す https の URL です。"
	const unknownTarget = "接続先が分からないため QR を出せません。--url <接続先の URL> を付けて実行してください"
	lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("mobile pair wrote %d lines, want 6: %q", len(lines), output.String())
	}
	if lines[3] != serve {
		t.Errorf("line 4 = %q, want %q", lines[3], serve)
	}
	if lines[4] != tailscale {
		t.Errorf("line 5 = %q, want %q", lines[4], tailscale)
	}
	if lines[5] != unknownTarget {
		t.Errorf("line 6 = %q, want %q", lines[5], unknownTarget)
	}
	// 6.1: the output still carries no URL.
	if strings.Contains(output.String(), "://") {
		t.Errorf("mobile pair printed a URL: %q", output.String())
	}
}

// mobileTestListenWait waits for listen.json in auth's home (3.3).
func mobileTestListenWait(t *testing.T, auth mobileAuth) mobileListenRecord {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		record, found, err := auth.mobileReadListen()
		if err != nil {
			t.Fatalf("mobileReadListen: %v", err)
		}
		if found {
			return record
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatal("runMobile wrote no listen.json")
			return mobileListenRecord{}
		}
	}
}

// mobileTestListenPort parses the loopback port out of a listening URL (3.1).
func mobileTestListenPort(t *testing.T, baseURL string) int {
	t.Helper()
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parsing %q: %v", baseURL, err)
	}
	_, portText, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatalf("parsing the host of %q: %v", baseURL, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port == 0 {
		t.Fatalf("port of %q = %q, want the port chosen by the OS", baseURL, portText)
	}
	return port
}

// TestMobileListenRecordOnStartup checks that a bridge writes listen.json once
// it listens: the real loopback port without --tailscale, the loopback port
// and the tailnet URL with it, and one warning line without stopping when it
// cannot write (3.3).
func TestMobileListenRecordOnStartup(t *testing.T) {
	t.Run("loopback only", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("HOME", home)
		mobileTestRunReplaceTailnet(t, func(home, name string, output io.Writer) (mobileTailnet, error) {
			t.Errorf("newMobileTailnet was called with %q without --tailscale", name)
			return nil, errors.New("the tailnet must not be built without --tailscale")
		})
		bridge := mobileTestRunStart(t, "--port", "0")
		loopback := bridge.mobileTestRunLoopback(t)
		port := mobileTestListenPort(t, loopback)
		auth := mobileAuthFor(home)
		record := mobileTestListenWait(t, auth)
		if record.Port != port {
			t.Errorf("listen.json port = %d, want %d", record.Port, port)
		}
		if record.URL != "" {
			t.Errorf("listen.json url = %q, want none without --tailscale", record.URL)
		}
		data, err := os.ReadFile(filepath.Join(mobileStateDirectory(home), "listen.json"))
		if err != nil {
			t.Fatalf("reading listen.json: %v", err)
		}
		if strings.Contains(string(data), `"url"`) {
			t.Errorf("listen.json = %s, want no url without --tailscale", data)
		}
		if err := bridge.mobileTestRunStop(t); err != nil {
			t.Errorf("runMobile returned %v, want nil", err)
		}
		if _, found, err := auth.mobileReadListen(); err != nil || !found {
			t.Errorf("listen.json after the stop: found=%v err=%v, want kept", found, err)
		}
	})

	t.Run("tailnet URL", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("HOME", home)
		tailnet := mobileTestRunTailnetNew(t, "phone")
		mobileTestRunReplaceTailnet(t, func(home, name string, output io.Writer) (mobileTailnet, error) {
			return tailnet, nil
		})
		bridge := mobileTestRunStart(t, "--port", "0", "--tailscale", "phone")
		loopback := bridge.mobileTestRunLoopback(t)
		bridge.mobileTestRunLine(t, "listening on "+tailnet.url)
		port := mobileTestListenPort(t, loopback)
		record := mobileTestListenWait(t, mobileAuthFor(home))
		if record.Port != port {
			t.Errorf("listen.json port = %d, want %d", record.Port, port)
		}
		if record.URL != tailnet.url {
			t.Errorf("listen.json url = %q, want %q", record.URL, tailnet.url)
		}
		if err := bridge.mobileTestRunStop(t); err != nil {
			t.Errorf("runMobile returned %v, want nil", err)
		}
	})

	t.Run("write failure warns once and keeps the bridge", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("HOME", home)
		token, _ := mobileTestDevice(t, home)
		if err := os.MkdirAll(filepath.Join(mobileStateDirectory(home), "listen.json"), 0700); err != nil {
			t.Fatalf("making listen.json unwritable: %v", err)
		}
		bridge := mobileTestRunStart(t, "--port", "0")
		loopback := bridge.mobileTestRunLoopback(t)
		const warning = "警告: 接続の仕方を保存できませんでした:"
		bridge.mobileTestRunLine(t, warning)
		bridge.output.mu.Lock()
		text := bridge.output.buffer.String()
		bridge.output.mu.Unlock()
		lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		warnings := 0
		for _, line := range lines {
			if strings.HasPrefix(line, warning) {
				warnings++
			}
		}
		if warnings != 1 || len(lines) != 2 {
			t.Errorf("output = %q, want the listening line and one warning line", text)
		}
		response, _ := mobileTestRunGet(t, loopback, "/sessions", token)
		if response.StatusCode != http.StatusOK {
			t.Errorf("GET /sessions status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		if err := bridge.mobileTestRunStop(t); err != nil {
			t.Errorf("runMobile returned %v, want nil", err)
		}
	})

	t.Run("write failure with tailscale keeps the cleanup", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("HOME", home)
		tailnet := mobileTestRunTailnetNew(t, "phone")
		mobileTestRunReplaceTailnet(t, func(home, name string, output io.Writer) (mobileTailnet, error) {
			return tailnet, nil
		})
		if err := os.MkdirAll(filepath.Join(mobileStateDirectory(home), "listen.json"), 0700); err != nil {
			t.Fatalf("making listen.json unwritable: %v", err)
		}
		bridge := mobileTestRunStart(t, "--port", "0", "--tailscale", "phone")
		bridge.mobileTestRunLoopback(t)
		bridge.mobileTestRunLine(t, "listening on "+tailnet.url)
		bridge.mobileTestRunLine(t, "警告: 接続の仕方を保存できませんでした:")
		response, _ := mobileTestRunGet(t, tailnet.mobileTestRunBase(t), "/sessions", "")
		if response.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET /sessions without a token status = %d, want %d", response.StatusCode, http.StatusUnauthorized)
		}
		if err := bridge.mobileTestRunStop(t); err != nil {
			t.Errorf("runMobile returned %v, want nil", err)
		}
		select {
		case <-tailnet.closed:
		case <-time.After(30 * time.Second):
			t.Error("Close of the tailnet was not called after the listen write failed")
		}
	})
}
