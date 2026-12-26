package claudeagent

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeRememberOnlyOneKnownFile(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "one.txt")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	key := func(name, file string) string {
		t.Helper()
		input, err := json.Marshal(fields{FilePath: file})
		if err != nil {
			t.Fatal(err)
		}
		_, scope := approvalSubject(name, input)
		return fileRememberKey(name, input, scope)
	}
	write, edit := key("Write", path), key("Edit", path)
	if write == "" || edit == "" || write == edit || write != key("Write", path) {
		t.Fatal("a single-file operation should be reusable only for the same action")
	}
	if key("Write", "relative") != "" || key("Write", path+strings.Repeat("x", 512)) != "" {
		t.Fatal("relative or clipped file can be remembered")
	}
	for _, name := range []string{"Bash", "PowerShell", "MultiEdit", "NotebookEdit", "Other"} {
		if key(name, path) != "" {
			t.Fatalf("reusable grant for %s", name)
		}
	}
}
