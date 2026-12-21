package agyagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
)

// agyTestModelsFixture is the listing in the official agy docs, "Select a
// model, effort, or agent": 22 model rows in agy's own order, then the line
// agy prints when it truncates the list.
const agyTestModelsFixture = `gemini-4-neon-xhigh           Gemini 4 Neon (XHigh)
gemini-4-neon-high            Gemini 4 Neon (High)
gemini-4-neon-medium          Gemini 4 Neon (Medium)
gemini-4-neon-low             Gemini 4 Neon (Low)
gemini-4-carbon-high          Gemini 4 Carbon (High)
gemini-4-carbon-medium        Gemini 4 Carbon (Medium)
gemini-4-carbon-low           Gemini 4 Carbon (Low)
gemini-4-hydrogen-xhigh       Gemini 4 Hydrogen (XHigh)
gemini-4-hydrogen-high        Gemini 4 Hydrogen (High)
gemini-4-hydrogen-medium      Gemini 4 Hydrogen (Medium)
gemini-4-hydrogen-low         Gemini 4 Hydrogen (Low)
gemini-pro-orchestrator-neon  Orchestrator (Neon)
gemini-pro-orchestrator       Orchestrator (Carbon)
gemini-4-argon-high           Gemini 4 Argon (High)
gemini-4-argon-medium         Gemini 4 Argon (Medium)
gemini-3.8-flash-high         Gemini 3.8 Flash (High)
gemini-3.8-flash-medium       Gemini 3.8 Flash (Medium)
gemini-3.7-flash-high         Gemini 3.7 Flash (High)
gemini-3.7-flash-medium       Gemini 3.7 Flash (Medium)
gemini-3.6-flash-high         Gemini 3.6 Flash (High)
gemini-3.6-flash-medium       Gemini 3.6 Flash (Medium)
gemini-3.1-pro-high           Gemini 3.1 Pro (High)
...
`

// agyRecordedModelsFixture is the 20-line `agy models` output recorded in
// acp-check/out/orchestrator-effort-20261216/models.txt.
const agyRecordedModelsFixture = `gemini-4-neon-high	Gemini 4 Neon (High)
gemini-4-neon-xhigh	Gemini 4 Neon (XHigh)
gemini-4-neon-medium	Gemini 4 Neon (Medium)
gemini-4-neon-low	Gemini 4 Neon (Low)
gemini-4-carbon-medium	Gemini 4 Carbon (Medium)
gemini-4-carbon-high	Gemini 4 Carbon (High)
gemini-4-carbon-low	Gemini 4 Carbon (Low)
gemini-4-hydrogen-high	Gemini 4 Hydrogen (High)
gemini-4-hydrogen-xhigh	Gemini 4 Hydrogen (XHigh)
gemini-4-hydrogen-medium	Gemini 4 Hydrogen (Medium)
gemini-4-hydrogen-low	Gemini 4 Hydrogen (Low)
gemini-pro-orchestrator-neon	Orchestrator (Neon)
gemini-pro-orchestrator	Orchestrator (Carbon)
gemini-pro-orchestrator-argon	Orchestrator (Argon)
claude-opus-5-5-low	Claude Opus 5.5 (Low)
claude-opus-5-5-medium	Claude Opus 5.5 (Medium)
claude-opus-5-5-high	Claude Opus 5.5 (High)
claude-sonnet-5-5-low	Claude Sonnet 5.5 (Low)
claude-sonnet-5-5-medium	Claude Sonnet 5.5 (Medium)
claude-sonnet-5-5-high	Claude Sonnet 5.5 (High)
`

type modelExpectation struct {
	id, name      string
	efforts       []llm.ReasoningEffort
	defaultEffort llm.ReasoningEffort
	supports      bool
}

func checkModels(t *testing.T, models []modelcatalog.Model, want []modelExpectation) {
	t.Helper()
	if len(models) != len(want) {
		t.Fatalf("models = %d, want %d: %+v", len(models), len(want), models)
	}
	for i, expected := range want {
		model := models[i]
		if model.ID != expected.id || model.Name != expected.name {
			t.Errorf("model %d = {%q %q}, want {%q %q}", i, model.ID, model.Name, expected.id, expected.name)
		}
		if model.SupportsEffort == nil || *model.SupportsEffort != expected.supports {
			t.Errorf("model %d SupportsEffort = %v, want %t", i, model.SupportsEffort, expected.supports)
			continue
		}
		if !slices.Equal(model.Efforts, expected.efforts) || model.DefaultEffort != expected.defaultEffort {
			t.Errorf("model %d efforts = %v default %q, want %v default %q", i, model.Efforts, model.DefaultEffort, expected.efforts, expected.defaultEffort)
		}
	}
}

func TestParseModelsReadsTheDocsFixture(t *testing.T) {
	models := parseModels(agyTestModelsFixture)
	want := []modelExpectation{
		{"gemini-4-neon", "Gemini 4 Neon", []llm.ReasoningEffort{"low", "medium", "high", "xhigh"}, "high", true},
		{"gemini-4-carbon", "Gemini 4 Carbon", []llm.ReasoningEffort{"low", "medium", "high"}, "high", true},
		{"gemini-4-hydrogen", "Gemini 4 Hydrogen", []llm.ReasoningEffort{"low", "medium", "high", "xhigh"}, "high", true},
		{"gemini-pro-orchestrator-neon", "Orchestrator (Neon)", nil, "", false},
		{"gemini-pro-orchestrator", "Orchestrator (Carbon)", nil, "", false},
		{"gemini-4-argon", "Gemini 4 Argon", []llm.ReasoningEffort{"medium", "high"}, "high", true},
		{"gemini-3.8-flash", "Gemini 3.8 Flash", []llm.ReasoningEffort{"medium", "high"}, "high", true},
		{"gemini-3.7-flash", "Gemini 3.7 Flash", []llm.ReasoningEffort{"medium", "high"}, "high", true},
		{"gemini-3.6-flash", "Gemini 3.6 Flash", []llm.ReasoningEffort{"medium", "high"}, "high", true},
		{"gemini-3.1-pro", "Gemini 3.1 Pro", []llm.ReasoningEffort{"high"}, "high", true},
	}
	checkModels(t, models, want)
	// Lines that name no model: the truncation line, a bare slug, and blanks.
	for _, line := range []string{"...\n", "gemini-3.1-pro-high\n", "\n\n"} {
		if models := parseModels(line); len(models) != 0 {
			t.Errorf("parseModels(%q) = %+v, want no models", line, models)
		}
	}
}

func TestParseModelsReadsTheRecordedListing(t *testing.T) {
	models := parseModels(agyRecordedModelsFixture)
	want := []modelExpectation{
		{"gemini-4-neon", "Gemini 4 Neon", []llm.ReasoningEffort{"low", "medium", "high", "xhigh"}, "high", true},
		{"gemini-4-carbon", "Gemini 4 Carbon", []llm.ReasoningEffort{"low", "medium", "high"}, "high", true},
		{"gemini-4-hydrogen", "Gemini 4 Hydrogen", []llm.ReasoningEffort{"low", "medium", "high", "xhigh"}, "high", true},
		{"gemini-pro-orchestrator-neon", "Orchestrator (Neon)", nil, "", false},
		{"gemini-pro-orchestrator", "Orchestrator (Carbon)", nil, "", false},
		{"gemini-pro-orchestrator-argon", "Orchestrator (Argon)", nil, "", false},
		{"claude-opus-5-5", "Claude Opus 5.5", []llm.ReasoningEffort{"low", "medium", "high"}, "high", true},
		{"claude-sonnet-5-5", "Claude Sonnet 5.5", []llm.ReasoningEffort{"low", "medium", "high"}, "high", true},
	}
	checkModels(t, models, want)
}

func TestParseModelsDefaultEffortFallsBackToHighestListed(t *testing.T) {
	models := parseModels(`m-xhigh-xhigh	M Xhigh (XHigh)
m-xhigh-low	M Xhigh (Low)
m-medium-medium	M Medium (Medium)
m-medium-low	M Medium (Low)
m-low-low	M Low (Low)
`)
	checkModels(t, models, []modelExpectation{
		{"m-xhigh", "M Xhigh", []llm.ReasoningEffort{"low", "xhigh"}, "xhigh", true},
		{"m-medium", "M Medium", []llm.ReasoningEffort{"low", "medium"}, "medium", true},
		{"m-low", "M Low", []llm.ReasoningEffort{"low"}, "low", true},
	})
}

func TestParseModelsKeepsUnknownShapesSingle(t *testing.T) {
	models := parseModels(`g-high	G (High)
g-low	G (Low)
slug-only-high	Slug Only
label-only-low	Label Only (High)
mismatch-high	Mismatch (Medium)
plain	Plain (High)
`)
	checkModels(t, models, []modelExpectation{
		{"g", "G", []llm.ReasoningEffort{"low", "high"}, "high", true},
		{"slug-only-high", "Slug Only", nil, "", false},
		{"label-only-low", "Label Only (High)", nil, "", false},
		{"mismatch-high", "Mismatch (Medium)", nil, "", false},
		{"plain", "Plain (High)", nil, "", false},
	})
}

func TestDiscoverModels(t *testing.T) {
	binary := agyTestCLI(t, "cat <<'EOF'\n"+agyTestModelsFixture+"EOF\n")
	catalog, err := Discover(context.Background(), binary, nil)
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Source != "agy models" || !catalog.Available || !catalog.Authoritative || catalog.FetchedAt.IsZero() || catalog.Problem != "" {
		t.Fatalf("catalog = %+v", catalog)
	}
	if len(catalog.Models) != 10 {
		t.Fatalf("models = %d, want 10: %+v", len(catalog.Models), catalog.Models)
	}
	if first := catalog.Models[0]; first.ID != "gemini-4-neon" || first.Name != "Gemini 4 Neon" || !slices.Equal(first.Efforts, []llm.ReasoningEffort{"low", "medium", "high", "xhigh"}) || first.DefaultEffort != "high" || first.SupportsEffort == nil || !*first.SupportsEffort {
		t.Fatalf("first model = %+v", first)
	}
	if last := catalog.Models[9]; last.ID != "gemini-3.1-pro" || last.Name != "Gemini 3.1 Pro" || !slices.Equal(last.Efforts, []llm.ReasoningEffort{"high"}) || last.DefaultEffort != "high" || last.SupportsEffort == nil || !*last.SupportsEffort {
		t.Fatalf("last model = %+v", last)
	}
	for _, model := range catalog.Models {
		if model.ID == "..." || model.SupportsEffort == nil {
			t.Fatalf("model = %+v, want a named model with a SupportsEffort flag", model)
		}
		if model.ID == "gemini-pro-orchestrator-neon" || model.ID == "gemini-pro-orchestrator" {
			if *model.SupportsEffort || len(model.Efforts) != 0 || model.DefaultEffort != "" {
				t.Fatalf("orchestrator model = %+v, want no effort axis", model)
			}
			continue
		}
		if !*model.SupportsEffort || len(model.Efforts) == 0 || !slices.Contains(model.Efforts, model.DefaultEffort) {
			t.Fatalf("grouped model = %+v, want listed efforts and default", model)
		}
	}
}

func TestDiscoverEmptyListing(t *testing.T) {
	catalog, err := Discover(context.Background(), agyTestCLI(t, "exit 0\n"), func() []string { return os.Environ() })
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Available || len(catalog.Models) != 0 || catalog.Problem != "agy listed no models" {
		t.Fatalf("catalog = %+v", catalog)
	}
	if catalog.Source != "agy models" || !catalog.Authoritative {
		t.Fatalf("catalog = %+v", catalog)
	}
}

func TestDiscoverSignIn(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"stdout", "cat <<'EOF'\nPlease sign in to view available models.\nEOF\n"},
		{"stderr", "echo 'Please sign in to view available models.' >&2\nexit 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := Discover(context.Background(), agyTestCLI(t, tc.script), nil)
			if catalog.Available {
				t.Fatalf("catalog = %+v, want unavailable", catalog)
			}
			var agyErr *Error
			if !errors.As(err, &agyErr) || agyErr.Code != "external_reauth_required" {
				t.Fatalf("err = %v, want external_reauth_required", err)
			}
			var credentialErr *credential.Error
			if !errors.As(err, &credentialErr) || credentialErr.Code != "external_reauth_required" {
				t.Fatalf("err = %v, want a credential error", err)
			}
		})
	}
}

func TestDiscoverCatalogUnavailable(t *testing.T) {
	for _, tc := range []struct{ name, script, wantMessage string }{
		{"stderr last line", "echo 'Warning: something'\necho 'failed to read config' >&2\nexit 1\n", "failed to read config"},
		{"no stderr", "exit 2\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := Discover(context.Background(), agyTestCLI(t, tc.script), nil)
			if catalog.Available {
				t.Fatalf("catalog = %+v, want unavailable", catalog)
			}
			var agyErr *Error
			if !errors.As(err, &agyErr) || agyErr.Code != "catalog_unavailable" || agyErr.Message != tc.wantMessage {
				t.Fatalf("err = %v, want catalog_unavailable with message %q", err, tc.wantMessage)
			}
			var credentialErr *credential.Error
			if errors.As(err, &credentialErr) {
				t.Fatalf("err = %v, want no credential error", err)
			}
		})
	}
}

func TestDiscoverMissingCLI(t *testing.T) {
	_, err := Discover(context.Background(), filepath.Join(t.TempDir(), "agy"), nil)
	var agyErr *Error
	if !errors.As(err, &agyErr) || agyErr.Code != "cli_missing" || agyErr.Message == "" {
		t.Fatalf("err = %v, want cli_missing with agy's reason", err)
	}
}

// agyTestCLI writes a stand-in agy that runs script.
func agyTestCLI(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}
