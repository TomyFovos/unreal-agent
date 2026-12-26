package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

func removeConnectionFixture(t *testing.T) (launcherConnections, provider.Compatible, provider.Selection) {
	t.Helper()
	root := t.TempDir()
	scope := subagentModelScope{defaultFile: filepath.Join(root, "subagent-model.json"), sessionDirectory: root}
	d := launcherConnections{connectionDirectory: connectionDirectory(filepath.Join(root, "connections")), scope: scope, currentFile: scope.file("current")}
	p := provider.Compatible{Name: "one", BaseURL: "https://example.invalid/v1", Protocol: provider.ChatCompletions, Models: []string{"a"}}
	selection, err := p.Selection()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SaveKey(t.Context(), &p, credential.NewSecret("test-only-key")); err != nil {
		t.Fatal(err)
	}
	return d, p, selection
}

func TestConnectionRemoveIsolationAndReadd(t *testing.T) {
	d, p, s := removeConnectionFixture(t)
	ctx := t.Context()
	other := p
	other.Name = "two"
	s2, _ := other.Selection()
	if err := d.SaveKey(ctx, &other, credential.NewSecret("test-other-key")); err != nil {
		t.Fatal(err)
	}
	for _, item := range []provider.Compatible{p, other} {
		ref, _ := item.Selection()
		if err := d.AddModels(ctx, item, []string{"manually-added"}); err != nil {
			t.Fatal(err)
		}
		if err := d.writeModels(localModels{Provider: ref.Provider, Kind: listingFile, IDs: []string{"listed"}, FetchedAt: time.Now().UTC(), KeyRevision: 1}); err != nil {
			t.Fatal(err)
		}
	}
	store, err := credential.OpenLocal(string(d.connectionDirectory))
	if err != nil {
		t.Fatal(err)
	}
	manager := credential.NewManager(store)
	var cfg serveConfiguration
	cfg.Providers = cloneBackends(cfg.Providers)
	registerCompatible(&cfg, string(d.connectionDirectory))
	if _, ok := cfg.Providers[s.Provider]; !ok {
		t.Fatal("fixture discovery")
	}
	if err := d.RemoveConnection(ctx, p); err != nil {
		t.Fatal(err)
	}
	registerCompatible(&cfg, string(d.connectionDirectory))
	if _, ok := cfg.Providers[s.Provider]; ok {
		t.Fatal("restarted Host revived deleted profile")
	}
	if _, err := manager.Resolve(ctx, s.Auth); !credential.IsCode(err, "not_found") {
		t.Fatal(err)
	}
	if value, err := manager.Resolve(ctx, s2.Auth); err != nil || value.Token.Reveal() != "test-other-key" {
		t.Fatal("lost unrelated credential", err)
	}
	profiles, err := d.Profiles()
	if err != nil || len(profiles) != 1 || profiles[0].Name != "two" || !slices.Equal(profiles[0].AdditionalModels, []string{"manually-added"}) {
		t.Fatal(err, profiles)
	}
	if ids, _ := d.CachedModels(other); !slices.Equal(ids, []string{"listed"}) {
		t.Fatal(ids)
	}
	for _, suffix := range []string{".profile", additionsFile, listingFile} {
		if _, err := os.Lstat(filepath.Join(string(d.connectionDirectory), s.Provider+suffix)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(suffix, err)
		}
	}
	if d.RemoveConnection(ctx, p) == nil || d.AddModels(ctx, p, []string{"forgotten"}) == nil {
		t.Fatal("stale profile accepted")
	}
	if err := d.SaveKey(ctx, &p, credential.NewSecret("new-account-key")); err != nil {
		t.Fatal(err)
	}
	if ids, _ := d.CachedModels(p); len(ids) != 0 || len(d.additionalModels(s.Provider)) != 0 {
		t.Fatal("old account carried over")
	}
}

func TestConnectionRemovePreservesReferencedSettings(t *testing.T) {
	for _, mode := range []string{"default", "other", "current", "role", "damaged"} {
		t.Run(mode, func(t *testing.T) {
			d, p, s := removeConnectionFixture(t)
			if err := os.MkdirAll(d.scope.directory(), 0700); err != nil {
				t.Fatal(err)
			}
			cfg := initialPurposes()
			choice := subagentModelChoice{Provider: s.Provider, Model: "a"}
			cfg.Purposes[2].Candidates = []subagentModelChoice{{Provider: "openai-codex", Model: "second"}, choice}
			path, want := d.scope.purposeFile("current"), "この会話"
			switch mode {
			case "default":
				path, want = d.scope.purposeFile(""), "今後の既定"
			case "other":
				path, want = d.scope.purposeFile("unrelated"), "別の会話"
			case "role":
				path, want = d.currentFile, "worker"
			case "damaged":
				want = "確認できません"
			}
			var err error
			switch mode {
			case "role":
				var m subagentModel
				m.setRole("worker", choice)
				err = writeSubagentModel(path, m)
			case "damaged":
				err = os.WriteFile(path, []byte("invalid"), 0600)
			default:
				err = writePurposeConfig(path, cfg)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			err = d.RemoveConnection(t.Context(), p)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatal(mode, err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(before) != string(after) || d.missingProfile(s.Provider) {
				t.Fatal("blocked removal mutated settings")
			}
			if err := d.AddModels(t.Context(), p, []string{"still-available"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConnectionRemoveRejectsUnsafeEntry(t *testing.T) {
	d, p, s := removeConnectionFixture(t)
	base := filepath.Join(string(d.connectionDirectory), s.Provider)
	if err := os.Symlink(base+".profile", base+listingFile); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveConnection(t.Context(), p); err == nil {
		t.Fatal("accepted symlink")
	}
	if err := d.AddModels(t.Context(), p, []string{"still-here"}); err != nil {
		t.Fatal(err)
	}
}

func TestConnectionRemoveWhileHostRunning(t *testing.T) {
	f, cli := normalFixture(t, true, true)
	l := launcher{start: f.start, attach: func(ctx context.Context, c *gateway.Client, id session.ID, _ string) error {
		d := ctx.Value(launcherConnectionKey{}).(launcherConnections)
		p := provider.Compatible{Name: "one", BaseURL: "https://example.invalid/v1", Protocol: provider.ChatCompletions, Models: []string{"a"}}
		s, _ := p.Selection()
		check := func(want, refresh bool) {
			t.Helper()
			out, err := modelExchange(ctx, c.Extension, modelRequest{Action: "model.providers", ID: id, Refresh: refresh})
			if err != nil || slices.ContainsFunc(out.Providers, func(b modelcatalog.Provider) bool { return b.ID == s.Provider }) != want {
				t.Fatal("provider list", want, err, out.Providers)
			}
		}
		if err := d.SaveKey(ctx, &p, credential.NewSecret("dummy-key")); err != nil {
			t.Fatal(err)
		}
		check(true, true)
		if err := d.RemoveConnection(ctx, p); err != nil {
			t.Fatal(err)
		}
		check(false, false)
		check(false, true)
		if err := d.SaveKey(ctx, &p, credential.NewSecret("replacement-key")); err != nil {
			t.Fatal(err)
		}
		check(true, true)
		return nil
	}}
	if err := l.run(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 0 || len(cli.Calls(t)) != 0 {
		t.Fatal("management triggered inference")
	}
}
