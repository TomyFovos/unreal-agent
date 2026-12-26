package operation

import (
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestHumanPermissionRequestRememberShell(t *testing.T) {
	dir := t.TempDir()
	req := func(command string) permission.Request {
		t.Helper()
		spec, err := NewShellSpec(ShellInput{Shell: "/bin/sh", Directory: dir, Command: command}, t.TempDir(), 256)
		if err != nil {
			t.Fatal(err)
		}
		return humanPermissionRequest(Operation{Type: spec.Type, Version: spec.Version, MaxOutputLength: spec.MaxOutputLength, State: spec.State})
	}
	first := req("go test ./...")
	if !first.Privileged || first.RememberKey == "" || first.RememberKey != req("go test ./...").RememberKey {
		t.Fatal("capture directory must not distinguish the same invocation")
	}
	for _, cmd := range []string{"git status", "go test  ./...", "go test\n./...", "go test …", "go test " + strings.Repeat("x", 510)} {
		if req(cmd).RememberKey != "" {
			t.Fatalf("read-only, hidden or clipped subject is reusable: %q", cmd)
		}
	}
}
