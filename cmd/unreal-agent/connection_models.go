package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
)

// The .profile file remains byte-for-byte the original credential binding.
// A remote listing is untrusted. Only explicit additions can enter a runtime
// catalog. Even renaming a listing file must not promote its models.
const (
	additionsFile = ".added-models"
	listingFile   = ".listed-models"
)

type localModels struct {
	Provider    string
	Kind        string
	IDs         []string
	FetchedAt   time.Time `json:",omitzero"`
	KeyRevision uint64    `json:",omitzero"`
}

var errModelsStorage = errors.New("モデル一覧の保存先と権限を確認してください")

func (d connectionDirectory) readModels(id, kind string) (localModels, error) {
	var m localModels
	if d == "" || !provider.IsCompatible(id) || strings.ContainsAny(id, "/\\") {
		return m, errModelsStorage
	}
	path := filepath.Join(string(d), id+kind)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 1<<20 {
		return m, errModelsStorage
	}
	if _, err := credential.OpenLocal(string(d)); err != nil {
		return m, errModelsStorage
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)) != nil || m.Provider != id || m.Kind != kind || len(m.IDs) == 0 || (kind == listingFile) == m.FetchedAt.IsZero() {
		return localModels{}, errModelsStorage
	}
	if err := provider.ValidateCompatibleModels(m.IDs); err != nil {
		return localModels{}, errModelsStorage
	}
	return m, nil
}

func (d connectionDirectory) writeModels(m localModels) error {
	raw, err := json.Marshal(m)
	if err != nil || len(raw) > 1<<20 {
		return errModelsStorage
	}
	f, err := os.CreateTemp(string(d), ".models-*")
	if err != nil {
		return errModelsStorage
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if errors.Join(err, f.Sync(), f.Close()) != nil || os.Rename(f.Name(), filepath.Join(string(d), m.Provider+m.Kind)) != nil {
		return errModelsStorage
	}
	return nil
}

func (d connectionDirectory) additionalModels(id string) []string {
	m, _ := d.readModels(id, additionsFile)
	return m.IDs
}

func (d connectionDirectory) CachedModels(p provider.Compatible) ([]string, time.Time) {
	s, err := p.Selection()
	if err != nil {
		return nil, time.Time{}
	}
	m, _ := d.readModels(s.Provider, listingFile)
	if m.KeyRevision == 0 {
		return nil, time.Time{}
	}
	// A rotated key can belong to another account on the same URL.
	// Do not display the previous account's listing for the new key.
	store, err := credential.OpenLocal(string(d))
	if err != nil {
		return nil, time.Time{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if err = withModelKey(ctx, store, s.Auth, func(r credential.Record) error {
		if r.Metadata.Revision != m.KeyRevision {
			return errModelsStorage
		}
		return nil
	}); err != nil {
		return nil, time.Time{}
	}
	return m.IDs, m.FetchedAt
}

func withModelKey(ctx context.Context, store *credential.Local, ref credential.Reference, do func(credential.Record) error) error {
	return store.WithCredential(ctx, ref, func(tx credential.Transaction) error {
		record, err := tx.Read()
		if err != nil || record.Metadata.Reference != ref {
			return errors.New("接続先の API キーを設定してください")
		}
		return do(record)
	})
}

func (d connectionDirectory) registeredModels(p provider.Compatible) (provider.Selection, *credential.Local, error) {
	s, err := p.Selection()
	if err != nil {
		return s, nil, err
	}
	profiles, _ := d.Profiles()
	for _, saved := range profiles {
		known, _ := saved.Selection()
		if known.Provider == s.Provider && known.Source == s.Source {
			store, err := credential.OpenLocal(string(d))
			if err != nil {
				return s, nil, errModelsStorage
			}
			return s, store, nil
		}
	}
	return s, nil, errors.New("接続先が変更されました。接続設定を開き直してください")
}

// AddModels accepts manual and explicitly selected IDs. Serialize with other
// writers of this connection (including key rotation) and merge stale views.
func (d connectionDirectory) AddModels(ctx context.Context, p provider.Compatible, ids []string) error {
	if err := provider.ValidateCompatibleModels(ids); err != nil {
		return err
	}
	s, store, err := d.registeredModels(p)
	if err != nil {
		return err
	}
	return withModelKey(ctx, store, s.Auth, func(record credential.Record) error {
		m, err := d.readModels(s.Provider, additionsFile)
		if err != nil {
			return err
		}
		m.Provider, m.Kind = s.Provider, additionsFile
		known := make(map[string]bool, len(m.IDs)+len(p.Models))
		for _, id := range p.Models {
			known[id] = true
		}
		for _, id := range m.IDs {
			known[id] = true
		}
		for _, id := range ids {
			if strings.Contains(id, record.Material.Token.Reveal()) {
				return errors.New("モデル ID を確認してください")
			}
			if !known[id] {
				m.IDs = append(m.IDs, id)
			}
		}
		if len(m.IDs) == 0 {
			return nil
		}
		return d.writeModels(m)
	})
}

// FetchModels is a user-triggered read from just this endpoint. A key
// entered on the registration screen has no persistent binding yet.
func (d connectionDirectory) FetchModels(ctx context.Context, p provider.Compatible, key credential.Secret) ([]string, error) {
	var registered provider.Selection
	var store *credential.Local
	var revision uint64
	if key.Reveal() == "" {
		var err error
		registered, store, err = d.registeredModels(p)
		if err != nil {
			return nil, err
		}
		err = withModelKey(ctx, store, registered.Auth, func(r credential.Record) error {
			key, revision = r.Material.Token, r.Metadata.Revision
			return nil
		})
		if err != nil {
			return nil, err
		}
	} else {
		if len(p.Models) == 0 {
			p.Models = []string{"model"}
		}
		if _, err := p.Selection(); err != nil {
			return nil, err
		}
		if strings.IndexFunc(key.Reveal(), func(r rune) bool { return r <= ' ' || r > '~' }) >= 0 {
			return nil, errors.New("API キーに空白や改行がないか確認してください")
		}
	}
	c, err := modelcatalog.OpenAI(ctx, p.BaseURL, key, &http.Client{Timeout: 15 * time.Second})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if credential.IsCode(err, "api_key_rejected") {
			return nil, err
		}
		return nil, errors.New("モデル一覧を取得できません。再試行するか手動で追加してください")
	}
	var ids []string
	for _, m := range c.Models {
		if len(m.ID) <= 128 {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("利用できるモデルが見つかりません。手動で追加できます")
	}
	if registered.Provider != "" {
		// The network wait must not hold the key lock. Recheck the binding
		// before publishing results if the account changed during the fetch.
		err = withModelKey(ctx, store, registered.Auth, func(r credential.Record) error {
			if r.Metadata.Revision != revision || r.Material.Token.Reveal() != key.Reveal() {
				return errors.New("API キーが変更されました。もう一度更新してください")
			}
			return d.writeModels(localModels{Provider: registered.Provider, Kind: listingFile, IDs: ids, FetchedAt: c.FetchedAt.UTC(), KeyRevision: revision})
		})
		if err != nil {
			return nil, err
		}
	}
	return ids, nil
}
