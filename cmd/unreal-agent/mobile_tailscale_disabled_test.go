//go:build (linux || darwin) && disable_tailscale

package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestMobileWithoutTailnet(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, args := range [][]string{{"setup"}, {"--port", "0", "--tailscale", "test"}} {
		if err := runMobile(t.Context(), args, io.Discard); err == nil || !strings.Contains(err.Error(), mobileNoTailnet) {
			t.Fatalf("args %v: %v", args, err)
		}
	}
	for _, service := range []string{"/.config/systemd/user", "/Library/LaunchAgents"} {
		if _, err := os.Stat(home + service); !os.IsNotExist(err) {
			t.Fatal("created a service")
		}
	}
}
