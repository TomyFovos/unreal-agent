//go:build linux && !disable_tailscale

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// mobileTestSetupFake replaces systemctl, loginctl, the port check and the
// tailnet of setup and uninstall (6), so no test calls the real ones. It
// records every call and whether the unit file existed at that call.
type mobileTestSetupFake struct {
	t    *testing.T
	home string

	mu         sync.Mutex
	calls      []string
	unitAtCall []bool

	enableLingerErr error
	showUserOut     string
	showUserErr     error
	portErr         error
	systemctlErr    map[string]error
	systemctlOut    map[string]string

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
	fake := &mobileTestSetupFake{
		t:            t,
		home:         home,
		showUserOut:  "no\n",
		systemctlErr: map[string]error{},
		systemctlOut: map[string]string{},
	}
	previousSystemctl := mobileSystemctl
	previousLoginctl := mobileLoginctl
	previousCheckPort := mobileCheckPort
	previousTailnet := newMobileTailnet
	t.Cleanup(func() {
		mobileSystemctl = previousSystemctl
		mobileLoginctl = previousLoginctl
		mobileCheckPort = previousCheckPort
		newMobileTailnet = previousTailnet
		if fake.tailnet != nil {
			_ = fake.tailnet.Close()
		}
	})
	mobileLoginctl = func(ctx context.Context, args ...string) ([]byte, error) {
		fake.record("loginctl " + strings.Join(args, " "))
		if len(args) > 0 && args[0] == "show-user" {
			if fake.showUserErr != nil {
				return []byte("loginctl failed"), fake.showUserErr
			}
			return []byte(fake.showUserOut), nil
		}
		if fake.enableLingerErr != nil {
			return []byte("loginctl failed"), fake.enableLingerErr
		}
		return nil, nil
	}
	mobileCheckPort = func(port int) error {
		fake.record("port " + strconv.Itoa(port))
		fake.port = port
		if fake.portErr != nil {
			return fake.portErr
		}
		return nil
	}
	mobileSystemctl = func(ctx context.Context, args ...string) ([]byte, error) {
		call := strings.Join(args, " ")
		if len(args) >= 2 && args[1] == "show" {
			if out, ok := fake.systemctlOut[call]; ok {
				return []byte(out), fake.systemctlErr[call]
			}
			if mobileTestUnitExists(t, home) {
				return []byte("LoadState=loaded\nActiveState=active\nFragmentPath=" + mobileUnitPath(home) + "\n"), nil
			}
			return []byte("LoadState=not-found\nActiveState=inactive\nFragmentPath=\n"), nil
		}
		fake.record("systemctl " + call)
		if err := fake.systemctlErr[call]; err != nil {
			return []byte(fake.systemctlOut[call]), err
		}
		return []byte(fake.systemctlOut[call]), nil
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
	_, err := os.Stat(mobileUnitPath(f.home))
	f.unitAtCall = append(f.unitAtCall, err == nil)
}

func (f *mobileTestSetupFake) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *mobileTestSetupFake) unitList() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.unitAtCall)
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

// mobileTestWriteUnitFile creates the unit file of home with content.
func mobileTestWriteUnitFile(t *testing.T, home, content string) string {
	t.Helper()
	path := mobileUnitPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatalf("creating the unit directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// mobileTestUnitExists reports whether the unit file of home exists.
func mobileTestUnitExists(t *testing.T, home string) bool {
	t.Helper()
	_, err := os.Stat(mobileUnitPath(home))
	if err == nil {
		return true
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s: %v", mobileUnitPath(home), err)
	}
	return false
}

// mobileTestShowUserCall is the loginctl call of step 1 that checks linger
// before enabling it (3.2).
func mobileTestShowUserCall(t *testing.T) string {
	t.Helper()
	current, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current: %v", err)
	}
	return "loginctl show-user " + current.Username + " --property=Linger --value"
}

// S1: without a registered unit the steps run in order: linger, port, login,
// file, daemon-reload, enable, restart, and stop is not called (3.2).
func TestMobileSetupS1RunsTheStepsInOrder(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	fake := mobileTestSetupReplace(t, home)
	tailnet := mobileTestRunTailnetNew(t, "unreal-agent")
	fake.tailnet = tailnet
	if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
		t.Fatalf("setup: %v", err)
	}
	want := []string{
		mobileTestShowUserCall(t),
		"loginctl enable-linger",
		"port 8787",
		"tailnet new",
		"tailnet listen",
		"tailnet close",
		"systemctl --user daemon-reload",
		"systemctl --user enable unreal-agent-mobile.service",
		"systemctl --user restart unreal-agent-mobile.service",
	}
	calls := fake.callList()
	if !slices.Equal(calls, want) {
		t.Errorf("calls = %q, want %q", calls, want)
	}
	daemon := slices.Index(calls, "systemctl --user daemon-reload")
	if daemon < 0 {
		t.Fatal("daemon-reload was not called")
	}
	units := fake.unitList()
	for index, call := range calls {
		if index < daemon && units[index] {
			t.Errorf("the unit file existed at %q, want it written after the login", call)
		}
		if index >= daemon && !units[index] {
			t.Errorf("the unit file was missing at %q, want it written before daemon-reload", call)
		}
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

// S2: with a registered unit, setup stops it first and restarts it last (3.2).
func TestMobileSetupS2StopsAndRestartsARegisteredUnit(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	mobileTestWriteUnitFile(t, home, mobileTestPriorUnit(home))
	fake := mobileTestSetupReplace(t, home)
	fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent")
	if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
		t.Fatalf("setup: %v", err)
	}
	want := []string{
		mobileTestShowUserCall(t),
		"loginctl enable-linger",
		"systemctl --user stop unreal-agent-mobile.service",
		"port 8787",
		"tailnet new",
		"tailnet listen",
		"tailnet close",
		"systemctl --user daemon-reload",
		"systemctl --user enable unreal-agent-mobile.service",
		"systemctl --user restart unreal-agent-mobile.service",
	}
	if got := fake.callList(); !slices.Equal(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
	data, err := os.ReadFile(mobileUnitPath(home))
	if err != nil {
		t.Fatalf("reading the unit: %v", err)
	}
	if string(data) == mobileTestPriorUnit(home) || !strings.Contains(string(data), "ExecStart=") {
		t.Errorf("the unit file was not replaced: %q", data)
	}
}

// S3: the unit file is the one of 3.3 with the quoting of systemd, mode 0600,
// and its new directory is 0700.
func TestMobileSetupS3WritesTheUnitOf33(t *testing.T) {
	t.Run("content and permissions", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/local/bin:/usr/bin:/bin")
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent")
		if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
			t.Fatalf("setup: %v", err)
		}
		directory := filepath.Join(home, ".config", "systemd", "user")
		info, err := os.Stat(directory)
		if err != nil {
			t.Fatalf("stat %s: %v", directory, err)
		}
		if perm := info.Mode().Perm(); perm != 0700 {
			t.Errorf("%s permissions = %04o, want 0700", directory, perm)
		}
		path := mobileUnitPath(home)
		if want := filepath.Join(directory, "unreal-agent-mobile.service"); path != want {
			t.Errorf("unit path = %q, want %q", path, want)
		}
		info, err = os.Stat(path)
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
		want := "[Unit]\n" +
			"Description=Unreal Agent mobile bridge\n" +
			"\n" +
			"[Service]\n" +
			"Type=exec\n" +
			"ExecStart=" + home + "/.local/bin/unreal-agent mobile --port 8787 --tailscale unreal-agent\n" +
			"Environment=PATH=/usr/local/bin:/usr/bin:/bin\n" +
			"KillMode=process\n" +
			"Restart=on-failure\n" +
			"RestartSec=10\n" +
			"\n" +
			"[Install]\n" +
			"WantedBy=default.target\n"
		if string(data) != want {
			t.Errorf("unit =\n%s\nwant:\n%s", data, want)
		}
	})

	t.Run("quoting", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", `/opt/a b/%100/$x/"q"/z\w`)
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent")
		name := `a$b%c"d\e`
		if _, err := mobileTestSetupRun(t, home, "setup", "--name", name); err != nil {
			t.Fatalf("setup: %v", err)
		}
		data, err := os.ReadFile(mobileUnitPath(home))
		if err != nil {
			t.Fatalf("reading the unit: %v", err)
		}
		text := string(data)
		wantExec := `ExecStart=` + home + `/.local/bin/unreal-agent mobile --port 8787 --tailscale "a$$b%%c\"d\\e"` + "\n"
		wantEnv := `Environment="PATH=/opt/a b/%%100/$x/\"q\"/z\\w"` + "\n"
		if !strings.Contains(text, wantExec) {
			t.Errorf("unit %q does not hold %q", text, wantExec)
		}
		if !strings.Contains(text, wantEnv) {
			t.Errorf("unit %q does not hold %q", text, wantEnv)
		}
	})
}

// S4: a used port fails before anything is written, and a registered unit is
// started again (3.2).
func TestMobileSetupS4FailsWhenThePortIsUsed(t *testing.T) {
	t.Run("unregistered", func(t *testing.T) {
		home := mobileTestHome(t)
		fake := mobileTestSetupReplace(t, home)
		fake.portErr = errors.New("address already in use")
		_, err := mobileTestSetupRun(t, home, "setup", "--port", "9123")
		if err == nil || err.Error() != "127.0.0.1:9123 はほかで使われています" {
			t.Fatalf("setup = %v, want the port error", err)
		}
		want := []string{mobileTestShowUserCall(t), "loginctl enable-linger", "port 9123"}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		if mobileTestUnitExists(t, home) {
			t.Error("the unit file exists after a failed port check")
		}
	})

	t.Run("registered", func(t *testing.T) {
		home := mobileTestHome(t)
		mobileTestWriteUnitFile(t, home, mobileTestPriorUnit(home))
		fake := mobileTestSetupReplace(t, home)
		fake.portErr = errors.New("address already in use")
		_, err := mobileTestSetupRun(t, home, "setup", "--port", "9123")
		if err == nil || err.Error() != "127.0.0.1:9123 はほかで使われています" {
			t.Fatalf("setup = %v, want the port error", err)
		}
		want := []string{
			mobileTestShowUserCall(t),
			"loginctl enable-linger",
			"systemctl --user stop unreal-agent-mobile.service",
			"port 9123",
			"systemctl --user start unreal-agent-mobile.service",
		}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		data, err := os.ReadFile(mobileUnitPath(home))
		if err != nil || string(data) != mobileTestPriorUnit(home) {
			t.Errorf("unit = %q, %v, want it unchanged", data, err)
		}
	})
}

// S5: canceling the context during the login wait is not an error, writes no
// file and starts a registered unit again (3.2).
func TestMobileSetupS5CancelDuringLogin(t *testing.T) {
	run := func(t *testing.T, home string, registered bool) (string, error, *mobileTestSetupFake) {
		t.Helper()
		if registered {
			mobileTestWriteUnitFile(t, home, mobileTestPriorUnit(home))
		}
		fake := mobileTestSetupReplace(t, home)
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
			return output.String(), err, fake
		case <-time.After(30 * time.Second):
			t.Fatal("setup did not return after the context was canceled")
			return "", nil, nil
		}
	}

	t.Run("unregistered", func(t *testing.T) {
		home := mobileTestHome(t)
		_, err, fake := run(t, home, false)
		if err != nil {
			t.Errorf("setup = %v, want nil", err)
		}
		want := []string{
			mobileTestShowUserCall(t),
			"loginctl enable-linger",
			"port 8787",
			"tailnet new",
			"tailnet listen",
			"tailnet close",
		}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		if mobileTestUnitExists(t, home) {
			t.Error("the unit file exists after Ctrl+C during the login wait")
		}
	})

	t.Run("registered", func(t *testing.T) {
		home := mobileTestHome(t)
		_, err, fake := run(t, home, true)
		if err != nil {
			t.Errorf("setup = %v, want nil", err)
		}
		want := []string{
			mobileTestShowUserCall(t),
			"loginctl enable-linger",
			"systemctl --user stop unreal-agent-mobile.service",
			"port 8787",
			"tailnet new",
			"tailnet listen",
			"tailnet close",
			"systemctl --user start unreal-agent-mobile.service",
		}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		data, err := os.ReadFile(mobileUnitPath(home))
		if err != nil || string(data) != mobileTestPriorUnit(home) {
			t.Errorf("unit = %q, %v, want it unchanged", data, err)
		}
	})
}

// S6: a failing Listen or newMobileTailnet gives the "tailscale: " error,
// writes no file and starts a registered unit again (3.2).
func TestMobileSetupS6FailsWhenTheTailnetFails(t *testing.T) {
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
		for _, registered := range []bool{false, true} {
			name := probe.name + "/unregistered"
			if registered {
				name = probe.name + "/registered"
			}
			t.Run(name, func(t *testing.T) {
				home := mobileTestHome(t)
				if registered {
					mobileTestWriteUnitFile(t, home, mobileTestPriorUnit(home))
				}
				fake := mobileTestSetupReplace(t, home)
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
				want := []string{mobileTestShowUserCall(t), "loginctl enable-linger"}
				if registered {
					want = append(want, "systemctl --user stop unreal-agent-mobile.service")
				}
				want = append(want, "port 8787", "tailnet new")
				if probe.buildErr == nil {
					want = append(want, "tailnet listen", "tailnet close")
				}
				if registered {
					want = append(want, "systemctl --user start unreal-agent-mobile.service")
				}
				if got := fake.callList(); !slices.Equal(got, want) {
					t.Errorf("calls = %q, want %q", got, want)
				}
				if registered {
					data, err := os.ReadFile(mobileUnitPath(home))
					if err != nil || string(data) != mobileTestPriorUnit(home) {
						t.Errorf("unit = %q, %v, want it unchanged", data, err)
					}
				} else if mobileTestUnitExists(t, home) {
					t.Error("the unit file exists after a failed tailnet step")
				}
			})
		}
	}
}

// S7: linger is off (show-user returns no) and enable-linger fails; setup
// ends with the sudo guidance and does everything else nothing (3.2).
func TestMobileSetupS7FailsWhenLingerFails(t *testing.T) {
	current, userErr := user.Current()
	if userErr != nil {
		t.Fatalf("user.Current: %v", userErr)
	}
	guide := "sudo loginctl enable-linger " + current.Username
	for _, registered := range []bool{false, true} {
		name := "unregistered"
		if registered {
			name = "registered"
		}
		t.Run(name, func(t *testing.T) {
			home := mobileTestHome(t)
			if registered {
				mobileTestWriteUnitFile(t, home, mobileTestPriorUnit(home))
			}
			fake := mobileTestSetupReplace(t, home)
			fake.enableLingerErr = errors.New("Failed to enable linger")
			_, err := mobileTestSetupRun(t, home, "setup")
			if err == nil {
				t.Fatal("setup = nil, want the linger error")
			}
			if !strings.Contains(err.Error(), guide) {
				t.Errorf("setup error = %q, want the guidance %q", err, guide)
			}
			if got := fake.callList(); !slices.Equal(got, []string{mobileTestShowUserCall(t), "loginctl enable-linger"}) {
				t.Errorf("calls = %q, want show-user then enable-linger only", got)
			}
			if registered {
				data, err := os.ReadFile(mobileUnitPath(home))
				if err != nil || string(data) != mobileTestPriorUnit(home) {
					t.Errorf("unit = %q, %v, want it unchanged", data, err)
				}
			} else if mobileTestUnitExists(t, home) {
				t.Error("the unit file exists after a failed linger")
			}
		})
	}
}

// S8: the output of 3.5 holds the URL, the pairing code and the deadline, and
// no token (3.5).
func TestMobileSetupS8PrintsTheResult(t *testing.T) {
	home := mobileTestHome(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("TS_AUTHKEY", "tskey-test-placeholder")
	token, _ := mobileTestDevice(t, home)
	fake := mobileTestSetupReplace(t, home)
	fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent")
	output, err := mobileTestSetupRun(t, home, "setup")
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("setup wrote %d lines, want 5: %q", len(lines), output)
	}
	if want := "自動起動を登録しました（unreal-agent-mobile.service）。PC を起動すると、ブリッジが動きます。"; lines[0] != want {
		t.Errorf("line 1 = %q, want %q", lines[0], want)
	}
	if want := "接続先の URL: https://unreal-agent.example.ts.net"; lines[1] != want {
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

// S9: --name and --port, defaulted or given, reach newMobileTailnet and the
// unit file (3.2, 3.3).
func TestMobileSetupS9PassesNameAndPort(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
		fake := mobileTestSetupReplace(t, home)
		fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent")
		if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if fake.tailnetName != "unreal-agent" || fake.tailnetHome != home {
			t.Errorf("newMobileTailnet got home %q and name %q, want %q and %q", fake.tailnetHome, fake.tailnetName, home, "unreal-agent")
		}
		if fake.port != 8787 {
			t.Errorf("the port check got %d, want 8787", fake.port)
		}
		data, err := os.ReadFile(mobileUnitPath(home))
		if err != nil {
			t.Fatalf("reading the unit: %v", err)
		}
		want := "ExecStart=" + home + "/.local/bin/unreal-agent mobile --port 8787 --tailscale unreal-agent\n"
		if !strings.Contains(string(data), want) {
			t.Errorf("unit %q does not hold %q", data, want)
		}
	})

	t.Run("flags", func(t *testing.T) {
		home := mobileTestHome(t)
		t.Setenv("PATH", "/usr/bin:/bin")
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
		data, err := os.ReadFile(mobileUnitPath(home))
		if err != nil {
			t.Fatalf("reading the unit: %v", err)
		}
		want := "ExecStart=" + home + "/.local/bin/unreal-agent mobile --port 9999 --tailscale phone\n"
		if !strings.Contains(string(data), want) {
			t.Errorf("unit %q does not hold %q", data, want)
		}
	})
}

// S10: uninstall disables and removes a registered unit, and only prints the
// line when none is registered (3.4).
func TestMobileUninstallS10RemovesTheUnit(t *testing.T) {
	t.Run("registered", func(t *testing.T) {
		home := mobileTestHome(t)
		mobileTestWriteUnitFile(t, home, mobileTestPriorUnit(home))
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
		output, err := mobileTestSetupRun(t, home, "uninstall")
		if err != nil {
			t.Fatalf("uninstall: %v", err)
		}
		want := []string{
			"systemctl --user disable --now unreal-agent-mobile.service",
			"systemctl --user daemon-reload",
		}
		if got := fake.callList(); !slices.Equal(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
		units := fake.unitList()
		if len(units) != 2 || !units[0] || units[1] {
			t.Errorf("unit existed at calls = %v, want it removed between disable and daemon-reload", units)
		}
		if mobileTestUnitExists(t, home) {
			t.Error("the unit file exists after uninstall")
		}
		wantOutput := "自動起動を外しました。Tailscale の状態とペアリングは残しています。\n" +
			"Tailscale の管理画面の端末は、要らなければ消してください。\n"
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

	t.Run("not registered", func(t *testing.T) {
		home := mobileTestHome(t)
		fake := mobileTestSetupReplace(t, home)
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

// S13: when linger is already on (show-user returns yes), setup skips
// enable-linger and goes on to the port check; when show-user fails, setup
// still calls enable-linger (3.2).
func TestMobileSetupS13ChecksLingerFirst(t *testing.T) {
	showUser := mobileTestShowUserCall(t)
	probes := []struct {
		name       string
		out        string
		err        error
		wantLinger bool
	}{
		{
			name:       "already enabled",
			out:        "yes\n",
			wantLinger: false,
		},
		{
			name:       "show-user fails",
			err:        errors.New("Failed to show linger"),
			wantLinger: true,
		},
	}
	for _, probe := range probes {
		t.Run(probe.name, func(t *testing.T) {
			home := mobileTestHome(t)
			t.Setenv("PATH", "/usr/bin:/bin")
			fake := mobileTestSetupReplace(t, home)
			fake.showUserOut = probe.out
			fake.showUserErr = probe.err
			fake.tailnet = mobileTestRunTailnetNew(t, "unreal-agent")
			if _, err := mobileTestSetupRun(t, home, "setup"); err != nil {
				t.Fatalf("setup: %v", err)
			}
			want := []string{showUser}
			if probe.wantLinger {
				want = append(want, "loginctl enable-linger")
			}
			want = append(want,
				"port 8787",
				"tailnet new",
				"tailnet listen",
				"tailnet close",
				"systemctl --user daemon-reload",
				"systemctl --user enable unreal-agent-mobile.service",
				"systemctl --user restart unreal-agent-mobile.service",
			)
			if got := fake.callList(); !slices.Equal(got, want) {
				t.Errorf("calls = %q, want %q", got, want)
			}
			if !mobileTestUnitExists(t, home) {
				t.Error("the unit file was not written")
			}
		})
	}
}

func mobileTestPriorUnit(home string) string {
	return mobileUnitContent(home, "previous", 9876, "/opt/previous:/usr/bin")
}

func mobileTestServiceFixture(home string) (string, string) {
	return mobileUnitPath(home), mobileTestPriorUnit(home)
}

func TestMobileSetupOtherUnitSource(t *testing.T) {
	for _, present := range []bool{false, true} {
		home := mobileTestHome(t)
		if present {
			mobileTestWriteUnitFile(t, home, mobileTestPriorUnit(home))
		}
		fake := mobileTestSetupReplace(t, home)
		fake.systemctlOut["--user show --property=LoadState,ActiveState,FragmentPath "+mobileUnitName] = "LoadState=loaded\nActiveState=active\nFragmentPath=/opt/other.service\n"
		if _, err := mobileTestSetupRun(t, home, "setup"); err == nil {
			t.Fatal("accepted another unit")
		}
		if _, err := mobileTestSetupRun(t, home, "uninstall"); (err != nil) != present {
			t.Fatal("unexpected uninstall result", err)
		}
		if calls := fake.callList(); len(calls) != 0 || mobileTestUnitExists(t, home) != present {
			t.Fatal("modified another service", calls)
		}
	}
}

func TestMobileSetupPreserveCustomEnvironment(t *testing.T) {
	home := mobileTestHome(t)
	fake := mobileTestSetupReplace(t, home)
	fake.tailnet = mobileTestRunTailnetNew(t, "phone")
	t.Setenv("XDG_STATE_HOME", "/custom/old dir")
	t.Setenv("PATH", `/opt/a b/%100/$x/"q"/z\w`)
	if _, err := mobileTestSetupRun(t, home, "setup", "--name", `a$b%c"d\e`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("PATH", "/bin")
	if _, err := mobileTestSetupRun(t, home, "uninstall"); err != nil {
		t.Fatal(err)
	}
}
