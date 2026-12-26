//go:build linux || darwin

package tui

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type removableConnections struct {
	fakeConnections
	items   []provider.Compatible
	removed chan string
	err     error
}

func (d *removableConnections) Profiles() ([]provider.Compatible, error) {
	return slices.Clone(d.items), nil
}
func (d *removableConnections) RemoveConnection(ctx context.Context, p provider.Compatible) error {
	if d.err != nil {
		return d.err
	}
	d.items = slices.DeleteFunc(d.items, func(c provider.Compatible) bool { return c.Name == p.Name })
	d.removed <- p.Name
	return nil
}

func removableFixture() *removableConnections {
	return &removableConnections{items: []provider.Compatible{{Name: "LocalTest", BaseURL: "https://one.invalid/v1", Protocol: provider.ChatCompletions, Models: []string{"a"}}}, removed: make(chan string, 1)}
}

func TestLoginRemoveConnectionConfirmation(t *testing.T) {
	store := removableFixture()
	f := newLogin(store)
	press := func(key Key) string {
		t.Helper()
		action, err := f.key(t.Context(), key, store)
		if err != nil {
			t.Fatal(err)
		}
		return action
	}
	enter := Key{Name: "enter"}
	f.picker.Selection = len(f.choices) - 1
	press(enter)
	if len(f.picker.Options) != 3 || f.picker.Options[2] != "接続先を削除" {
		t.Fatal(f.picker)
	}
	press(Key{Name: "down"})
	press(Key{Name: "down"})
	press(enter)
	if f.stage != loginDelete || f.picker.Selection != 0 || f.picker.Options[0] != "取消" || !strings.Contains(strings.Join(f.picker.Instructions, " "), "LocalTest") {
		t.Fatal(f.picker)
	}
	for _, key := range []Key{enter, {Name: "escape"}} {
		if press(key) != "" || f.stage != loginManage || f.picker.Selection != 2 {
			t.Fatal(f.picker)
		}
		press(enter)
	}
	press(Key{Name: "down"})
	if press(Key{Name: "enter", Paste: true}) != "" || f.stage != loginDelete {
		t.Fatal("paste confirmed deletion")
	}
	if press(enter) != "delete" || f.picker.Selection != 0 {
		t.Fatal("retry must default to cancel")
	}
	if len(store.removed) != 0 {
		t.Fatal("no action before checks")
	}
}

func TestLoginRemoveConnectionGuards(t *testing.T) {
	store := removableFixture()
	p := store.items[0]
	sel, _ := p.Selection()
	choice := &sessionstore.RuntimeSelection{Provider: sel.Provider}
	f := newLogin(store)
	f.profile = &p
	f.show(loginDelete)
	c := Config{Connections: store}
	var display displayState
	var u UIState
	for _, s := range []Snapshot{{Selection: choice}, {PendingSelection: choice}} {
		if err := f.removeConnection(t.Context(), c, s, &u, &display); err == nil || !strings.Contains(err.Error(), "/model") {
			t.Fatal(err)
		}
	}
	u.Viewer.Rows = []viewer.Row{{Runtime: viewer.RuntimeRunning, Selection: choice}}
	if err := f.removeConnection(t.Context(), c, Snapshot{}, &u, &display); err == nil || !strings.Contains(err.Error(), "作業中") {
		t.Fatal(err)
	}
	u.Viewer.Rows[0].Runtime = viewer.RuntimeStopped
	store.err = errors.New("blocked")
	if err := f.removeConnection(t.Context(), c, Snapshot{}, &u, &display); !errors.Is(err, store.err) || len(store.removed) > 0 || f.stage != loginDelete {
		t.Fatal(err)
	}
}

func TestLoginRemoveConnectionRoundTrip(t *testing.T) {
	store := removableFixture()
	sel, _ := store.items[0].Selection()
	path := filepath.Join(t.TempDir(), "display.json")
	display := loadDisplay(path)
	if _, err := display.setRouteMark(path, sel.Provider, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := display.setRouteMark(path, "other", "two"); err != nil {
		t.Fatal(err)
	}
	if _, err := display.setModelName(path, "a", "alias"); err != nil {
		t.Fatal(err)
	}
	steps := len(newLogin(store).choices) - 1
	keys, out, done := make(chan Key, 32), &screenObserver{}, make(chan error, 1)
	client := newFake()
	go func() {
		done <- Run(t.Context(), Config{Client: client, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true}, Connections: store, DisplayFile: path})
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })
	keys <- Key{Text: "/login"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "ログインと接続設定") })
	for range steps {
		keys <- Key{Name: "down"}
	}
	for _, k := range []string{"enter", "down", "down", "enter"} {
		keys <- Key{Name: k}
	}
	waitFor(t, func() bool { return strings.Contains(out.text(), "接続先削除確認") })
	keys <- Key{Name: "down"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "接続先を削除しました") })
	keys <- Key{Name: "detach"}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(store.removed) != 1 || <-store.removed != "LocalTest" || len(store.items) != 0 {
		t.Fatal("wrong deletion")
	}
	display = loadDisplay(path)
	if display.routeMark(sel.Provider) != "" || display.routeMark("other") != "two" || display.name("a") != "alias" {
		t.Fatal(display)
	}
}
