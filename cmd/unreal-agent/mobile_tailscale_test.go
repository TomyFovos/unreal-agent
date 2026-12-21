//go:build (linux || darwin) && !disable_tailscale

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests of this file build the real mobileTailnet of 3.2, so the only
// Listen they call is the one that the directory check refuses before any
// tailnet is touched. None of them joins a real tailnet.
//
// T2: --tailscale name reaches newMobileTailnet, and the tsnet.Server of the
// real assembly carries the values of the 3.2 table.
// T3: the tailscale directory is created 0700, and a directory of another
// owner, a directory that is not 0700, or a symlink is refused.

// mobileTestTailnetDirectory is the tailscale directory under home (3.2).
func mobileTestTailnetDirectory(home string) string {
	return filepath.Join(home, ".local", "state", "unreal-agent-mobile", "tailscale")
}

// mobileTestTailnetBuild builds the real tailnet of home and returns its
// tsnet.Server holder (3.2).
func mobileTestTailnetBuild(t *testing.T, home, name string, output io.Writer) *mobileTsnet {
	t.Helper()
	tailnet, err := newMobileTailnet(home, name, output)
	if err != nil {
		t.Fatalf("newMobileTailnet(%q, %q): %v", home, name, err)
	}
	real, ok := tailnet.(*mobileTsnet)
	if !ok {
		t.Fatalf("newMobileTailnet returned %T, want the real *mobileTsnet", tailnet)
	}
	return real
}

// mobileTestTailnetRefused expects the directory check of 3.2 to refuse the
// tailscale directory of home and returns the error.
func mobileTestTailnetRefused(t *testing.T, home string) error {
	t.Helper()
	tailnet, err := newMobileTailnet(home, "phone", io.Discard)
	if err == nil {
		t.Fatalf("newMobileTailnet accepted %s, want it refused", mobileTestTailnetDirectory(home))
	}
	if tailnet != nil {
		t.Fatalf("newMobileTailnet returned a tailnet with the error %v, want nil", err)
	}
	return err
}

// mobileTestTailnetMakeDirectory creates the tailscale directory of home and
// its parents (3.2).
func mobileTestTailnetMakeDirectory(t *testing.T, home string) string {
	t.Helper()
	directory := mobileTestTailnetDirectory(home)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatalf("creating %s: %v", directory, err)
	}
	return directory
}

// T2: the name and home of --tailscale name reach the tsnet.Server of the real
// assembly, and its items are the 3.2 table (3.2).
func TestMobileTailscaleT2BuildsTheServerOf32(t *testing.T) {
	home := mobileTestHome(t)
	var output bytes.Buffer
	real := mobileTestTailnetBuild(t, home, "phone", &output)
	server := real.server

	if server.Hostname != "phone" {
		t.Errorf("Hostname = %q, want %q", server.Hostname, "phone")
	}
	if want := mobileTestTailnetDirectory(home); server.Dir != want {
		t.Errorf("Dir = %q, want %q", server.Dir, want)
	}
	if server.Ephemeral {
		t.Error("Ephemeral = true, want false so that the device and its URL stay across restarts")
	}
	if server.AuthKey != "" {
		t.Errorf("AuthKey = %q, want empty so that tsnet reads TS_AUTHKEY itself", server.AuthKey)
	}
	if server.Logf != nil {
		t.Error("Logf is set, want the verbose backend logs discarded")
	}
	if server.UserLogf == nil {
		t.Fatal("UserLogf is unset, want the output of the bridge")
	}
	// The login URL of the first login goes through UserLogf (3.2).
	server.UserLogf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", "https://login.tailscale.com/a/1234")
	want := "tailscale: To start this tsnet server, restart with TS_AUTHKEY set, or go to: https://login.tailscale.com/a/1234\n"
	if output.String() != want {
		t.Errorf("UserLogf wrote %q, want %q", output.String(), want)
	}
	// 3.2.1: A, A, B, A writes A, B, A; the same line in a row is written once
	// and a different line is written.
	output.Reset()
	login := func(url string) {
		server.UserLogf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", url)
	}
	login("https://login.tailscale.com/a/5678")
	login("https://login.tailscale.com/a/5678")
	login("https://login.tailscale.com/a/9012")
	login("https://login.tailscale.com/a/5678")
	want = "tailscale: To start this tsnet server, restart with TS_AUTHKEY set, or go to: https://login.tailscale.com/a/5678\n" +
		"tailscale: To start this tsnet server, restart with TS_AUTHKEY set, or go to: https://login.tailscale.com/a/9012\n" +
		"tailscale: To start this tsnet server, restart with TS_AUTHKEY set, or go to: https://login.tailscale.com/a/5678\n"
	if output.String() != want {
		t.Errorf("UserLogf wrote %q, want %q", output.String(), want)
	}
}

// T2: the bridge reads TS_AUTHKEY nowhere, so a key in the environment reaches
// neither the server nor the output (3.2, 3.5).
func TestMobileTailscaleT2LeavesTSAuthKeyToTsnet(t *testing.T) {
	t.Setenv("TS_AUTHKEY", "tskey-test-placeholder")
	home := mobileTestHome(t)
	var output bytes.Buffer
	real := mobileTestTailnetBuild(t, home, "phone", &output)
	if real.server.AuthKey != "" {
		t.Errorf("AuthKey = %q, want empty so that tsnet reads TS_AUTHKEY itself", real.server.AuthKey)
	}
	if strings.Contains(output.String(), "tskey-test-placeholder") {
		t.Errorf("the output holds TS_AUTHKEY: %q", output.String())
	}
}

// T3: building the tailnet creates the tailscale directory 0700 (3.2).
func TestMobileTailscaleT3CreatesTheTailscaleDirectory(t *testing.T) {
	home := mobileTestHome(t)
	mobileTestTailnetBuild(t, home, "phone", io.Discard)
	directory := mobileTestTailnetDirectory(home)

	info, err := os.Lstat(directory)
	if err != nil {
		t.Fatalf("Lstat of %s: %v", directory, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("%s mode = %v, want a directory that is not a symlink", directory, info.Mode())
	}
	if perm := info.Mode().Perm(); perm != 0700 {
		t.Errorf("%s mode = %v, want 0700", directory, info.Mode())
	}
}

// T3: a tailscale directory that is not 0700 is refused (3.2).
func TestMobileTailscaleT3RefusesADirectoryThatIsNot0700(t *testing.T) {
	home := mobileTestHome(t)
	directory := mobileTestTailnetMakeDirectory(t, home)
	if err := os.Chmod(directory, 0755); err != nil {
		t.Fatalf("changing the mode of %s: %v", directory, err)
	}
	if err := mobileTestTailnetRefused(t, home); !strings.Contains(err.Error(), "0700") {
		t.Errorf("error = %v, want the directory check of 3.2", err)
	}
}

// T3: a tailscale directory that is a symlink is refused (3.2).
func TestMobileTailscaleT3RefusesASymlink(t *testing.T) {
	home := mobileTestHome(t)
	target := filepath.Join(home, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatalf("creating the symlink target: %v", err)
	}
	directory := mobileTestTailnetDirectory(home)
	if err := os.MkdirAll(filepath.Dir(directory), 0700); err != nil {
		t.Fatalf("creating the state directory: %v", err)
	}
	if err := os.Symlink(target, directory); err != nil {
		t.Fatalf("writing the symlink: %v", err)
	}
	mobileTestTailnetRefused(t, home)
	if info, err := os.Lstat(target); err != nil || !info.IsDir() {
		t.Fatalf("the symlink target is gone: %v", err)
	}
}

// T3: a tailscale directory that belongs to another user is refused (3.2).
// Changing the owner needs root, so the test skips otherwise.
func TestMobileTailscaleT3RefusesAnotherOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing the owner of the tailscale directory needs root")
	}
	home := mobileTestHome(t)
	directory := mobileTestTailnetMakeDirectory(t, home)
	if err := os.Chown(directory, 1, 1); err != nil {
		t.Fatalf("changing the owner of %s: %v", directory, err)
	}
	if err := mobileTestTailnetRefused(t, home); !strings.Contains(err.Error(), "current user") {
		t.Errorf("error = %v, want the directory check of 3.2", err)
	}
}

// T3: Listen checks the directory again before the join, so a directory that is
// not 0700 stops it before any tailnet call (3.2).
func TestMobileTailscaleT3ListenChecksTheDirectoryAgain(t *testing.T) {
	home := mobileTestHome(t)
	tailnet := mobileTestTailnetBuild(t, home, "phone", io.Discard)
	directory := mobileTestTailnetDirectory(home)
	if err := os.Chmod(directory, 0755); err != nil {
		t.Fatalf("changing the mode of %s: %v", directory, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	listener, url, err := tailnet.Listen(ctx)
	if err == nil {
		if listener != nil {
			_ = listener.Close()
		}
		_ = tailnet.Close()
		t.Fatal("Listen joined the tailnet with a directory that is not 0700")
	}
	if !strings.Contains(err.Error(), "0700") {
		t.Fatalf("Listen = %v, want the directory check of 3.2 before the join", err)
	}
	if listener != nil || url != "" {
		t.Errorf("Listen returned a listener %v and the URL %q with the error, want neither", listener, url)
	}
}
