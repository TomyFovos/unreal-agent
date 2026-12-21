package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestAgyCatalogPickerOffersEffortStepForGroupedModel(t *testing.T) {
	yes, no := true, false
	catalog := modelcatalog.Catalog{
		Available:     true,
		Authoritative: true,
		Source:        "agy models",
		Models: []modelcatalog.Model{
			{
				ID:             "gemini-4-neon",
				Name:           "Gemini 4 Neon",
				Efforts:        []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh, llm.ReasoningEffortXHigh},
				DefaultEffort:  llm.ReasoningEffortHigh,
				SupportsEffort: &yes,
			},
			{
				ID:             "gemini-pro-orchestrator",
				Name:           "Orchestrator (Carbon)",
				SupportsEffort: &no,
			},
		},
	}
	current := &sessionstore.RuntimeSelection{Version: 1, Provider: "antigravity", Model: "gemini-pro-orchestrator", Name: "Orchestrator (Carbon)"}
	p := modelPicker(catalog, current)
	if want := []string{"Gemini 4 Neon", "Orchestrator (Carbon)"}; !slices.Equal(p.Options, want) || p.Selection != 1 {
		t.Fatalf("model picker = %+v, want options %q selection 1", p, want)
	}

	p.Selection = 0
	effort := p.effort(current)
	if want := []string{"low", "medium", "high", "xhigh"}; effort.Kind != "effort" || effort.Title != "Gemini 4 Neon · Reasoning effort" || !slices.Equal(effort.Options, want) || effort.Selection != 2 || effort.selectedEffort() != llm.ReasoningEffortHigh {
		t.Fatalf("grouped effort picker = %+v, selected effort %q; want options %q selection 2", effort, effort.selectedEffort(), want)
	}

	p.Selection = 1
	effort = p.effort(current)
	if len(effort.Options) != 1 || !strings.Contains(effort.Options[0], "No effort parameter") || effort.selectedEffort() != "" {
		t.Fatalf("orchestrator effort picker = %+v, selected effort %q", effort, effort.selectedEffort())
	}
}
