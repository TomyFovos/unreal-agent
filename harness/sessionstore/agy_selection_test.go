package sessionstore

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// TestRuntimeSelectionAcceptsTheAntigravityRoute pins that the store accepts an
// agy route with an empty or valid effort because the picker, not the store,
// enforces each model's effort list.
func TestRuntimeSelectionAcceptsTheAntigravityRoute(t *testing.T) {
	for _, effort := range []llm.ReasoningEffort{"", llm.ReasoningEffortMedium} {
		selection := RuntimeSelection{Version: 1, Provider: "antigravity", Model: "gemini-4-neon-high", Name: "Gemini 4 Neon (High)", Effort: effort}
		if err := selection.Validate(); err != nil {
			t.Fatalf("effort %q rejected: %v", effort, err)
		}
	}
	if err := (RuntimeSelection{Version: 1, Provider: "antigravity", Name: "Gemini 4 Neon (High)"}).Validate(); err == nil {
		t.Fatal("antigravity selection without a model accepted")
	}
}
