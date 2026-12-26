package tui

import (
	"context"
	"errors"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"slices"
	"strings"
	"testing"
	"time"
)

type directoryStub struct {
	fakeConnections
	savedProfiles []provider.Compatible
	fetched       []string
	err           error
	added         chan []string
	request       chan string
}

func (d *directoryStub) Profiles() ([]provider.Compatible, error) {
	return slices.Clone(d.savedProfiles), nil
}
func (d *directoryStub) CachedModels(provider.Compatible) ([]string, time.Time) {
	return []string{"previous"}, time.Unix(100, 0)
}
func (d *directoryStub) FetchModels(ctx context.Context, p provider.Compatible, k credential.Secret) ([]string, error) {
	d.request <- p.BaseURL + " " + k.Reveal()
	return d.fetched, d.err
}
func (d *directoryStub) AddModels(_ context.Context, _ provider.Compatible, ids []string) error {
	d.added <- slices.Clone(ids)
	return nil
}
func directoryExample() *directoryStub {
	return &directoryStub{fakeConnections: fakeConnections{saved: make(chan provider.Compatible, 1)}, savedProfiles: []provider.Compatible{{Name: "Example", BaseURL: "https://example.invalid/api/v1", Protocol: provider.ChatCompletions, Models: []string{"old"}}}, fetched: []string{"old", "new-b", "new-a"}, added: make(chan []string, 1), request: make(chan string, 3)}
}
func TestCompatibleAddressDeterminesWireFormat(t *testing.T) {
	d := directoryExample()
	for _, kind := range []string{provider.ChatCompletions, provider.Responses} {
		p, e := connectionURL("https://example.invalid/site/responses/v1/"+kind+"/", nil)
		if e != nil || p.BaseURL != "https://example.invalid/site/responses/v1" || p.Protocol != kind {
			t.Fatal(p, e)
		}
	}
	if p, e := connectionURL("https://example.invalid/api/v1", d.savedProfiles); e != nil || p.Protocol != provider.ChatCompletions {
		t.Fatal(p, e)
	}
	for _, in := range []string{"https://other.invalid/v1", "https://other.invalid/not-responses", "http://other.invalid/v1/responses", "https://name@example.invalid/v1/responses", "https://example.invalid/v1/responses?key=redacted", "https://example.invalid/v1#fragment"} {
		if _, e := connectionURL(in, d.savedProfiles); e == nil {
			t.Error("accepted ambiguous or invalid input")
		}
	}
}
func TestNewConnectionWizardDoesNotPublishUntilSelection(t *testing.T) {
	d := directoryExample()
	f := newLogin(d)
	f.choose(addCompatible)
	ctx := t.Context()
	step := func(k Key) string {
		t.Helper()
		action, e := f.key(ctx, k, d)
		if e != nil {
			t.Fatal(e)
		}
		return action
	}
	enter := Key{Name: "enter"}
	step(Key{Text: "https://other.invalid/team/v1/responses", Paste: true})
	step(enter)
	step(Key{Text: "example"})
	if _, e := f.key(ctx, enter, d); e == nil || f.stage != loginName {
		t.Fatal("duplicate name advanced")
	}
	step(Key{Text: "New"})
	step(enter)
	if f.stage != loginKey || !strings.Contains(f.picker.Instructions[0], "other.invalid/team/v1") {
		t.Fatal(f.picker)
	}
	step(Key{Text: "private-test-secret", Paste: true})
	if strings.Contains(f.picker.Options[0], "private") || step(enter) != "fetch" {
		t.Fatal("unmasked or no fetch")
	}
	f.acceptCatalog(<-f.fetch(ctx, d))
	if len(d.saved) != 0 || <-d.request != "https://other.invalid/team/v1 private-test-secret" {
		t.Fatal("wrong target or silent registration")
	}
	step(Key{Name: "down"})
	step(Key{Text: " "})
	step(Key{Name: "down"})
	step(Key{Text: " "})
	if step(enter) != "saved" {
		t.Fatal("registration not saved")
	}
	got := <-d.saved
	if !slices.Equal(got.Models, []string{"new-b", "new-a"}) || got.Protocol != provider.Responses {
		t.Fatal(got)
	}
	f.reset()
	if f.secret.Reveal() != "" || f.field.Text() != "" {
		t.Fatal("secret retained")
	}
}
func TestRefreshFailureKeepsCachedCandidatesAndManualRegistration(t *testing.T) {
	d := directoryExample()
	f := newLogin(d)
	f.profile = &f.profiles[0]
	f.openCatalog(d)
	d.err = errors.New("private upstream error")
	f.acceptCatalog(<-f.fetch(t.Context(), d))
	if !slices.Equal(f.models.candidates, []string{"previous"}) || strings.Contains(f.picker.Hint, "private") || len(d.added) > 0 {
		t.Fatal(f.picker)
	}
	if strings.Contains(strings.Join(f.picker.Options, " "), "手動で追加") {
		t.Fatal("manual action must not appear in normal picker")
	}
	f = manualLogin(d)
	f.picker.Selection = 1
	f.choose("existing")
	if f.stage != loginManual {
		t.Fatal(f.stage)
	}
	if _, err := f.registerModels(t.Context(), d, []string{"old"}); err == nil {
		t.Error("duplicate")
	}
	if action, e := f.registerModels(t.Context(), d, []string{"manual"}); action != "saved" || e != nil {
		t.Fatal(action, e)
	}
	if !slices.Equal(<-d.added, []string{"manual"}) || len(d.saved) > 0 {
		t.Error("rotated key")
	}
}
func TestCompatibleRegisteredModelEffort(t *testing.T) {
	for _, protocol := range []string{provider.Responses, provider.ChatCompletions} {
		p := &Picker{}
		profile := provider.Compatible{Protocol: protocol, Models: []string{"old"}, AdditionalModels: []string{"new"}}
		updateRegistered(p, &profile)
		if len(p.Catalog.Models) != 2 || p.Catalog.Models[p.Selection].ID != "new" {
			t.Fatal(p.Catalog.Models)
		}
		for _, m := range p.Catalog.Models {
			if m.DefaultEffort != "" || !m.AllowsEffort("") || m.AllowsEffort("max") != (protocol == provider.Responses) {
				t.Fatal(protocol, m)
			}
		}
	}
}

func TestCompatiblePickerRequestOnlySelectedDirectory(t *testing.T) {
	d := directoryExample()
	profile := d.savedProfiles[0]
	sel, err := profile.Selection()
	if err != nil {
		t.Fatal(err)
	}
	client, keys, out := newFake(), make(chan Key, 32), &screenObserver{}
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		done <- Run(ctx, Config{Client: client, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true}, Connections: d,
			ProviderCatalogs: func(context.Context) ([]modelcatalog.Provider, error) {
				return []modelcatalog.Provider{{ID: sel.Provider, Name: profile.Name, Availability: "available", Catalog: modelcatalog.Catalog{Available: true, Models: []modelcatalog.Model{{ID: "old", Name: "old", EffortUnknown: true}}}}}, nil
			},
			RefreshModelCatalog: func(context.Context) (modelcatalog.Catalog, error) {
				t.Error("unexpected global refresh")
				return modelcatalog.Catalog{}, nil
			},
		})
	}()
	wait := func(str string) { t.Helper(); waitFor(t, func() bool { return strings.Contains(out.text(), str) }) }
	wait("入力待ち")
	keys <- Key{Text: "/model"}
	keys <- Key{Name: "enter"}
	wait("Example")
	keys <- Key{Name: "enter"}
	wait("モデル一覧を更新")
	keys <- Key{Text: "r"}
	wait("新着")
	if <-d.request != profile.BaseURL+" " || len(d.added) != 0 {
		t.Fatal("refresh changed selection")
	}
	keys <- Key{Name: "enter"}
	wait("件を追加")
	if !slices.Equal(<-d.added, []string{"new-b"}) {
		t.Fatal("wrong models")
	}
	keys <- Key{Name: "escape"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "new-b") && !strings.Contains(out.text(), "新着") })
	keys <- Key{Name: "detach"}
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if len(client.inputs) != 0 || len(d.saved) != 0 {
		t.Fatal("changed host or saved key")
	}
}

func TestRefreshedLabelsCompareWithLastSuccessfulList(t *testing.T) {
	d := directoryExample()
	f := newLogin(d)
	f.profile = &f.profiles[0]
	f.openCatalog(d)
	f.acceptCatalog(catalogReply{ids: []string{"old", "previous", "additional"}})
	if strings.Contains(f.picker.Options[0], "新着") || !strings.Contains(f.picker.Options[1], "新着") {
		t.Fatal(f.picker.Options)
	}
	f.acceptCatalog(catalogReply{ids: []string{"additional", "previous"}})
	if !strings.Contains(f.picker.Instructions[0], "新着 0 件") || !strings.Contains(strings.Join(f.picker.Options, " "), "今回の一覧になし") {
		t.Fatal(f.picker)
	}
	f.acceptCatalog(catalogReply{err: &credential.Error{Code: "api_key_rejected"}})
	if !strings.Contains(f.picker.Hint, "認証") || len(f.models.candidates) != 2 || len(d.added) > 0 {
		t.Fatal(f.picker)
	}
}

func TestCompatibleCatalogTracksIDsAndScrollAcrossRefresh(t *testing.T) {
	d := directoryExample()
	f := newLogin(d)
	f.profile = &f.profiles[0]
	f.openCatalog(d)
	f.acceptCatalog(catalogReply{ids: []string{"one", "two", "three"}})
	key := func(k Key) string {
		t.Helper()
		action, err := f.key(t.Context(), k, d)
		if err != nil {
			t.Fatal(err)
		}
		return action
	}
	refresh := func() <-chan catalogReply {
		t.Helper()
		if key(Key{Text: "r"}) != "fetch" {
			t.Fatal("refresh did not start")
		}
		return f.fetch(t.Context(), d)
	}
	key(Key{Name: "down"})
	f.picker.Offset = 1
	key(Key{Name: "space"})
	check := func() {
		t.Helper()
		if f.models.candidates[f.picker.Selection] != "two" || f.picker.Offset != 1 || !strings.HasPrefix(f.picker.Options[f.picker.Selection], "[x]") {
			t.Fatal(f.picker)
		}
	}
	check()
	ch := refresh()
	key(Key{Name: "escape"})
	<-ch // a cancelled request can still finish
	check()
	d.err = errors.New("offline")
	f.acceptCatalog(<-refresh())
	check()
	d.err = nil
	d.fetched = []string{"three", "four", "two", "one"}
	f.acceptCatalog(<-refresh())
	check()
	if key(Key{Name: "enter"}) != "added" || !slices.Equal(<-d.added, []string{"two"}) {
		t.Fatal("wrong checked model")
	}
}

func TestCompatibleCatalogMissingChoiceDoesNotRegisterReplacement(t *testing.T) {
	for _, name := range []string{"focus", "checked", "partial"} {
		t.Run(name, func(t *testing.T) {
			d := directoryExample()
			f := newLogin(d)
			f.profile = &f.profiles[0]
			f.openCatalog(d)
			f.acceptCatalog(catalogReply{ids: []string{"one", "two", "three"}})
			key := func(k Key) string {
				t.Helper()
				a, err := f.key(t.Context(), k, d)
				if err != nil {
					t.Fatal(err)
				}
				return a
			}
			if name == "partial" {
				key(Key{Name: "space"})
			}
			key(Key{Name: "down"})
			if name != "focus" {
				key(Key{Name: "space"})
			}
			d.fetched = []string{"three", "one"}
			if key(Key{Text: "r"}) != "fetch" {
				t.Fatal("no fetch")
			}
			f.acceptCatalog(<-f.fetch(t.Context(), d))
			if key(Key{Name: "enter"}) != "" || len(d.added) != 0 || !strings.Contains(f.picker.Hint, "選び直") {
				t.Fatal("replaced missing choice", f.picker)
			}
			key(Key{Name: "home"})
			want := "three"
			if name == "partial" {
				want = "one"
			}
			if key(Key{Name: "enter"}) != "added" || !slices.Equal(<-d.added, []string{want}) {
				t.Fatal("wrong selection after review")
			}
		})
	}
}
