package agyagent

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
)

func TestAgyRememberOnlyOneKnownFile(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "one.txt")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(map[string]string{"Path": path})
	if err != nil {
		t.Fatal(err)
	}
	params := permissionParamsFor("one", "write_file", "edit", string(input))
	write, _ := approvalRequest(params)
	params.ToolCall.Name = "edit_file"
	edit, _ := approvalRequest(params)
	if write.RememberKey == "" || edit.RememberKey == "" || write.RememberKey == edit.RememberKey {
		t.Fatal("missing or ambiguous file digest")
	}
	for _, kind := range []string{"move", "delete", "other"} {
		params.ToolCall.Kind = kind
		if r, _ := approvalRequest(params); r.RememberKey != "" {
			t.Fatalf("unexpected grant for %s", kind)
		}
	}
	params.ToolCall.Kind = "edit"
	params.ToolCall.Locations = []toolLocation{{Path: path}, {Path: path + "-other"}}
	if r, _ := approvalRequest(params); r.RememberKey != "" {
		t.Fatal("multi-file operation can be remembered")
	}
	cmd := permissionParamsFor("cmd", "run_command", "execute", `{"CommandLine":"go test ./..."}`)
	if r, _ := approvalRequest(cmd); r.RememberKey != "" || !r.Privileged {
		t.Fatal("incomplete execution context should require a one-off decision")
	}
}
