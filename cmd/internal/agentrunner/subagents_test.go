package agentrunner

import (
	"slices"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// WithCLIRecords appends the CLI record tools to a copy: a caller's Tools
// with spare capacity keeps its own elements unchanged.
func TestWithCLIRecordsCopiesTheToolList(t *testing.T) {
	tools := make([]string, 1, 5)
	tools[0] = tool.BashName
	got := WithCLIRecords(permission.Config{Tools: tools})
	if want := []string{tool.BashName, tool.ClaudeCodeName, tool.CopilotCLIName, tool.AntigravityCLIName}; !slices.Equal(got.Tools, want) {
		t.Fatalf("permission tools = %v, want %v", got.Tools, want)
	}
	for i, name := range tools {
		if name != "" && name != tool.BashName {
			t.Fatalf("caller's tool list changed at %d: %v", i, tools)
		}
	}
	if spare := tools[:cap(tools)][1:]; !slices.Equal(spare, make([]string, len(spare))) {
		t.Fatalf("WithCLIRecords wrote into the caller's spare capacity: %v", tools[:cap(tools)])
	}
	if again := WithCLIRecords(got); !slices.Equal(again.Tools, got.Tools) {
		t.Fatalf("repeated call changed the tool list: %v", again.Tools)
	}
}
