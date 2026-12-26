//go:build linux || darwin

package tui

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Only synthetic executables run here. No account, real CLI or port is used.
func TestRemoteLoginOfficialCLI(t *testing.T) {
	mock := filepath.Join(t.TempDir(), "login-probe")
	if err := os.WriteFile(mock, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "SBX_CRED_OPENAI_MODE", "SANDBOX_EGRESS_PROXY"} {
		t.Setenv(k, "")
	}
	for _, tc := range []struct {
		id, env, bridge, want string
	}{
		{"codex", "", "", "login"},
		{"copilot", "", "", "login"},
		{"claude", "", "", "auth login"},
		{"codex", "SSH_CONNECTION", "", "login --device-auth"},
		{"codex", "SSH_CLIENT", "", "login --device-auth"},
		{"copilot", "SSH_TTY", "", "login --device-code"},
		{"codex", "SBX_CRED_OPENAI_MODE", "", "login --device-auth"},
		{"copilot", "SANDBOX_EGRESS_PROXY", "", "login --device-code"},
		{"claude", "SSH_CONNECTION", "", "auth login"},
		{"codex", "", "connected", "login"},
		{"codex", "SSH_CONNECTION", "connected", "login"},
		{"codex", "", "busy", "login --device-auth"},
		{"codex", "SSH_TTY", "busy", "login --device-auth"},
		{"copilot", "", "connected", "login --device-code"},
		{"claude", "", "connected", "auth login"},
	} {
		t.Run(tc.id+"/"+tc.env+"/"+tc.bridge, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv(tc.env, "present")
			}
			name, args, err := loginCommand(tc.id)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), mock, args...)
			starts, ends := 0, 0
			var forward loginForward
			if tc.bridge != "" {
				forward = func(ctx context.Context, provider string) (func(), bool) {
					if provider != "codex" || ctx.Err() != nil || cmd.Process != nil {
						t.Fatalf("unexpected callback for %q", provider)
					}
					starts++
					return func() {
						ends++
						if cmd.ProcessState == nil || !cmd.ProcessState.Success() {
							t.Error("released before CLI finished")
						}
					}, tc.bridge == "connected"
				}
			}
			if err := runLoginProcess(t.Context(), name, cmd, forward); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(cmd.Args[1:], " "); got != tc.want {
				t.Fatalf("args %q; want %q", got, tc.want)
			}
			want := 0
			if name == "codex" && forward != nil {
				want = 1
			}
			if starts != want || ends != want {
				t.Fatalf("forward calls %d, cleanup calls %d, want %d", starts, ends, want)
			}
		})
	}
}

func TestRemoteLoginReleasesCallbackOnFailure(t *testing.T) {
	for _, tc := range []string{"cancel-before", "cancel-during", "exec-failure", "cli-exit"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			mock := filepath.Join(t.TempDir(), "login-probe")
			if tc != "exec-failure" {
				if err := os.WriteFile(mock, []byte("#!/bin/sh\nexit 2\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(ctx, mock, "login")
			if tc == "cancel-before" {
				cancel()
			}
			starts, ends := 0, 0
			err := runLoginProcess(ctx, "codex", cmd, func(context.Context, string) (func(), bool) {
				starts++
				if tc == "cancel-during" {
					cancel()
				}
				return func() { ends++ }, true
			})
			if err == nil {
				t.Fatal("failed login succeeded")
			}
			want := 1
			if tc == "cancel-before" {
				want = 0
			}
			if starts != want || ends != want {
				t.Fatalf("forward calls %d, cleanup calls %d, want %d", starts, ends, want)
			}
			if strings.HasPrefix(tc, "cancel-") && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

// Exercise the real desktop socket and a synthetic CLI together. A stale
// acknowledgement cannot authorize a different request, even on reconnect.
func TestRemoteLoginBridge(t *testing.T) {
	tmp := t.TempDir()
	mock := filepath.Join(tmp, "probe")
	if err := os.WriteFile(mock, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, reply := range []string{"login-ready", "login-unavailable", "disconnect"} {
		t.Run(reply, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			sock := filepath.Join(tmp, "s")
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			client := startDesktop(sock)
			if client == nil || !desktopConnected() {
				t.Fatal("failed to connect desktop")
			}
			defer client.close()
			conn, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			input := bufio.NewReader(conn)
			read := func() desktopMessage {
				t.Helper()
				line, err := input.ReadBytes('\n')
				if err != nil {
					t.Fatal(err)
				}
				var msg desktopMessage
				if err := json.Unmarshal(line, &msg); err != nil {
					t.Fatal(err)
				}
				return msg
			}
			cmd := exec.CommandContext(ctx, mock, "login")
			done := make(chan error, 1)
			go func() { done <- runLoginProcess(ctx, "codex", cmd, beginDesktopLogin) }()
			request := read()
			if request.Type != "login" || request.Value != "codex" || request.ID == "" {
				t.Fatal(request)
			}
			if reply == "disconnect" {
				conn.Close()
			} else {
				for _, ack := range []desktopMessage{
					{Type: "login-ready", ID: "unrelated"},
					{Type: reply, ID: request.ID},
				} {
					b, err := json.Marshal(ack)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := conn.Write(append(b, '\n')); err != nil {
						t.Fatal(err)
					}
				}
				if end := read(); end.Type != "login-end" || end.ID != request.ID {
					t.Fatal(end)
				}
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			want := "login"
			if reply != "login-ready" {
				want += " --device-auth"
			}
			if got := strings.Join(cmd.Args[1:], " "); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}
