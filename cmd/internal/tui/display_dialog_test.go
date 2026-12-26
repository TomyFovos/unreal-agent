package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

type displayRig struct {
	*displayDialog
	read chan displayUpdate
}

func startDisplay(t *testing.T, c Config, s Snapshot) *displayRig {
	t.Helper()
	updates := make(chan displayUpdate)
	e := newDisplayDialog(t.Context(), c, &displayState{}, s, updates)
	t.Cleanup(e.cancel)
	return &displayRig{e, updates}
}

func (r *displayRig) press(keys ...string) {
	for _, k := range keys {
		r.key(Key{Name: k}, 160, true, 32)
	}
}
func (r *displayRig) paste(s string) {
	r.key(Key{Text: s, Paste: true}, 160, true, 32)
}

func TestDisplayDialogLabels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "display.json")
	providers := []modelcatalog.Provider{
		{ID: "github-copilot", Name: "GitHub Copilot", Catalog: modelcatalog.Catalog{Models: []modelcatalog.Model{{ID: "one", Name: "One"}, {ID: "two", Name: "Two"}}}},
		{ID: "compat", Name: "Other", Catalog: modelcatalog.Catalog{Models: []modelcatalog.Model{{ID: "one", Name: "One"}}}},
	}
	c := Config{DisplayFile: path, ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) { return providers, nil }}
	r := startDisplay(t, c, Snapshot{Selection: &sessionstore.RuntimeSelection{Provider: "github-copilot", Model: "one", Name: "One"}})
	r.press("enter")
	r.accept(<-r.read)
	if len(r.picker.Options) != 2 || !strings.Contains(r.picker.Options[0], "GitHub Copilot、Other") {
		t.Fatal(r.picker)
	}
	r.press("enter")
	r.paste("Neon 開発")
	if !strings.Contains(strings.Join(r.picker.Footer, "/"), "Neon 開発") || r.state.name("one") != "" {
		t.Fatal("preview must not save", r.picker)
	}
	r.press("enter")
	if got := loadDisplay(path).name("one"); got != "Neon 開発" {
		t.Fatal(got)
	}
	// The same editor can be cancelled or reset explicitly. A typed empty
	// name does not implicitly clear the current mapping.
	r.press("enter", "backspace", "enter")
	if r.page != "name" || loadDisplay(path).name("one") != "Neon 開発" {
		t.Fatal("blank input cleared alias")
	}
	r.paste(strings.Repeat("あ", 33))
	r.press("enter")
	if !strings.Contains(r.message, "32") {
		t.Fatal(r.picker)
	}
	r.press("escape", "enter", "down", "enter")
	if got := loadDisplay(path).name("one"); got != "" {
		t.Fatal("reset", got)
	}
	r.press("escape", "down", "enter", "enter")
	r.paste("[GC]")
	r.press("enter")
	if got := loadDisplay(path).routeMark("github-copilot"); got != "[GC]" {
		t.Fatal("route mark", got)
	}
	r.press("enter", "down", "enter")
	if got := loadDisplay(path).routeMark("github-copilot"); got != "" {
		t.Fatal("reset mark", got)
	}
}

func TestDisplayDialogFetchesAllOnNamesPage(t *testing.T) {
	fetched := make(chan string, 1)
	r := startDisplay(t, Config{
		ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) {
			return []modelcatalog.Provider{
				{ID: "api", Name: "Example", Availability: "available"},
				{ID: "local", Name: "Local", Catalog: modelcatalog.Catalog{Models: []modelcatalog.Model{{ID: "local-model"}}}},
			}, nil
		},
		ProviderCatalog: func(_ context.Context, id string, refresh bool) (modelcatalog.Catalog, error) {
			if refresh {
				return modelcatalog.Catalog{}, errors.New("unexpected refresh")
			}
			fetched <- id
			return modelcatalog.Catalog{Available: true, Models: []modelcatalog.Model{{ID: "api-model"}}}, nil
		},
	}, Snapshot{})
	r.press("enter")
	r.accept(<-r.read)
	if len(r.picker.Options) != 1 || !strings.Contains(r.picker.Options[0], "local-model") {
		t.Fatal(r.picker)
	}
	r.accept(<-r.read)
	if r.picker.Selection != 1 || !strings.Contains(r.picker.Options[1], "local-model") || len(fetched) != 1 || <-fetched != "api" || !strings.Contains(r.picker.Options[0], "api-model") {
		t.Fatal(r.picker)
	}
	r.press("up", "enter")
	r.paste("開発")
	r.press("enter")
	if r.state.name("api-model") != "開発" || !strings.Contains(r.message, "今回だけ") {
		t.Fatal(r.message)
	}
}

func TestDisplayDialogLayout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "display.json")
	r := startDisplay(t, Config{DisplayFile: path}, Snapshot{})
	r.state.config.ModelNames = map[string]string{"one": "KEEP"}
	r.press("down", "down", "enter", "down", "down", "right")
	if r.input.Text() != "50" || r.state.config.WorkPaneColumns != 0 {
		t.Fatal(r.input.Text(), r.state.config)
	}
	r.press("escape")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview changed disk", err)
	}
	r.press("enter")
	r.paste("201")
	r.press("enter")
	if r.page != "columns" || !strings.Contains(r.message, "200") {
		t.Fatal(r.message)
	}
	r.press("selectall")
	r.paste("56")
	r.press("enter")
	if loadDisplay(path).config.WorkPaneColumns != 56 {
		t.Fatal(loadDisplay(path))
	}
	r.press("up", "right", "enter")
	if d := loadDisplay(path).config; d.autoPart() != "chat" || d.GapColumns == nil || *d.GapColumns != 10 {
		t.Fatal(d)
	}
	r.press("down", "enter", "down", "enter")
	if d := loadDisplay(path).config; d.autoPart() != "work" {
		t.Fatal(d)
	}
	r.press("end", "enter", "down", "enter")
	if d := loadDisplay(path).config; d.autoPart() != "gap" || d.GapColumns != nil || d.ChatColumns != 0 || d.WorkPaneColumns != 0 || d.ModelNames["one"] != "KEEP" {
		t.Fatal("reset", d)
	}
}

func TestDisplayDialogRejectedSaveAndOffline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "display.json")
	if err := os.WriteFile(path, []byte("not valid"), 0600); err != nil {
		t.Fatal(err)
	}
	r := startDisplay(t, Config{DisplayFile: path}, Snapshot{Selection: &sessionstore.RuntimeSelection{Provider: "login-required", Model: "login-required"}})
	*r.state = loadDisplay(path)
	r.state.config.ModelNames = map[string]string{"historic": "old"}
	r.press("enter")
	if len(r.picker.Options) != 1 || !strings.Contains(r.picker.Options[0], "historic") {
		t.Fatal(r.picker)
	}
	r.press("enter")
	r.paste("new")
	r.press("enter")
	if !strings.Contains(r.message, "保存できません") || r.state.name("historic") != "old" {
		t.Fatal(r.picker)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "not valid" {
		t.Fatal(string(raw), err)
	}
}

func TestDisplayDialogRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "display.json")
	theme := Theme{Plain: true}
	keys := make(chan Key, 64)
	out := &screenObserver{}
	done := make(chan error, 1)
	fake := newFake()
	go func() {
		done <- Run(t.Context(), Config{Client: fake, ID: "s", Keys: keys, Output: out, Theme: &theme, DisplayFile: path, Size: func() (int, int) { return 100, 25 },
			ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) {
				return []modelcatalog.Provider{{ID: "p", Name: "Desk", Catalog: modelcatalog.Catalog{Models: []modelcatalog.Model{{ID: "test-target", Name: "Fixture"}}}}}, nil
			}})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })
	keys <- Key{Text: "/display"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "モデルの表示名") })
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "Fixture") })
	keys <- Key{Name: "end"}
	keys <- Key{Name: "enter"}
	keys <- Key{Text: "表示名 テスト"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return loadDisplay(path).name("test-target") == "表示名 テスト" })
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.inputs) != 0 {
		t.Fatal("display input leaked to chat")
	}
}

func TestDisplayDialogConcurrentProvidersKeepLatestFocus(t *testing.T) {
	replies := map[string]chan struct{}{"a": make(chan struct{}), "b": make(chan struct{})}
	started := make(chan string, 3)
	r := startDisplay(t, Config{
		ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) {
			return []modelcatalog.Provider{{ID: "a", Availability: "available"}, {ID: "b", Availability: "available"}}, nil
		},
		ProviderCatalog: func(ctx context.Context, id string, _ bool) (modelcatalog.Catalog, error) {
			started <- id
			select {
			case <-replies[id]:
			case <-ctx.Done():
				return modelcatalog.Catalog{}, ctx.Err()
			}
			return modelcatalog.Catalog{Models: []modelcatalog.Model{{ID: id + "-model"}}}, nil
		},
	}, Snapshot{})
	r.press("enter")
	r.accept(<-r.read)
	r.press("enter", "enter", "down", "enter")
	waitFor(t, func() bool { return len(started) >= 2 })
	if <-started == <-started {
		t.Fatal("duplicate request")
	}
	close(replies["b"])
	r.accept(<-r.read)
	if r.choices[r.picker.Selection].id != "b-model" || !strings.Contains(r.picker.Hint, "b-model") {
		t.Fatal(r.picker)
	}
	close(replies["a"])
	r.accept(<-r.read)
	if r.choices[r.picker.Selection].id != "b-model" || len(started) > 0 {
		t.Fatal(r.picker)
	}
	r.press("up")
	if !strings.Contains(r.picker.Hint, "a-model") {
		t.Fatal(r.picker)
	}
}
