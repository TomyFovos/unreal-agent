package permission

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShellRememberKeyExactInvocation(t *testing.T) {
	dir := t.TempDir()
	const command = "go test ./..."
	// A legitimate command may end with the Go package wildcard.
	key := ShellRememberKey("/bin/sh", dir, command)
	if !validRememberKey(key) || key != ShellRememberKey("/bin/sh", dir, command) {
		t.Fatal("missing or unstable shell digest")
	}
	if key == ShellRememberKey("/bin/sh", t.TempDir(), command) ||
		key == ShellRememberKey("/bin/sh", dir, command+" -count=1") {
		t.Fatal("command or cwd did not affect digest")
	}
	alias := filepath.Join(dir, "another-sh")
	if err := os.Symlink("/bin/sh", alias); err != nil {
		t.Fatal(err)
	}
	if key == ShellRememberKey(alias, dir, command) {
		t.Fatal("argv[0] did not affect digest")
	}
	t.Setenv("BASH_ENV", "different-startup")
	if key == ShellRememberKey("/bin/sh", dir, command) {
		t.Fatal("environment did not affect digest")
	}
	if ShellRememberKey("sh", dir, command) != "" || ShellRememberKey("/bin/sh", ".", command) != "" ||
		ShellRememberKey("/bin/sh", dir, "echo a\nrm something") != "" ||
		ShellRememberKey("/bin/sh", dir, "go test …") != "" {
		t.Fatal("ambiguous invocation is reusable")
	}
}

func TestFileRememberKeyBindsActionAndDirectory(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "one")
	key := FileRememberKey("native", "write", path)
	if !validRememberKey(key) || FileRememberKey("native", "edit", path) != "" {
		t.Fatal("a new file should support write only")
	}
	if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	edit := FileRememberKey("native", "edit", path)
	if !validRememberKey(edit) || edit == key || key != FileRememberKey("native", "write", path) ||
		key == FileRememberKey("another", "write", path) || key == FileRememberKey("native", "write", path+"x") {
		t.Fatal("action, provider or target identity was lost")
	}
	alias := path + "-alias"
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(dir, "dir-alias")
	if err := os.Symlink(dir, aliasDir); err != nil {
		t.Fatal(err)
	}
	for _, unsafe := range []string{"one", dir, alias, filepath.Join(aliasDir, "one"), path + "…", filepath.Join(dir, "missing", "file")} {
		if FileRememberKey("native", "write", unsafe) != "" {
			t.Fatalf("ambiguous target is reusable: %q", unsafe)
		}
	}
	if err := os.Link(path, path+"-hardlink"); err != nil {
		t.Fatal(err)
	}
	if FileRememberKey("native", "edit", path) != "" {
		t.Fatal("multiple hardlinks must not share grants")
	}
}
