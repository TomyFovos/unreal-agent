package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/provider"
)

// Only a managed launcher knows which shared defaults and session settings
// belong to the credential store it is about to change.
type launcherConnections struct {
	connectionDirectory
	scope       subagentModelScope
	currentFile string
	configFile  string
}

var errCheckConnection = errors.New("役割と候補の設定を確認できません。接続先は削除していません")
var errRemoveConnection = errors.New("接続先を削除できません。保存先と権限を確認してください")

func (d launcherConnections) RemoveConnection(ctx context.Context, p provider.Compatible) error {
	if d.connectionDirectory == "" || d.scope.defaultFile == "" {
		return errCheckConnection
	}
	selected, err := p.Selection()
	if err != nil {
		return errRemoveConnection
	}
	// An operator can explicitly pin a compatible API as the initial
	// runtime even after switching the open conversation away from it.
	if d.configFile != "" {
		cfg, err := readServeConfiguration(d.configFile)
		if err != nil {
			return errors.New("起動設定を確認できません。接続先は削除していません")
		}
		if cfg.Runtime.Provider.Provider == selected.Provider {
			return errors.New("起動時の接続先です。先に起動設定のモデルを変更してください")
		}
	}
	// Never promote a fallback (which may have a different billing source)
	// or silently change the routing of an inactive session.
	locked := false
	err = d.scope.locked(func() error {
		locked = true
		if err := d.checkReferences(selected.Provider); err != nil {
			return err
		}
		store, err := credential.OpenLocal(string(d.connectionDirectory))
		if err != nil {
			return errRemoveConnection
		}
		err = store.WithCredential(ctx, selected.Auth, func(tx credential.Transaction) error {
			return d.removeProfile(p, selected, tx)
		})
		if err != nil {
			return errRemoveConnection
		}
		return nil
	})
	if !locked {
		return errCheckConnection
	}
	return err
}

func (d launcherConnections) checkReferences(id string) error {
	files := []string{d.scope.defaultFile, d.scope.purposeFile("")}
	entries, err := os.ReadDir(d.scope.directory())
	if err != nil {
		return errCheckConnection
	}
	for _, e := range entries {
		base := strings.TrimSuffix(e.Name(), ".purposes")
		key, ok := strings.CutSuffix(base, ".json")
		if !ok || len(key) != 2*sha256.Size {
			continue
		}
		if _, err := hex.DecodeString(key); err != nil {
			continue
		}
		files = append(files, filepath.Join(d.scope.directory(), e.Name()))
	}
	for _, path := range files {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return errCheckConnection
		}
		base, purposes := strings.CutSuffix(path, ".purposes")
		scope := "別の会話"
		switch base {
		case d.scope.defaultFile:
			scope = "今後の既定"
		case d.currentFile:
			scope = "この会話"
		}
		if purposes {
			cfg, err := readPurposeConfig(path)
			if err != nil {
				return errCheckConnection
			}
			for _, p := range cfg.Purposes {
				for i, candidate := range p.Candidates {
					if candidate.Provider == id {
						return fmt.Errorf("%s「%s」第%d候補。/model → オーケストレーション設定で解除", scope, p.Name, i+1)
					}
				}
			}
			continue
		}
		m, err := readSubagentModel(path)
		if err != nil {
			return errCheckConnection
		}
		for _, role := range subagentRoleGroups {
			if m.choice(role).Provider == id {
				return fmt.Errorf("%sの %s で使用中。subagent model set で接続先を変更", scope, role)
			}
		}
	}
	return nil
}

// Validate the exact content-addressed profile and its dedicated credential
// under the same lock used by key rotation and listing publication. Never
// delete a credential by display name, URL or provider prefix.
func (d connectionDirectory) removeProfile(p provider.Compatible, selected provider.Selection, tx credential.Transaction) error {
	if _, _, err := d.registeredModels(p); err != nil {
		return err
	}
	record, err := tx.Read()
	if err != nil && !credential.IsCode(err, "not_found") || err == nil && (record.Metadata.Reference != selected.Auth || record.Metadata.Owner != credential.Managed) {
		return errRemoveConnection
	}
	var caches []string
	for _, suffix := range []string{additionsFile, listingFile} {
		path := filepath.Join(string(d), selected.Provider+suffix)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return errRemoveConnection
		}
		caches = append(caches, path)
	}
	for _, path := range caches {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	// Unpublish last: on an interrupted removal the user can retry in /login.
	if err := tx.Remove(); err != nil {
		return err
	}
	return os.Remove(filepath.Join(string(d), selected.Provider+".profile"))
}

// A running Host still knows the providers discovered at startup. Hide a
// deleted managed route from both main and child pickers until re-registered.
func (d connectionDirectory) missingProfile(id string) bool {
	if d == "" || !provider.IsCompatible(id) {
		return false
	}
	if _, err := hex.DecodeString(strings.TrimPrefix(id, "compat-")); err != nil {
		return true
	}
	_, err := os.Lstat(filepath.Join(string(d), id+".profile"))
	return errors.Is(err, os.ErrNotExist)
}
