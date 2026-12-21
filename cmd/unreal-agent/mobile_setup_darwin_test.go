//go:build darwin && !disable_tailscale

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// mobileTestSetupFake replaces launchctl, the port check and the tailnet of
// setup and uninstall (6), so no test calls the real ones. It records every
// call and whether the plist existed at that call.
type mobileTestSetupFake struct {
	t    *testing.T
	home string

	mu          sync.Mutex
	calls       []string
	plistAtCall []bool

	loaded   bool
	printOut string

	launchctlErr map[string]error
	launchctlOut map[string]string

	portErr error

	tailnet     *mobileTestRunTailnet
	tailnetErr  error
	tailnetHome string
	tailnetName string
	port        int
}

// mobileTestSetupReplace installs the fakes and restores the real hooks after
// the test (6).
func mobileTestSetupReplace(t *testing.T, home string) *mobileTestSetupFake {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	fake := &mobileTestSetupFake{
		printOut:     "service = {\n\tpath = " + mobilePlistPath(home) + "\n}\n",
		t:            t,
		home:         home,
		launchctlErr: map[string]error{},
		launchctlOut: map[string]string{},
	}
	previousLaunchctl := mobileLaunchctl
	previousCheckPort := mobileCheckPort
	previousTailnet := newMobileTailnet
	t.Cleanup(func() {
		mobileLaunchctl = previousLaunchctl
		mobileCheckPort = previousCheckPort
		newMobileTailnet = previousTailnet
		if fake.tailnet != nil {
			_ = fake.tailnet.Close()
		}
	})
	mobileLaunchctl = func(ctx context.Context, args ...string) ([]byte, error) {
		call := strings.Join(args, " ")
		fake.record("launchctl " + call)
		if len(args) > 0 && args[0] == "print" {
			if !fake.loaded {
				return []byte("Could not find service \"unreal-agent-mobile\" in domain for uid\n"), errors.New("exit status 113")
			}
			return []byte(fake.printOut), nil
		}
		if err := fake.launchctlErr[call]; err != nil {
			return []byte(fake.launchctlOut[call]), err
		}
		return []byte(fake.launchctlOut[call]), nil
	}
	mobileCheckPort = func(port int) error {
		fake.record("port " + strconv.Itoa(port))
		fake.port = port
		if fake.portErr != nil {
			return fake.portErr
		}
		return nil
	}
	newMobileTailnet = func(gotHome, name string, output io.Writer) (mobileTailnet, error) {
		fake.record("tailnet new")
		fake.tailnetHome = gotHome
		fake.tailnetName = name
		if fake.tailnetErr != nil {
			return nil, fake.tailnetErr
		}
		if fake.tailnet == nil {
			fake.t.Fatal("the fake tailnet is not set")
		}
		return &mobileTestSetupTailnet{fake: fake, inner: fake.tailnet}, nil
	}
	return fake
}

func (f *mobileTestSetupFake) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	_, err := os.Stat(mobilePlistPath(f.home))
	f.plistAtCall = append(f.plistAtCall, err == nil)
}

func (f *mobileTestSetupFake) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *mobileTestSetupFake) plistList() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.plistAtCall)
}

// mobileTestSetupTailnet records the Listen and Close of the fake tailnet.
type mobileTestSetupTailnet struct {
	fake  *mobileTestSetupFake
	inner *mobileTestRunTailnet
}

func (m *mobileTestSetupTailnet) Listen(ctx context.Context) (net.Listener, string, error) {
	m.fake.record("tailnet listen")
	return m.inner.Listen(ctx)
}

func (m *mobileTestSetupTailnet) Close() error {
	m.fake.record("tailnet close")
	return m.inner.Close()
}

// mobileTestSetupRun runs runMobile with args under home and returns its output
// and error.
func mobileTestSetupRun(t *testing.T, home string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("HOME", home)
	var output strings.Builder
	err := runMobile(t.Context(), args, &output)
	return output.String(), err
}

// mobileTestWritePlistFile creates the plist of home with content.
func mobileTestWritePlistFile(t *testing.T, home, content string) string {
	t.Helper()
	path := mobilePlistPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatalf("creating the plist directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// mobileTestPlistExists reports whether the plist of home exists.
func mobileTestPlistExists(t *testing.T, home string) bool {
	t.Helper()
	_, err := os.Stat(mobilePlistPath(home))
	if err == nil {
		return true
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s: %v", mobilePlistPath(home), err)
	}
	return false
}

// mobileTestLaunchdDomain is the launchd domain of the current user (3).
func mobileTestLaunchdDomain() string {
	return fmt.Sprintf("gui/%d", os.Getuid())
}

// mobileTestLaunchdTarget is the launchctl target of the bridge (3).
func mobileTestLaunchdTarget() string {
	return fmt.Sprintf("gui/%d/unreal-agent-mobile", os.Getuid())
}

// mobileTestPlist builds the plist of 3.3 from already escaped values.
func mobileTestPlist(escapedHome, escapedName string, port int, escapedPath, escapedLang string) string {
	var plist strings.Builder
	plist.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	plist.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	plist.WriteString("<plist version=\"1.0\">\n")
	plist.WriteString("<dict>\n")
	plist.WriteString("\t<key>Label</key>\n")
	plist.WriteString("\t<string>unreal-agent-mobile</string>\n")
	plist.WriteString("\t<key>ProgramArguments</key>\n")
	plist.WriteString("\t<array>\n")
	plist.WriteString("\t\t<string>" + escapedHome + "/.local/opt/unreal-agent/current/unreal-agent</string>\n")
	plist.WriteString("\t\t<string>mobile</string>\n")
	plist.WriteString("\t\t<string>--port</string>\n")
	plist.WriteString("\t\t<string>" + strconv.Itoa(port) + "</string>\n")
	plist.WriteString("\t\t<string>--tailscale</string>\n")
	plist.WriteString("\t\t<string>" + escapedName + "</string>\n")
	plist.WriteString("\t</array>\n")
	plist.WriteString("\t<key>EnvironmentVariables</key>\n")
	plist.WriteString("\t<dict>\n")
	plist.WriteString("\t\t<key>PATH</key>\n")
	plist.WriteString("\t\t<string>" + escapedPath + "</string>\n")
	if escapedLang != "" {
		plist.WriteString("\t\t<key>LANG</key>\n")
		plist.WriteString("\t\t<string>" + escapedLang + "</string>\n")
	}
	plist.WriteString("\t</dict>\n")
	plist.WriteString("\t<key>WorkingDirectory</key>\n")
	plist.WriteString("\t<string>" + escapedHome + "</string>\n")
	plist.WriteString("\t<key>RunAtLoad</key>\n")
	plist.WriteString("\t<true/>\n")
	plist.WriteString("\t<key>KeepAlive</key>\n")
	plist.WriteString("\t<dict>\n")
	plist.WriteString("\t\t<key>SuccessfulExit</key>\n")
	plist.WriteString("\t\t<false/>\n")
	plist.WriteString("\t</dict>\n")
	plist.WriteString("\t<key>ThrottleInterval</key>\n")
	plist.WriteString("\t<integer>10</integer>\n")
	plist.WriteString("\t<key>AbandonProcessGroup</key>\n")
	plist.WriteString("\t<true/>\n")
	plist.WriteString("\t<key>StandardOutPath</key>\n")
	plist.WriteString("\t<string>" + escapedHome + "/Library/Logs/unreal-agent-mobile.log</string>\n")
	plist.WriteString("\t<key>StandardErrorPath</key>\n")
	plist.WriteString("\t<string>" + escapedHome + "/Library/Logs/unreal-agent-mobile.log</string>\n")
	plist.WriteString("</dict>\n")
	plist.WriteString("</plist>\n")
	return plist.String()
}

// M1: without a loaded bridge the steps run in order: print, port, login,
// file, enable, bootstrap, and bootout is not called (3.1).
func TestMobileSetupM1RunsTheStepsInOrder(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("LANG", "")
	fake := mobileTestSetupReplace(t, home)
	tailnet := mobileTestRunTailnetNew(t, "unreal-agent-mac")
	fake.tailnet = tailnet
	if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
		t.Fatalf("setup: %v", err)
	}
	domain := mobileTestLaunchdDomain()
	target := mobileTestLaunchdTarget()
	plist := mobilePlistPath(home)
	want := []string{
		"launchctl print " + target,
		"port 8788",
		"tailnet new",
		"tailnet listen",
		"tailnet close",
		"launchctl enable " + target,
		"launchctl bootstrap " + domain + " " + plist,
	}
	calls := fake.callList()
	if !slices.Equal(calls, want) {
		t.Errorf("calls = %q, want %q", calls, want)
	}
	for _, call := range calls {
		if strings.Contains(call, "bootout") {
			t.Errorf("calls = %q, want no bootout when the bridge is not loaded", calls)
		}
	}
	wantAt := []bool{false, false, false, false, false, true, true}
	if got := fake.plistList(); !slices.Equal(got, wantAt) {
		t.Errorf("plist existed at calls = %v, want %v", got, wantAt)
	}
	select {
	case <-tailnet.closed:
	default:
		t.Error("the tailnet was not closed after the login")
	}
	if tailnet.listener != nil {
		mobileTestRunClosed(t, "the login listen", tailnet.listener.Addr().String())
	}
}

// M2: with a loaded bridge setup boots it out first and bootstraps it last
// (3.1).
func TestMobileSetupM2StopsAndRestartsALoadedBridge(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("LANG", "")
	plist := mobileTestWritePlistFile(t, home, mobileTestPriorPlist(home))
	fake := mobileTestSetupReplace(t, home)
	fake.loaded = true
	fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent-mac")
	if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
		t.Fatalf("setup: %v", err)
	}
	domain := mobileTestLaunchdDomain()
	target := mobileTestLaunchdTarget()
	want := []string{
		"launchctl print " + target,
		"launchctl bootout " + target,
		"port 8788",
		"tailnet new",
		"tailnet listen",
		"tailnet close",
		"launchctl enable " + target,
		"launchctl bootstrap " + domain + " " + plist,
	}
	calls := fake.callList()
	if !slices.Equal(calls, want) {
		t.Errorf("calls = %q, want %q", calls, want)
	}
	if len(calls) > 0 && calls[len(calls)-1] != "launchctl bootstrap "+domain+" "+plist {
		t.Errorf("last call = %q, want bootstrap of %s", calls[len(calls)-1], plist)
	}
	data, err := os.ReadFile(plist)
	if err != nil {
		t.Fatalf("reading the plist: %v", err)
	}
	if string(data) == mobileTestPriorPlist(home) || !strings.Contains(string(data), "<key>ProgramArguments</key>") {
		t.Errorf("the plist was not replaced: %q", data)
	}
}

// M3: the plist is the one of 3.3, with XML escaping, no LANG key when LANG is
// empty, mode 0600, new directories 0700 and existing directories untouched
// (3.3).
func TestMobileSetupM3WritesThePlistOf33(t *testing.T) {
	t.Run("content and permissions", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/local/bin:/usr/bin:/bin")
		t.Setenv("LANG", "ja_JP.UTF-8")
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent-mac")
		if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
			t.Fatalf("setup: %v", err)
		}
		launchAgents := filepath.Join(home, "Library", "LaunchAgents")
		logs := filepath.Join(home, "Library", "Logs")
		for _, directory := range []string{launchAgents, logs} {
			info, err := os.Stat(directory)
			if err != nil {
				t.Fatalf("stat %s: %v", directory, err)
			}
			if perm := info.Mode().Perm(); perm != 0700 {
				t.Errorf("%s permissions = %04o, want 0700", directory, perm)
			}
		}
		path := mobilePlistPath(home)
		if want := filepath.Join(launchAgents, "unreal-agent-mobile.plist"); path != want {
			t.Errorf("plist path = %q, want %q", path, want)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if perm := info.Mode().Perm(); perm != 0600 {
			t.Errorf("%s permissions = %04o, want 0600", path, perm)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		want := mobileTestPlist(home, "unreal-agent-mac", 8788, "/usr/local/bin:/usr/bin:/bin", "ja_JP.UTF-8")
		if string(data) != want {
			t.Errorf("plist =\n%s\nwant:\n%s", data, want)
		}
	})

	t.Run("escaping", func(t *testing.T) {
		base := mobileTestHome(t)
		const rawName = `a&b<c>d"e'f g`
		const rawPath = `/opt/a b/&100/"q"/<x>/'y'`
		const rawLang = `ja_JP.UTF-8&<>"'`
		home := base + `/h & < > " '`
		if err := os.Mkdir(home, 0700); err != nil {
			t.Fatalf("creating %s: %v", home, err)
		}
		t.Setenv("PATH", rawPath)
		t.Setenv("LANG", rawLang)
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "phone")
		if _, err := mobileTestSetupRun(t, home, "setup", "--name", rawName); err != nil {
			t.Fatalf("setup: %v", err)
		}
		data, err := os.ReadFile(mobilePlistPath(home))
		if err != nil {
			t.Fatalf("reading the plist: %v", err)
		}
		wantHome := base + "/h &amp; &lt; &gt; &#34; &#39;"
		wantName := "a&amp;b&lt;c&gt;d&#34;e&#39;f g"
		wantPath := "/opt/a b/&amp;100/&#34;q&#34;/&lt;x&gt;/&#39;y&#39;"
		wantLang := "ja_JP.UTF-8&amp;&lt;&gt;&#34;&#39;"
		want := mobileTestPlist(wantHome, wantName, 8788, wantPath, wantLang)
		if string(data) != want {
			t.Errorf("plist =\n%s\nwant:\n%s", data, want)
		}
	})

	t.Run("LANG empty", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("LANG", "")
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent-mac")
		if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
			t.Fatalf("setup: %v", err)
		}
		data, err := os.ReadFile(mobilePlistPath(home))
		if err != nil {
			t.Fatalf("reading the plist: %v", err)
		}
		want := mobileTestPlist(home, "unreal-agent-mac", 8788, "/usr/bin:/bin", "")
		if string(data) != want {
			t.Errorf("plist =\n%s\nwant:\n%s", data, want)
		}
		if strings.Contains(string(data), "<key>LANG</key>") {
			t.Errorf("plist holds LANG although LANG is empty:\n%s", data)
		}
	})

	t.Run("existing directories", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("LANG", "")
		launchAgents := filepath.Join(home, "Library", "LaunchAgents")
		logs := filepath.Join(home, "Library", "Logs")
		if err := os.MkdirAll(launchAgents, 0755); err != nil {
			t.Fatalf("creating %s: %v", launchAgents, err)
		}
		if err := os.Chmod(launchAgents, 0755); err != nil {
			t.Fatalf("chmod %s: %v", launchAgents, err)
		}
		if err := os.MkdirAll(logs, 0750); err != nil {
			t.Fatalf("creating %s: %v", logs, err)
		}
		if err := os.Chmod(logs, 0750); err != nil {
			t.Fatalf("chmod %s: %v", logs, err)
		}
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent-mac")
		if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
			t.Fatalf("setup: %v", err)
		}
		for directory, want := range map[string]os.FileMode{launchAgents: 0755, logs: 0750} {
			info, err := os.Stat(directory)
			if err != nil {
				t.Fatalf("stat %s: %v", directory, err)
			}
			if perm := info.Mode().Perm(); perm != want {
				t.Errorf("%s permissions = %04o, want them unchanged at %04o", directory, perm, want)
			}
		}
		info, err := os.Stat(mobilePlistPath(home))
		if err != nil {
			t.Fatalf("stat plist: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0600 {
			t.Errorf("plist permissions = %04o, want 0600", perm)
		}
	})
}

// M4: a used port fails before anything is written, and a bridge stopped in
// step 2 is bootstrapped again (3.1).
func TestMobileSetupM4FailsWhenThePortIsUsed(t *testing.T) {
	for _, loaded := range []bool{false, true} {
		name := "unloaded"
		if loaded {
			name = "loaded"
		}
		t.Run(name, func(t *testing.T) {
			home := mobileTestHome(t)
			t.Setenv("PATH", "/usr/bin:/bin")
			t.Setenv("LANG", "")
			if loaded {
				mobileTestWritePlistFile(t, home, mobileTestPriorPlist(home))
			}
			fake := mobileTestSetupReplace(t, home)
			fake.loaded = loaded
			fake.portErr = errors.New("address already in use")
			_, err := mobileTestSetupRun(t, home, "setup", "--port", "9123")
			if err == nil || err.Error() != "127.0.0.1:9123 はほかで使われています" {
				t.Fatalf("setup = %v, want the port error", err)
			}
			target := mobileTestLaunchdTarget()
			want := []string{"launchctl print " + target}
			if loaded {
				want = append(want, "launchctl bootout "+target)
			}
			want = append(want, "port 9123")
			if loaded {
				want = append(want, "launchctl bootstrap "+mobileTestLaunchdDomain()+" "+mobilePlistPath(home))
			}
			if got := fake.callList(); !slices.Equal(got, want) {
				t.Errorf("calls = %q, want %q", got, want)
			}
			if loaded {
				data, err := os.ReadFile(mobilePlistPath(home))
				if err != nil || string(data) != mobileTestPriorPlist(home) {
					t.Errorf("plist = %q, %v, want it unchanged", data, err)
				}
			} else if mobileTestPlistExists(t, home) {
				t.Error("the plist exists after a failed port check")
			}
		})
	}
}

// M5: canceling the context during the login wait is not an error, writes no
// file and bootstraps a stopped bridge again (3.1).
func TestMobileSetupM5CancelDuringLogin(t *testing.T) {
	run := func(t *testing.T, home string, loaded bool) (error, *mobileTestSetupFake) {
		t.Helper()
		if loaded {
			mobileTestWritePlistFile(t, home, mobileTestPriorPlist(home))
		}
		fake := mobileTestSetupReplace(t, home)
		fake.loaded = loaded
		tailnet := mobileTestRunTailnetWaiting()
		fake.tailnet = tailnet
		t.Setenv("HOME", home)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var output strings.Builder
		done := make(chan error, 1)
		go func() { done <- runMobile(ctx, []string{"setup"}, &output) }()
		select {
		case <-tailnet.entered:
		case <-time.After(30 * time.Second):
			t.Fatal("Listen was not called")
		}
		cancel()
		select {
		case err := <-done:
			return err, fake
		case <-time.After(30 * time.Second):
			t.Fatal("setup did not return after the context was canceled")
			return nil, nil
		}
	}

	t.Run("unloaded", func(t *testing.T) {
		home := mobileTestHome(t)
		err, fake := run(t, home, false)
		if err != nil {
			t.Errorf("setup = %v, want nil", err)
		}
		want := []string{
			"launchctl print " + mobileTestLaunchdTarget(),
			"port 8788",
			"tailnet new",
			"tailnet listen",
			"tailnet close",
		}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		if mobileTestPlistExists(t, home) {
			t.Error("the plist exists after Ctrl+C during the login wait")
		}
	})

	t.Run("loaded", func(t *testing.T) {
		home := mobileTestHome(t)
		err, fake := run(t, home, true)
		if err != nil {
			t.Errorf("setup = %v, want nil", err)
		}
		target := mobileTestLaunchdTarget()
		plist := mobilePlistPath(home)
		want := []string{
			"launchctl print " + target,
			"launchctl bootout " + target,
			"port 8788",
			"tailnet new",
			"tailnet listen",
			"tailnet close",
			"launchctl bootstrap " + mobileTestLaunchdDomain() + " " + plist,
		}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		data, err := os.ReadFile(plist)
		if err != nil || string(data) != mobileTestPriorPlist(home) {
			t.Errorf("plist = %q, %v, want it unchanged", data, err)
		}
	})
}

// M6: a failing Listen or newMobileTailnet gives the "tailscale: " error,
// writes no file and bootstraps a stopped bridge again (3.1).
func TestMobileSetupM6FailsWhenTheTailnetFails(t *testing.T) {
	probes := []struct {
		name      string
		buildErr  error
		listenErr error
		want      string
	}{
		{
			name:      "Listen",
			listenErr: errors.New("tsnet boom"),
			want:      "tailscale: tsnet boom",
		},
		{
			name:     "newMobileTailnet",
			buildErr: errors.New("tsnet build boom"),
			want:     "tailscale: tsnet build boom",
		},
	}
	for _, probe := range probes {
		for _, loaded := range []bool{false, true} {
			name := probe.name + "/unloaded"
			if loaded {
				name = probe.name + "/loaded"
			}
			t.Run(name, func(t *testing.T) {
				home := mobileTestHome(t)
				t.Setenv("PATH", "/usr/bin:/bin")
				t.Setenv("LANG", "")
				if loaded {
					mobileTestWritePlistFile(t, home, mobileTestPriorPlist(home))
				}
				fake := mobileTestSetupReplace(t, home)
				fake.loaded = loaded
				fake.tailnetErr = probe.buildErr
				if probe.listenErr != nil {
					fake.tailnet = mobileTestRunTailnetFailing(probe.listenErr)
				}
				_, err := mobileTestSetupRun(t, home, "setup")
				if err == nil {
					t.Fatal("setup = nil, want the tailscale error")
				}
				if err.Error() != probe.want {
					t.Errorf("setup = %q, want %q", err, probe.want)
				}
				target := mobileTestLaunchdTarget()
				want := []string{"launchctl print " + target}
				if loaded {
					want = append(want, "launchctl bootout "+target)
				}
				want = append(want, "port 8788", "tailnet new")
				if probe.buildErr == nil {
					want = append(want, "tailnet listen", "tailnet close")
				}
				if loaded {
					want = append(want, "launchctl bootstrap "+mobileTestLaunchdDomain()+" "+mobilePlistPath(home))
				}
				if got := fake.callList(); !slices.Equal(got, want) {
					t.Errorf("calls = %q, want %q", got, want)
				}
				if loaded {
					data, err := os.ReadFile(mobilePlistPath(home))
					if err != nil || string(data) != mobileTestPriorPlist(home) {
						t.Errorf("plist = %q, %v, want it unchanged", data, err)
					}
				} else if mobileTestPlistExists(t, home) {
					t.Error("the plist exists after a failed tailnet step")
				}
			})
		}
	}
}

// M7: a failing enable or bootstrap shows the launchctl output, ends with an
// error and leaves the written plist (3.1).
func TestMobileSetupM7FailsWhenLaunchctlFails(t *testing.T) {
	t.Run("enable", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("LANG", "")
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent-mac")
		target := mobileTestLaunchdTarget()
		call := "enable " + target
		fake.launchctlErr[call] = errors.New("enable failed")
		fake.launchctlOut[call] = "enable output"
		output, err := mobileTestSetupRun(t, home, "setup")
		if err == nil {
			t.Fatal("setup = nil, want the enable error")
		}
		if !strings.Contains(err.Error(), "launchctl") || !strings.Contains(err.Error(), "enable") {
			t.Errorf("setup error = %q, want it to mention launchctl and enable", err)
		}
		if output != "enable output\n" {
			t.Errorf("setup output = %q, want the launchctl output with a newline", output)
		}
		want := []string{
			"launchctl print " + target,
			"port 8788",
			"tailnet new",
			"tailnet listen",
			"tailnet close",
			"launchctl enable " + target,
		}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		data, err := os.ReadFile(mobilePlistPath(home))
		if err != nil {
			t.Fatalf("the plist is missing after a failed enable: %v", err)
		}
		wantPlist := mobileTestPlist(home, "unreal-agent-mac", 8788, "/usr/bin:/bin", "")
		if string(data) != wantPlist {
			t.Errorf("plist =\n%s\nwant:\n%s", data, wantPlist)
		}
	})

	t.Run("bootstrap", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("LANG", "")
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent-mac")
		target := mobileTestLaunchdTarget()
		plist := mobilePlistPath(home)
		call := "bootstrap " + mobileTestLaunchdDomain() + " " + plist
		fake.launchctlErr[call] = errors.New("bootstrap failed")
		fake.launchctlOut[call] = "Bootstrap failed: 5: Input/output error\n"
		output, err := mobileTestSetupRun(t, home, "setup")
		if err == nil {
			t.Fatal("setup = nil, want the bootstrap error")
		}
		if !strings.Contains(err.Error(), "launchctl") || !strings.Contains(err.Error(), "bootstrap") {
			t.Errorf("setup error = %q, want it to mention launchctl and bootstrap", err)
		}
		if output != "Bootstrap failed: 5: Input/output error\n" {
			t.Errorf("setup output = %q, want the launchctl output once", output)
		}
		want := []string{
			"launchctl print " + target,
			"port 8788",
			"tailnet new",
			"tailnet listen",
			"tailnet close",
			"launchctl enable " + target,
			"launchctl " + call,
		}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		if !mobileTestPlistExists(t, home) {
			t.Error("the plist is missing after a failed bootstrap")
		}
	})
}

// M8: the output of 3.4 holds the URL, the pairing code and the deadline, and
// no token (3.4).
func TestMobileSetupM8PrintsTheResult(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("LANG", "")
	t.Setenv("TS_AUTHKEY", "tskey-test-placeholder")
	token, _ := mobileTestDevice(t, home)
	fake := mobileTestSetupReplace(t, home)
	fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent-mac")
	output, err := mobileTestSetupRun(t, home, "setup")
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("setup wrote %d lines, want 5: %q", len(lines), output)
	}
	if want := "自動起動を登録しました（unreal-agent-mobile）。Mac にログインすると、ブリッジが動きます。"; lines[0] != want {
		t.Errorf("line 1 = %q, want %q", lines[0], want)
	}
	if want := "接続先の URL: https://unreal-agent-mac.example.ts.net"; lines[1] != want {
		t.Errorf("line 2 = %q, want %q", lines[1], want)
	}
	const codePrefix = "ペアリングコード: "
	if !strings.HasPrefix(lines[2], codePrefix) {
		t.Fatalf("line 3 = %q, want the pairing code", lines[2])
	}
	displayed := strings.TrimPrefix(lines[2], codePrefix)
	if len(displayed) != 9 || displayed[4] != '-' {
		t.Fatalf("pairing code = %q, want XXXX-XXXX", displayed)
	}
	code := strings.Replace(displayed, "-", "", 1)
	if _, ok := mobileNormalizePairCode(code); !ok {
		t.Errorf("pairing code %q is not a code of 4.2", displayed)
	}
	state, err := mobileAuthFor(home).mobileReadState()
	if err != nil {
		t.Fatalf("reading the state: %v", err)
	}
	if state.Pairing == nil {
		t.Fatal("no pairing code is waiting in pairing.json")
	}
	if mobilePairHash(code) != state.Pairing.CodeHash {
		t.Errorf("the displayed code does not match the waiting pairing code")
	}
	if want := "期限: " + state.Pairing.ExpiresAt.In(time.Local).Format("15:04") + " まで（10分）"; lines[3] != want {
		t.Errorf("line 4 = %q, want %q", lines[3], want)
	}
	if remaining := time.Until(state.Pairing.ExpiresAt); remaining < 9*time.Minute || remaining > 10*time.Minute+time.Second {
		t.Errorf("the pairing code expires in %s, want about 10 minutes", remaining)
	}
	if want := "iPhone のアプリに、この URL とコードを入れてください。"; lines[4] != want {
		t.Errorf("line 5 = %q, want %q", lines[4], want)
	}
	if strings.Contains(output, token) {
		t.Errorf("the output holds the device token: %q", output)
	}
	if strings.Contains(output, "tskey-test-placeholder") {
		t.Errorf("the output holds TS_AUTHKEY: %q", output)
	}
	if len(state.Devices) != 1 {
		t.Errorf("devices = %d, want the paired device kept", len(state.Devices))
	}
}

// M9: --name and --port, defaulted or given, reach newMobileTailnet and the
// plist (3.1, 3.3).
func TestMobileSetupM9PassesNameAndPort(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("LANG", "")
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent-mac")
		if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if fake.tailnetName != "unreal-agent-mac" || fake.tailnetHome != home {
			t.Errorf("newMobileTailnet got home %q and name %q, want %q and %q", fake.tailnetHome, fake.tailnetName, home, "unreal-agent-mac")
		}
		if fake.port != 8788 {
			t.Errorf("the port check got %d, want 8788", fake.port)
		}
		data, err := os.ReadFile(mobilePlistPath(home))
		if err != nil {
			t.Fatalf("reading the plist: %v", err)
		}
		want := mobileTestPlist(home, "unreal-agent-mac", 8788, "/usr/bin:/bin", "")
		if string(data) != want {
			t.Errorf("plist =\n%s\nwant:\n%s", data, want)
		}
	})

	t.Run("flags", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("LANG", "")
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "phone")
		if _, err := mobileTestSetupRun(t, home, "setup", "--name", "phone", "--port", "9999"); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if fake.tailnetName != "phone" || fake.tailnetHome != home {
			t.Errorf("newMobileTailnet got home %q and name %q, want %q and %q", fake.tailnetHome, fake.tailnetName, home, "phone")
		}
		if fake.port != 9999 {
			t.Errorf("the port check got %d, want 9999", fake.port)
		}
		data, err := os.ReadFile(mobilePlistPath(home))
		if err != nil {
			t.Fatalf("reading the plist: %v", err)
		}
		want := mobileTestPlist(home, "phone", 9999, "/usr/bin:/bin", "")
		if string(data) != want {
			t.Errorf("plist =\n%s\nwant:\n%s", data, want)
		}
	})
}

// M10: uninstall unloads and removes a registered plist, removes one that is
// not loaded without bootout, and only prints the line when none is registered
// (3.2).
func TestMobileUninstallM10RemovesThePlist(t *testing.T) {
	const wantOutput = "自動起動を外しました。Tailscale の状態とペアリングは残しています。\n" +
		"Tailscale の管理画面の端末は、要らなければ消してください。\n"

	t.Run("loaded", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("LANG", "")
		mobileTestWritePlistFile(t, home, mobileTestPriorPlist(home))
		auth := mobileAuthFor(home)
		mobileTestPairNoTailscale(t)
		auth.now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
		auth.rand = bytes.NewReader([]byte{1, 2, 3, 4, 5})
		if err := mobileRunPair(auth, "", io.Discard); err != nil {
			t.Fatalf("mobileRunPair: %v", err)
		}
		tailscaleDirectory := mobileTailnetDirectory(home)
		if err := os.MkdirAll(tailscaleDirectory, 0700); err != nil {
			t.Fatalf("creating the tailscale directory: %v", err)
		}
		fake := mobileTestSetupReplace(t, home)
		fake.loaded = true
		output, err := mobileTestSetupRun(t, home, "uninstall")
		if err != nil {
			t.Fatalf("uninstall: %v", err)
		}
		target := mobileTestLaunchdTarget()
		want := []string{
			"launchctl print " + target,
			"launchctl bootout " + target,
		}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		if plists := fake.plistList(); len(plists) != 2 || !plists[0] || !plists[1] {
			t.Errorf("plist existed at calls = %v, want it removed after bootout", plists)
		}
		if mobileTestPlistExists(t, home) {
			t.Error("the plist exists after uninstall")
		}
		if output != wantOutput {
			t.Errorf("uninstall output = %q, want %q", output, wantOutput)
		}
		state, err := mobileAuthFor(home).mobileReadState()
		if err != nil {
			t.Fatalf("reading the state: %v", err)
		}
		if state.Pairing == nil {
			t.Error("uninstall removed the pairing")
		}
		if info, err := os.Stat(tailscaleDirectory); err != nil || !info.IsDir() {
			t.Errorf("the tailscale state directory is gone: %v", err)
		}
	})

	t.Run("not loaded", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("LANG", "")
		mobileTestWritePlistFile(t, home, mobileTestPriorPlist(home))
		fake := mobileTestSetupReplace(t, home)
		fake.loaded = false
		output, err := mobileTestSetupRun(t, home, "uninstall")
		if err != nil {
			t.Fatalf("uninstall: %v", err)
		}
		want := []string{"launchctl print " + mobileTestLaunchdTarget()}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		if mobileTestPlistExists(t, home) {
			t.Error("the plist exists after uninstall")
		}
		if output != wantOutput {
			t.Errorf("uninstall output = %q, want %q", output, wantOutput)
		}
	})

	t.Run("no plist", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		t.Setenv("LANG", "")
		fake := mobileTestSetupReplace(t, home)
		fake.loaded = true
		output, err := mobileTestSetupRun(t, home, "uninstall")
		if err != nil {
			t.Fatalf("uninstall: %v", err)
		}
		if got := fake.callList(); len(got) != 0 {
			t.Errorf("calls = %q, want none", got)
		}
		if want := "自動起動は登録されていません\n"; output != want {
			t.Errorf("uninstall output = %q, want %q", output, want)
		}
	})
}

func mobileTestPriorPlist(home string) string {
	current := mobileTestPlist(mobilePlistText(home), "previous", 9876, "/opt/previous:/usr/bin", "")
	return strings.Replace(current, "/.local/opt/unreal-agent/current/unreal-agent</string>\n\t\t<string>mobile", "/.local/bin/unreal-mobile", 1)
}

func mobileTestServiceFixture(home string) (string, string) {
	return mobilePlistPath(home), mobileTestPriorPlist(home)
}

func TestMobileSetupOtherPlistSource(t *testing.T) {
	for _, present := range []bool{false, true} {
		home := mobileTestHome(t)
		if present {
			mobileTestWritePlistFile(t, home, mobileTestPriorPlist(home))
		}
		fake := mobileTestSetupReplace(t, home)
		fake.loaded = true
		fake.printOut = "service = {\n\tpath = /another/location.plist\n}\n"
		if _, err := mobileTestSetupRun(t, home, "setup"); err == nil {
			t.Fatal("accepted another launch agent")
		}
		if _, err := mobileTestSetupRun(t, home, "uninstall"); (err != nil) != present {
			t.Fatal("unexpected uninstall result", err)
		}
		for _, call := range fake.callList() {
			if !strings.HasPrefix(call, "launchctl print ") {
				t.Fatal("modified another service", call)
			}
		}
		if mobileTestPlistExists(t, home) != present {
			t.Fatal("changed plist")
		}
	}
}

func TestMobileSetupPlistXDG(t *testing.T) {
	home := mobileTestHome(t)
	fake := mobileTestSetupReplace(t, home)
	fake.tailnet = mobileTestRunTailnetNew(t, "phone")
	t.Setenv("XDG_STATE_HOME", "/state/a & b")
	t.Setenv("XDG_CONFIG_HOME", "/custom/config")
	if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
		t.Fatal(err)
	}
	content, err := mobileServiceFile(home, mobilePlistPath(home))
	if err != nil || !strings.Contains(content, "<string>/state/a &amp; b</string>") || !strings.Contains(content, "<string>/custom/config</string>") {
		t.Fatal("missing XDG paths", err)
	}
	t.Setenv("XDG_STATE_HOME", "relative")
	t.Setenv("XDG_CONFIG_HOME", "")
	if strings.Contains(mobilePlistContent(home, "new", 8788, "/bin", ""), "XDG_") {
		t.Fatal("relative XDG path")
	}
	fake.loaded = true
	if _, err := mobileTestSetupRun(t, home, "uninstall"); err != nil {
		t.Fatal(err)
	}
}
