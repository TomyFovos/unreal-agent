package tui

import (
	"errors"
	"slices"

	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

const modelVersionsLabel = "表示するモデルの世代"

func sessionActionPicker(cmd string, id session.ID) *Picker {
	action, detail := "会話を再開", "停止中の会話や利用制限による待機を再開します"
	if cmd == "/detach" {
		action = "画面を閉じる"
		detail = "実行中の作業はそのまま継続します"
	}
	return &Picker{Kind: "session-action", Title: action + "　·　" + SafeText(string(id)), Hint: detail, Options: []string{action, "操作をやめる"}, Commands: []string{cmd}}
}

func (p *Picker) withProviderActions(c Config) {
	if c.RefreshModelCatalog != nil {
		p.Options = append(p.Options, "接続先を再検出")
	}
	if c.ModelVersions != nil {
		p.versionIndex = len(p.Options)
		p.Options = append(p.Options, modelVersionsLabel)
	}
}

func (p *Picker) withModelActions(store ConnectionStore) {
	if _, ok := store.(modelDirectory); !ok || !provider.IsCompatible(p.Provider) {
		return
	}
	p.localModels = true
	p.Options = append(p.Options, "R モデル一覧を更新")

}
func catalogFor(store ConnectionStore, back *Picker) (*loginFlow, error) {
	f := newLogin(store)
	for i, p := range f.profiles {
		sel, err := p.Selection()
		if err == nil && sel.Provider == back.Provider {
			f.profile = &f.profiles[i]
			f.back = back
			f.openCatalog(store)
			return f, nil
		}
	}
	return nil, errors.New("接続設定を読み込めません。/login で確認してください")
}

// Keep the existing picker and revision. Only explicitly registered additions
// become selectable. Neither the active model nor a pending switch is touched.
func updateRegistered(p *Picker, profile *provider.Compatible) {
	p.Options = p.Options[:len(p.Catalog.Models)]
	for _, id := range profile.ModelIDs() {
		if slices.ContainsFunc(p.Catalog.Models, func(m modelcatalog.Model) bool { return m.ID == id }) {
			continue
		}
		p.Catalog.Models = append(p.Catalog.Models, modelcatalog.OpenAIModel(id, profile.Protocol == provider.Responses))
		p.Options = append(p.Options, SafeText(id))
		p.Selection = len(p.Options) - 1
	}
	p.Options = append(p.Options, "R モデル一覧を更新")
}
