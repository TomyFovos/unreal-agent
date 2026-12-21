//go:build linux || darwin

package tui

import (
	"context"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
	"strings"
	"testing"
	"time"
)

type fakeConnections struct {
	saved chan provider.Compatible
}

func (s fakeConnections) Profiles() ([]provider.Compatible, error) { return nil, nil }
func (s fakeConnections) SaveKey(_ context.Context, p *provider.Compatible, k credential.Secret) error {
	if p != nil && k.Reveal() == "private-test-secret" {
		s.saved <- *p
	}
	return nil
}
func TestLoginKeyNeverReachesConversation(t *testing.T) {
	f, keys, out := newFake(), make(chan Key, 32), &screenObserver{}
	done := make(chan error, 1)
	store := fakeConnections{saved: make(chan provider.Compatible, 1)}
	refreshed := make(chan bool, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true}, Connections: store,
			RefreshModelCatalog: func(context.Context) (modelcatalog.Catalog, error) {
				refreshed <- true
				return modelcatalog.Catalog{}, nil
			},
			ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) {
				return []modelcatalog.Provider{{ID: "a", Name: "Example"}}, nil
			},
		})
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })
	keys <- Key{Text: "/login"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "ログインと接続設定") })
	for range 3 {
		keys <- Key{Name: "down"}
	}
	if buildfeatures.OpenCodeGoEnabled {
		keys <- Key{Name: "down"}
	}
	keys <- Key{Name: "enter"}
	for _, field := range []string{"https://example.invalid/v1/chat/completions/", "Example"} {
		keys <- Key{Text: field, Paste: true}
		keys <- Key{Name: "enter"}
	}
	keys <- Key{Text: "private-test-secret", Paste: true}
	waitFor(t, func() bool { return strings.Contains(out.text(), "*****") })
	keys <- Key{Name: "enter"}
	keys <- Key{Text: "a,b", Paste: true}
	keys <- Key{Name: "enter"}
	select {
	case p := <-store.saved:
		if p.Name != "Example" || p.Protocol != provider.ChatCompletions || p.BaseURL != "https://example.invalid/v1" || len(p.Models) != 2 {
			t.Fatal(p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("key not saved", out.text())
	}
	select {
	case <-refreshed:
	case <-time.After(2 * time.Second):
		t.Fatal("missing refresh", out.text())
	}
	keys <- Key{Name: "detach"}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.text(), "private-test-secret") {
		t.Fatal("key exposed")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inputs) != 0 || f.logins != 0 {
		t.Fatal("sent key to Host")
	}
}
func TestOfficialLoginCommands(t *testing.T) {
	for id, want := range map[string]string{"claude": "claude auth login", "copilot": "copilot login", "codex": "codex login"} {
		name, args, err := loginCommand(id)
		if err != nil || name+" "+strings.Join(args, " ") != want {
			t.Fatal(id, name, args, err)
		}
	}
	if _, _, err := loginCommand("other"); err == nil {
		t.Fatal("arbitrary command accepted")
	}
}

func TestLoginNotifiesOnlyOnSuccessfulCLI(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"success", nil}, {"failure", context.Canceled}} {
		t.Run(tc.name, func(t *testing.T) {
			f, keys, out := newFake(), make(chan Key, 32), &screenObserver{}
			done := make(chan error, 1)
			called := make(chan string, 1)
			var logins []string
			go func() {
				done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true},
					Login:   func(ctx context.Context, id string) error { called <- id; return tc.err },
					OnLogin: func(id string) { logins = append(logins, id) },
				})
			}()
			waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })
			keys <- Key{Text: "/login"}
			keys <- Key{Name: "enter"}
			waitFor(t, func() bool { return strings.Contains(out.text(), "ログインと接続設定") })
			keys <- Key{Name: "down"}
			keys <- Key{Name: "enter"}
			select {
			case id := <-called:
				if id != "claude" {
					t.Fatalf("unexpected CLI id %s", id)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("login was not called", out.text())
			}
			keys <- Key{Name: "detach"}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if tc.err == nil && (len(logins) != 1 || logins[0] != "claude") || tc.err != nil && len(logins) != 0 {
				t.Fatalf("unexpected login notifications: %v", logins)
			}
		})
	}
}
