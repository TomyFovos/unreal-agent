package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// copilotRouteProviders is /model's connection list with the Copilot CLI route
// a background search closed: the row carries the closed reason and no catalog,
// and the Codex route is the one the Session records.
func copilotRouteProviders() []modelcatalog.Provider {
	return []modelcatalog.Provider{
		{ID: "openai-codex", Name: "OpenAI Codex", Availability: "available", Tools: true,
			Catalog: modelcatalog.Catalog{Available: true, Authoritative: true,
				Models: []modelcatalog.Model{{ID: "gpt", Name: "GPT", Efforts: []llm.ReasoningEffort{"high"}, DefaultEffort: "high"}}}},
		{ID: "github-copilot", Name: "github-copilot", Availability: "auth required", Reason: modelcatalog.AuthRequired},
	}
}

// /model lists the Copilot CLI route with its closed reason and the fix even
// though it cannot be picked, and picking it changes neither the connection nor
// the model: the request fails and the recorded selection stays (U21, U32).
func TestModelPickerShowsWhyCopilotIsUnavailable(t *testing.T) {
	f := newFake()
	f.view.Session.Session.ID = "s"
	f.view.History.Items = []host.HistoryItem{{Sequence: 1, Kind: sessionstore.ItemHostRecord,
		Data: sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"openai-codex","model":{"id":"gpt"}},"ReasoningEffort":"high"}`)}}}
	keys := make(chan Key, 16)
	out := &screenObserver{}
	chosen := make(chan sessionstore.RuntimeSelection, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true}, Size: func() (int, int) { return 170, 28 },
			ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) { return copilotRouteProviders(), nil },
			ProviderCatalog: func(_ context.Context, id string, _ bool) (modelcatalog.Catalog, error) {
				if id != "github-copilot" {
					t.Errorf("unexpected catalog read for %q", id)
				}
				return modelcatalog.Catalog{}, errors.New("provider_unavailable")
			},
			SelectModel: func(_ context.Context, _ string, _ uint64, s sessionstore.RuntimeSelection) error {
				chosen <- s
				return nil
			}})
	}()
	t.Cleanup(func() {
		defer cancel()
		keys <- Key{Name: "detach"}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("the TUI did not detach")
		}
	})
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })
	keys <- Key{Text: "/model"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "Provider") && strings.Contains(out.text(), "OpenAI Codex")
	})
	// The unusable route is a row with its state and the fix, not a blank.
	for _, want := range []string{"github-copilot", "要ログイン", "copilot を起動して /login でログインしてください"} {
		if !strings.Contains(out.text(), want) {
			t.Fatalf("/model's Copilot row lacks %q:\n%s", want, out.text())
		}
	}
	// Picking it cannot bind it: the catalog read fails and no selection is sent.
	keys <- Key{Name: "down"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "接続先を利用できません") })
	select {
	case s := <-chosen:
		t.Fatalf("an unusable route was selected: %+v", s)
	case <-time.After(100 * time.Millisecond):
	}
	// The row is still there to read, and the Session still records the route
	// it had.
	if !strings.Contains(out.text(), "copilot を起動して /login でログインしてください") {
		t.Fatalf("the reason went away after the failed pick:\n%s", out.text())
	}
	if s := f.view.Session.Session.ID; s != "s" {
		t.Fatalf("the Session changed: %q", s)
	}
}
