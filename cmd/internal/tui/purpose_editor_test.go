package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func editorFixture() (orchestration.Settings, []modelcatalog.Provider) {
	settings := orchestration.Settings{Config: orchestration.Config{Version: 1, Revision: 24, Purposes: []orchestration.Purpose{{ID: "main", Name: "メイン統括", Role: "main"}, {ID: "review", Name: "レビュー", Role: "worker"}}}}
	fast := true
	var providers []modelcatalog.Provider
	for _, id := range []string{"openai-codex", "claude-code", "github-copilot", "compat-team"} {
		cat := modelcatalog.Catalog{Available: true}
		for i := range 3 {
			m := modelcatalog.Model{ID: fmt.Sprintf("m%d", i), Name: fmt.Sprintf("Model %d", i), Efforts: []llm.ReasoningEffort{"low", "high", "ultra"}, DefaultEffort: "low", FastMode: &fast}
			if id == "compat-team" {
				m.EffortUnknown = true
			}
			cat.Models = append(cat.Models, m)
		}
		providers = append(providers, modelcatalog.Provider{ID: id, Name: id, Availability: "available", Catalog: cat})
	}
	return settings, providers
}
func newEditorFixture(t *testing.T) *purposeEditor {
	t.Helper()
	cfg, ps := editorFixture()
	p := providerPicker(ps, nil)
	e := newPurposeEditor(t.Context(), Config{}, p, Snapshot{}, nil)
	t.Cleanup(e.cancel)
	e.accept(purposeUpdate{settings: cfg})
	return e
}

func TestPurposeEditorRanksAndOneRowPerModel(t *testing.T) {
	e := newEditorFixture(t)
	text := func(s string) { e.key(Key{Text: s}, 20) }
	key := func(k string) { e.key(Key{Name: k}, 20) }
	key("enter")
	if len(e.rows) != 12 || len(e.picker.Options) != 12 {
		t.Fatal(e.picker)
	}
	key("right")
	text("f")
	text("1")
	if got := e.first(); got.Effort != "high" || !got.Fast {
		t.Fatal(got)
	}
	key("down")
	text("2")
	key("down")
	text("3")
	key("down")
	text("1")
	if got := e.first(); got.Provider != "claude-code" || got.Fast || got.Effort != "low" {
		t.Fatal(got)
	}
	if c := e.role().Candidates[1]; !c.Fast || c.Effort != "high" {
		t.Fatal(c)
	}
	text("/")
	text("TEAM")
	key("enter")
	if len(e.rows) != 3 || len(e.role().Candidates) != 4 {
		t.Fatal(e.rows)
	}
	key("right")
	text("f")
	text("2")
	if c := e.role().Candidates[1]; c.Provider != "compat-team" || c.Effort != "" || c.Fast {
		t.Fatal(c)
	}
	key("escape")
	if r, _ := e.selected(); r.provider != "compat-team" || len(e.rows) != 12 {
		t.Fatal(r, e.rows)
	}
	for _, row := range e.rows {
		if e.rank(row) < 0 {
			e.place(row, len(e.role().Candidates)+1)
		}
	}
	key("home")
	key("enter")
	text("11")
	key("enter")
	if c := e.role().Candidates[10]; c.Provider != "openai-codex" || c.Model != "m0" {
		t.Fatal(c)
	}
	text(" ")
	if len(e.role().Candidates) != 11 || len(e.original.Config.Purposes[0].Candidates) != 0 {
		t.Fatal("draft mutated original")
	}
	text("s")
	for _, size := range [][2]int{{40, 8}, {80, 20}, {160, 48}} {
		f := RenderFrame(Snapshot{}, UIState{Picker: e.picker, Theme: Theme{Plain: true}}, size[0], size[1])
		if len(f.Lines) != size[1] {
			t.Fatal(f)
		}
		for _, row := range f.Lines {
			if uniseg.StringWidth(row) > size[0]-1 {
				t.Fatal(row)
			}
		}
	}
	key("escape")
	key("escape")
	key("down")
	key("enter")
	if len(e.first().Model) > 0 || e.page != "scope" {
		t.Fatal(e.draft, e.page)
	}
}

func TestPurposeEditorCustomRolesAndCancel(t *testing.T) {
	e := newEditorFixture(t)
	keys := func(v ...string) {
		for _, k := range v {
			if strings.HasPrefix(k, ".") {
				e.key(Key{Name: k[1:]}, 20)
			} else {
				e.key(Key{Text: k}, 20)
			}
		}
	}
	keys("a", "性能測定", ".enter", ".down", ".enter")
	if e.index != 2 || e.role().Role != "lead" {
		t.Fatal(e.index, *e.role())
	}
	id := e.role().ID
	keys("n", ".selectall", "性能調査", ".enter", "d", "説明文", ".enter", "[", "x")
	if e.role().ID != id || e.index != 1 || e.role().Name != "性能調査" || !e.role().Disabled {
		t.Fatal(e.index, *e.role())
	}
	keys("c", "性能調査", ".enter")
	if e.field == "" {
		t.Fatal("duplicate name")
	}
	keys(".selectall", "別の調査", ".enter", ".down", ".enter")
	if e.role().ID == id || e.role().Disabled || e.role().Role != "collector" || e.role().Description != "説明文" {
		t.Fatal(*e.role())
	}
	if err := e.draft.Validate(); err != nil {
		t.Fatal(err)
	}
	keys(".escape", ".enter")
	if len(e.draft.Purposes) != 4 || e.page != "roles" {
		t.Fatal("edits lost")
	}
}

func TestPurposeEditorLateCatalogAndMissing(t *testing.T) {
	e := newEditorFixture(t)
	delayed := e.providers[1]
	e.providers[1].Catalog = modelcatalog.Catalog{}
	e.role().Candidates = []orchestration.Choice{{Provider: "gone", Model: "old"}, {Provider: "github-copilot", Model: "m1", Effort: "low"}}
	e.show("models", 0)
	e.picker.Selection = 4
	e.redraw()
	r, _ := e.selected()
	e.accept(purposeUpdate{provider: delayed.ID, catalog: delayed.Catalog})
	if now, _ := e.selected(); now.id() != r.id() || e.picker.Selection != 7 || len(e.rows) != 13 {
		t.Fatal(now, r, e.picker)
	}
	e.accept(purposeUpdate{provider: delayed.ID, err: errors.New("private error")})
	if now, _ := e.selected(); now.id() != r.id() || len(e.rows) != 10 {
		t.Fatal(now, r, e.picker)
	}
	if !e.rows[9].offline || !strings.Contains(e.picker.Options[9], "利用不可") {
		t.Fatal("missing choice silently dropped")
	}
	offline := e.rows[9]
	e.role().Candidates[0], e.role().Candidates[1] = e.role().Candidates[1], e.role().Candidates[0]
	if e.place(offline, 1) || e.role().Candidates[0].Provider == "gone" {
		t.Fatal("offline candidate silently promoted")
	}
}

func TestPurposeEditorRunSaveThenExplicitApply(t *testing.T) {
	f := newFake()
	f.view.Session.Session = session.Session{ID: "s", CreatedAt: time.Now()}
	f.view.History.Items = []host.HistoryItem{{Sequence: 1, Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"openai-codex","model":{"id":"m0"}},"ReasoningEffort":"low"}`)}}}
	keys := make(chan Key, 64)
	out := &screenObserver{}
	done := make(chan error, 1)
	theme := Theme{Plain: true}
	cfg, providers := editorFixture()
	selections := make(chan sessionstore.RuntimeSelection, 2)
	saved := make(chan orchestration.Config, 2)
	go func() {
		done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme, Size: func() (int, int) { return 90, 30 },
			ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) { return providers, nil },
			PurposeSettings: func(_ context.Context, _ string, defaults bool, c *orchestration.Config) (orchestration.Settings, error) {
				if defaults {
					t.Error("wrong scope")
				}
				if c != nil {
					cfg.Config = c.Clone()
					cfg.Config.Revision++
					saved <- cfg.Config
				}
				return cfg, nil
			},
			SelectModel: func(_ context.Context, _ string, _ uint64, choice sessionstore.RuntimeSelection) error {
				selections <- choice
				return nil
			},
		})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("detach timed out")
		}
	}()
	wait := func(msg string) { t.Helper(); waitFor(t, func() bool { return strings.Contains(out.text(), msg) }) }
	key := func(k string) { keys <- Key{Name: k} }
	text := func(s string) { keys <- Key{Text: s} }
	wait("入力待ち")
	text("/model")
	key("enter")
	wait("オーケストレーション")
	for range 4 {
		key("down")
	}
	key("enter")
	wait("今後の既定")
	key("enter")
	wait("メイン統括")
	key("enter")
	wait("Model 0")
	key("right")
	text("1")
	text("s")
	wait("保存して次の応答")
	key("enter")
	wait("保存しました")
	select {
	case got := <-saved:
		if got.Revision != 25 || len(got.Purposes[0].Candidates) != 1 {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("nothing saved")
	}
	if len(selections) != 0 {
		t.Fatal("saving switched the main model")
	}
	// Return without reopening /model. The shortcut should reflect the
	// saved effort, and focus should still be on the settings entry.
	key("escape")
	key("escape")
	wait("メイン第1候補を確認・適用")
	key("enter")
	wait("今後の既定")
	key("enter")
	wait("メイン統括")
	text("s")
	key("down")
	key("enter")
	wait("次の応答から指定したモデル")
	select {
	case choice := <-selections:
		if choice.RequestID == "" || choice.Effort != "high" || choice.Provider != "openai-codex" || choice.Model != "m0" {
			t.Fatal(choice)
		}
	case <-time.After(time.Second):
		t.Fatal("missing main switch")
	}
	if len(saved) != 0 {
		t.Fatal("apply duplicated an unchanged revision")
	}
}

func TestPurposeMainShortcutConfirmsAndRechecksSnapshot(t *testing.T) {
	cfg, providers := editorFixture()
	cfg.Config.Purposes[0].Candidates = []orchestration.Choice{{Provider: "compat-team", Model: "m2"}, {Provider: "openai-codex", Model: "m1", Effort: "high"}}
	s := Snapshot{Generation: "g", Selection: &sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "m1", Effort: "high", Revision: 3}}
	calls := make(chan string, 4)
	c := Config{
		PurposeSettings: func(_ context.Context, g string, defaults bool, save *orchestration.Config) (orchestration.Settings, error) {
			if g != "g" || defaults || save != nil {
				t.Error("shortcut must only read this session's settings")
			}
			return cfg, nil
		},
		ProviderCatalog: func(context.Context, string, bool) (modelcatalog.Catalog, error) {
			t.Error("shortcut fetched another catalog")
			return modelcatalog.Catalog{}, nil
		},
		SelectModel: func(_ context.Context, _ string, rev uint64, sel sessionstore.RuntimeSelection) error {
			if rev != 3 || sel.Model != "m2" {
				t.Error("stale selection", rev, sel)
			}
			calls <- sel.Provider
			return errors.New("selection_unavailable")
		},
	}
	providers = purposeMenu(t.Context(), c, s, providers)
	if providers[len(providers)-1].ID != purposeApplyID {
		t.Fatal("missing inherited main shortcut")
	}
	open := func() (*purposeEditor, chan purposeUpdate) {
		updates := make(chan purposeUpdate)
		e := newPurposeEditor(t.Context(), c, providerPicker(providers, s.Selection), s, updates)
		t.Cleanup(e.cancel)
		e.quick = true
		e.load()
		e.accept(<-updates)
		if e.page != "apply" || e.picker.Selection != 0 || !strings.Contains(e.picker.Instructions[0], "compat-team") {
			t.Fatal(e.page, e.picker)
		}
		return e, updates
	}
	e, _ := open()
	if !e.key(Key{Name: "enter"}, 24) || len(calls) != 0 {
		t.Fatal("implicit connection switch")
	}
	e, updates := open()
	cfg.Config.Revision++
	e.key(Key{Name: "down"}, 24)
	e.key(Key{Name: "enter"}, 24)
	e.accept(<-updates)
	if len(calls) != 0 || !strings.Contains(e.message, "変更") {
		t.Fatal("stale revision allowed", e.message)
	}
	e, updates = open()
	e.key(Key{Name: "down"}, 24)
	e.key(Key{Name: "enter"}, 24)
	e.accept(<-updates)
	if len(calls) != 1 || <-calls != "compat-team" || strings.Contains(e.message, "selection_unavailable") || !strings.Contains(e.message, "設定を保存しましたが、モデルの切替に失敗しました。") {
		t.Fatal("implicit fallback or raw diagnostics", e.message)
	}
}

func TestPurposeEditorAsyncCatalogDoesNotStealSelection(t *testing.T) {
	cfg, ps := editorFixture()
	late := ps[0].Catalog
	ps[0].Catalog = modelcatalog.Catalog{}
	start := make(chan struct{})
	updates := make(chan purposeUpdate)
	c := Config{PurposeSettings: func(context.Context, string, bool, *orchestration.Config) (orchestration.Settings, error) {
		return cfg, nil
	},
		ProviderCatalog: func(ctx context.Context, id string, refresh bool) (modelcatalog.Catalog, error) {
			if id != "openai-codex" || refresh {
				t.Error(id, refresh)
			}
			select {
			case <-ctx.Done():
				return modelcatalog.Catalog{}, ctx.Err()
			case <-start:
				return late, nil
			}
		},
	}
	e := newPurposeEditor(t.Context(), c, providerPicker(ps, nil), Snapshot{}, updates)
	defer e.cancel()
	e.key(Key{Name: "enter"}, 20)
	e.accept(<-updates)
	e.key(Key{Name: "enter"}, 20)
	e.key(Key{Name: "down"}, 20)
	e.key(Key{Name: "right"}, 20)
	before, ok := e.selected()
	if !ok || before.provider != "claude-code" || e.choice(before).Effort != "high" {
		t.Fatal(e.picker)
	}
	close(start)
	e.accept(<-updates)
	if got, ok := e.selected(); !ok || got.id() != before.id() || e.choice(got).Effort != "high" || len(e.rows) != 12 {
		t.Fatal(e.picker)
	}
}

func TestPurposeEditorCorrectsObsoleteEffort(t *testing.T) {
	e := newEditorFixture(t)
	e.show("models", 0)
	row := e.rows[0]
	if !e.place(row, 1) {
		t.Fatal(e.message)
	}
	row.model.Efforts = []llm.ReasoningEffort{"high"}
	e.adjust(row, 1)
	if got := e.first().Effort; got != "high" {
		t.Fatalf("sole replacement effort not applied: %s", got)
	}
}

func TestModelProviderMenuSkipsUnusedCatalogExceptExplicitRefresh(t *testing.T) {
	cfg, ps := editorFixture()
	keys, out := make(chan Key, 12), &screenObserver{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	called := make(chan string, 6)
	go func() {
		done <- Run(ctx, Config{Client: newFake(), ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true},
			ModelCatalog: func(context.Context) (modelcatalog.Catalog, error) {
				called <- "unneeded"
				return modelcatalog.Catalog{}, nil
			},
			RefreshModelCatalog: func(context.Context) (modelcatalog.Catalog, error) {
				called <- "refresh"
				return modelcatalog.Catalog{}, nil
			},
			ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) { called <- "providers"; return ps, nil },
			PurposeSettings: func(context.Context, string, bool, *orchestration.Config) (orchestration.Settings, error) {
				return cfg, nil
			},
		})
	}()
	wait := func(msg string) { t.Helper(); waitFor(t, func() bool { return strings.Contains(out.text(), msg) }) }
	wait("入力待ち")
	keys <- Key{Text: "/model"}
	keys <- Key{Name: "enter"}
	wait("オーケストレーション")
	if got := <-called; got != "providers" {
		t.Fatal("first request", got)
	}
	keys <- Key{Name: "escape"}
	waitFor(t, func() bool { return !strings.Contains(out.text(), "オーケストレーション") })
	keys <- Key{Text: "/model refresh"}
	keys <- Key{Name: "enter"}
	wait("オーケストレーション")
	if len(called) != 2 || <-called != "refresh" || <-called != "providers" {
		t.Fatal("refresh must rediscover before listing providers")
	}
	keys <- Key{Name: "detach"}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPurposeSaveShortcutPreservesProvidersActionsAndDefaults(t *testing.T) {
	cfg, ps := editorFixture()
	s := Snapshot{Selection: &sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "m0", Effort: "low", Revision: 2},
		PendingSelection: &sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "m1", Effort: "low", Revision: 3}}
	cfg.Config.Purposes[0].Candidates = []orchestration.Choice{{Provider: "openai-codex", Model: "m0", Effort: "low"}}
	c := Config{
		PurposeSettings: func(context.Context, string, bool, *orchestration.Config) (orchestration.Settings, error) {
			return cfg, nil
		},
		SelectModel: func(context.Context, string, uint64, sessionstore.RuntimeSelection) error {
			t.Fatal("implicit switch")
			return nil
		},
		RefreshModelCatalog: func(context.Context) (modelcatalog.Catalog, error) {
			t.Fatal("implicit refresh")
			return modelcatalog.Catalog{}, nil
		},
		ModelVersions: func(context.Context, string) (string, string, string, error) {
			t.Fatal("implicit version change")
			return "", "", "", nil
		},
	}
	back := providerPicker(purposeMenu(t.Context(), c, s, ps), s.Selection)
	back.withProviderActions(c)
	back.Revision = s.PendingSelection.Revision
	back.Selection = len(ps)
	back.Offset = 2
	e := newPurposeEditor(t.Context(), c, back, s, nil)
	defer e.cancel()
	save := func(model string, defaults bool) {
		saved := cfg
		saved.Config = cfg.Config.Clone()
		saved.Config.Purposes[0].Candidates[0].Model = model
		e.defaults = defaults
		e.accept(purposeUpdate{settings: saved, save: true})
	}
	save("m1", true)
	if got := e.returnPicker(c, s); got != back {
		t.Fatal("future defaults changed session shortcut")
	}
	save("m2", false)
	save("m1", true)
	p := e.returnPicker(c, s)
	if p.Revision != 3 || p.Offset != 2 || p.Selection != len(ps) || p.Providers[len(ps)].ID != purposeMenuID || len(p.Providers) != len(ps)+2 || !strings.Contains(p.Options[len(ps)+1], "m2") {
		t.Fatal(p)
	}
	save("m1", false)
	p = e.returnPicker(c, s)
	if len(p.Providers) != len(ps)+1 || p.versionIndex != len(ps)+2 || p.Options[p.versionIndex] != modelVersionsLabel || p.Options[len(ps)+1] != "接続先を再検出" {
		t.Fatal("stale shortcut or broken action indices", p)
	}
	for i, provider := range ps {
		if p.Providers[i].ID != provider.ID || p.Options[i] != back.Options[i] {
			t.Fatal("lost provider", i)
		}
	}
}

func TestPurposeModelMoveMatchesFullRedraw(t *testing.T) {
	e := newEditorFixture(t)
	e.role().Candidates = []orchestration.Choice{
		{Provider: "openai-codex", Model: "m0", Effort: "high"},
		{Provider: "claude-code", Model: "m1", Effort: "low", AllowFallback: true},
		{Provider: "missing", Model: "offline"},
	}
	e.key(Key{Name: "enter"}, 11)
	for _, k := range []string{"down", "up", "pagedown", "tab", "end", "home", "pageup"} {
		e.key(Key{Name: k}, 11)
		p := e.picker
		options, footer, hint, selection := slices.Clone(p.Options), slices.Clone(p.Footer), p.Hint, p.Selection
		e.redraw()
		if !slices.Equal(options, p.Options) || !slices.Equal(footer, p.Footer) || hint != p.Hint || selection != p.Selection {
			t.Fatalf("%s differs after full redraw, focus %d → %d", k, selection, p.Selection)
		}
	}
}
