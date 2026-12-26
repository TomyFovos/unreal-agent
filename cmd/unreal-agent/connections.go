package main

import (
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

// The TUI runs on the local launching terminal. Write directly to the same
// store as this launch, never through a model request or a Session command.
type connectionDirectory string
type launcherConnectionKey struct{}

// A broken profile cannot hide unrelated connections. Only a short
// content ID is shown: malformed profile bytes can contain secrets.
type profileWarning struct{ id string }

func (w *profileWarning) Error() string {
	return "互換接続 " + w.id + " の設定を読み取れません。/login から同じ設定で再登録してください"
}

func (d connectionDirectory) Profiles() ([]provider.Compatible, error) {
	if d == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(string(d))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("接続設定を読み取れません")
	}
	var out []provider.Compatible
	var warning error
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".profile")
		if !ok || !provider.IsCompatible(id) {
			continue
		}
		if _, err := credential.OpenLocal(string(d)); err != nil {
			return nil, err
		}
		if _, err := hex.DecodeString(strings.TrimPrefix(id, "compat-")); err != nil {
			continue
		}
		warn := func() {
			if warning == nil {
				warning = &profileWarning{id: id[:15]}
			}
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
			warn()
			continue
		}
		raw, err := os.ReadFile(filepath.Join(string(d), e.Name()))
		var p provider.Compatible
		if err != nil || json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)) != nil {
			warn()
			continue
		}
		s, err := p.Selection()
		if err != nil || s.Provider != id {
			warn()
			continue
		}
		p.AdditionalModels = d.additionalModels(id)
		out = append(out, p)
	}
	return out, warning
}

func (d connectionDirectory) SaveKey(ctx context.Context, p *provider.Compatible, key credential.Secret) error {
	if d == "" {
		return errors.New("起動設定に認証情報の保存先がありません")
	}
	ref := openCodeGoKey
	if p == nil && !buildfeatures.OpenCodeGoEnabled {
		return buildfeatures.ErrOpenCodeGoDisabled
	}
	var selected provider.Selection
	if p != nil {
		var err error
		selected, err = p.Selection()
		if err != nil {
			return err
		}
		ref = selected.Auth
	}
	store, err := credential.OpenLocal(string(d))
	if err != nil {
		return errors.New("認証情報の保存先と権限を確認してください")
	}
	// Publish a new profile only once its printable key can be accepted.
	if key.Reveal() == "" || strings.IndexFunc(key.Reveal(), func(r rune) bool { return r <= ' ' || r > '~' }) >= 0 {
		return errors.New("API キーに空白や改行がないか確認してください")
	}
	var pending, path string
	if p != nil {
		profiles, err := d.Profiles()
		var warning *profileWarning
		if err != nil && !errors.As(err, &warning) {
			return err
		}
		for _, old := range profiles {
			original, _ := old.Selection()
			if strings.EqualFold(old.Name, p.Name) && original.Provider != ref.Provider {
				return errors.New("この接続名は使用中です。別の名前を指定してください")
			}
		}
		path = filepath.Join(string(d), ref.Provider+".profile")
		if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() || err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errors.New("互換サービスの保存先を確認してください")
		}
		f, err := os.CreateTemp(string(d), ".profile-*")
		if err != nil {
			return errors.New("接続設定の保存先を確認してください")
		}
		defer os.Remove(f.Name())
		_, err = f.WriteString(selected.Source)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			return errors.New("接続設定を保存できません")
		}
		pending = f.Name()
	}
	// Publish the key and profile within one lock so a concurrent /login
	// deletion cannot interleave between these two writes.
	partial := false
	err = store.WithCredential(ctx, ref, func(tx credential.Transaction) error {
		if err := tx.Write(credential.Record{Metadata: credential.Metadata{Reference: ref}, Material: credential.Material{Token: key, Owner: credential.Managed}}); err != nil {
			return err
		}
		if pending != "" {
			partial = true
			return os.Rename(pending, path)
		}
		return nil
	})
	if err != nil {
		if partial {
			return errors.New("キーを保存しましたが接続設定を保存できません")
		}
		return errors.New("API キーを保存できません。入力と保存先の権限を確認してください")
	}
	return nil
}

func registerCompatible(config *serveConfiguration, dir string) {
	d := connectionDirectory(dir)
	// First-run runtime.json can contain a snapshot of previously discovered
	// profiles. Do not resurrect deleted connections on the next launch.
	for id := range config.Providers {
		if d.missingProfile(id) {
			delete(config.Providers, id)
		}
	}
	profiles, err := d.Profiles()
	if err != nil {
		var warning *profileWarning
		if !errors.As(err, &warning) {
			config.providerDiagnostics = append(config.providerDiagnostics, "互換サービスの接続設定を確認してください")
			return
		}
		config.providerDiagnostics = append(config.providerDiagnostics, warning.Error())
	}
	for _, p := range profiles {
		s, _ := p.Selection()
		if config.Runtime.Provider.Provider != s.Provider {
			config.Providers[s.Provider] = agentrunner.ProviderRuntime{Provider: s}
		}
		config.providerStatuses = append(config.providerStatuses, modelcatalog.Provider{ID: s.Provider, Name: p.Name, Availability: "available"})
		// Like OpenCode Go, include only the configured inference origin at
		// startup. The live policy is never expanded by a /model refresh.
		u, _ := url.Parse(s.Endpoint)
		origin := u.Scheme + "://" + u.Host
		if !slices.Contains(config.Permissions.NetworkOrigins, origin) {
			config.Permissions.NetworkOrigins = append(slices.Clone(config.Permissions.NetworkOrigins), origin)
		}
	}
}

func compatibleCatalog(p provider.Compatible) modelcatalog.Catalog {
	c := modelcatalog.Catalog{Available: true, Authoritative: true, Source: p.Name}
	for _, id := range p.ModelIDs() {
		c.Models = append(c.Models, modelcatalog.OpenAIModel(id, p.Protocol == provider.Responses))
	}
	return c
}
