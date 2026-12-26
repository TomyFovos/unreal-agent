package tui

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

// ConnectionStore belongs to the local launching process. Secrets never
// become arguments, chat input, Host commands or picker text.
type ConnectionStore interface {
	Profiles() ([]provider.Compatible, error)
	SaveKey(context.Context, *provider.Compatible, credential.Secret) error
}
type modelDirectory interface {
	FetchModels(context.Context, provider.Compatible, credential.Secret) ([]string, error)
	AddModels(context.Context, provider.Compatible, []string) error
	CachedModels(provider.Compatible) ([]string, time.Time)
}

const addCompatible = "local-add-compatible"
const configureGo = "local-opencode-go"

func connectionChoices(providers []modelcatalog.Provider) []modelcatalog.Provider {
	out := slices.Clone(providers)
	if buildfeatures.OpenCodeGoEnabled && !slices.ContainsFunc(out, func(p modelcatalog.Provider) bool { return p.ID == "opencode-go" }) {
		out = append(out, modelcatalog.Provider{ID: configureGo, Name: "OpenCode Go", Availability: "キーを設定"})
	}
	return append(out, modelcatalog.Provider{ID: addCompatible, Name: "＋ その他の互換サービス", Availability: "接続を追加"})
}

type loginStage int

const (
	loginMenu loginStage = iota
	loginURL
	loginName
	loginKey
	loginManage
	loginDelete
	loginList
	loginManual
)

type loginFlow struct {
	manual             bool
	stage              loginStage
	choices            []string
	profiles           []provider.Compatible
	profile            *provider.Compatible
	picker, menu, back *Picker
	field              Editor
	newProfile         bool
	removable          bool
	secret             credential.Secret
	models             loginModels
}

func newLogin(store ConnectionStore) *loginFlow {
	f := &loginFlow{picker: &Picker{Kind: "login", Title: "ログインと接続設定"}}
	f.menu = f.picker
	_, f.removable = store.(connectionRemover)
	add := func(id, name string) {
		f.choices = append(f.choices, id)
		f.picker.Options = append(f.picker.Options, name)
	}
	add("codex", "ChatGPT　·　公式ログイン")
	add("claude", "Claude　·　公式ログイン")
	add("copilot", "GitHub Copilot　·　公式ログイン")
	if store != nil {
		if buildfeatures.OpenCodeGoEnabled {
			add(configureGo, "OpenCode Go　·　API キーを設定・変更")
		}
		add(addCompatible, "＋ その他の互換サービス　·　接続を追加")
		profiles, err := store.Profiles()
		if err != nil {
			f.picker.Hint = SafeText(err.Error())
		}
		f.profiles = profiles
		for _, p := range profiles {
			label := SafeText(p.Name) + "　·　モデル管理・キー変更"
			if f.removable {
				label += "・削除"
			}
			add("existing", label)
		}
	}
	return f
}

// manualLogin is reachable by direct command only. Keys still go
// through the private editor, never the chat or command line.
func manualLogin(store ConnectionStore) *loginFlow {
	f := newLogin(store)
	f.manual = true
	f.picker.Title = "モデル ID を手動で追加"
	f.choices = []string{addCompatible}
	f.picker.Options = []string{"＋ その他の互換サービス　·　接続を追加"}
	for _, p := range f.profiles {
		f.choices = append(f.choices, "existing")
		f.picker.Options = append(f.picker.Options, SafeText(p.Name))
	}
	return f
}

func (f *loginFlow) reset() {
	f.field.Clear()
	f.secret = credential.Secret{}
	f.models.stop()
}
func (f *loginFlow) show(stage loginStage) {
	f.field.Clear()
	f.stage = stage
	p := &Picker{Kind: "login", keys: advanceKeys}
	switch stage {
	case loginMenu:
		f.reset()
		f.profile = nil
		f.newProfile = false
		f.models = loginModels{}
		f.picker = f.menu
		return
	case loginURL:
		p.Title = "接続先 URL　·　提供元のリクエスト先を貼り付け"
		p.Hint = "URL のみ入力　·　キーやコマンド全体は貼り付けないでください"
		if f.profile.BaseURL != "" {
			f.field.replace(f.profile.BaseURL + "/" + f.profile.Protocol)
			f.field.Apply(Key{Name: "selectall"})
		}
	case loginName:
		p.Title = "接続先の表示名　·　/model に表示する名前"
		p.Instructions = []string{SafeText(f.profile.BaseURL)}
		f.field.replace(f.profile.Name)
		f.field.Apply(Key{Name: "selectall"})
	case loginKey:
		p.Title = "OpenCode Go　·　API キー"
		p.Footer = []string{"OpenCode 側の Extra Usage がオンの場合、上限超過分は従量課金です。"}
		p.Hint = "キーは表示されません"
		p.keys = confirmKeys
		if f.profile != nil {
			p.Title = SafeText(f.profile.Name) + "　·　API キー"
			p.Instructions = []string{"送信先　" + SafeText(f.profile.BaseURL)}
			p.Footer = []string{"選択した接続先の料金が適用されます。"}
			if f.newProfile {
				p.keys = advanceKeys
			}
		}
	case loginManage:
		p.Title = SafeText(f.profile.Name) + "　·　接続設定"
		p.Instructions = []string{SafeText(f.profile.BaseURL)}
		p.Options = []string{"モデル一覧・更新", "API キーを変更"}
		if f.removable {
			p.Options = append(p.Options, "接続先を削除")
		}
	case loginDelete:
		p.Title = "接続先削除確認"
		p.Instructions = []string{SafeText(f.profile.Name) + "　·　" + SafeText(f.profile.BaseURL),
			"この端末の専用 API キー、モデル一覧、接続先の印も削除します。",
			"使用中、または候補に設定している接続先は削除できません。"}
		p.Options = []string{"取消", "削除する"}
		p.keys = confirmKeys
	case loginManual:
		p.Title = SafeText(f.profile.Name) + "　·　モデル ID を手動で追加"
		p.Hint = "複数はカンマ区切り"
		p.keys = confirmKeys
	case loginList:
		f.drawCatalog()
		return
	}
	f.picker = p
	f.renderField()
}
func (f *loginFlow) renderField() {
	if f.stage != loginName && f.stage != loginURL && f.stage != loginKey && f.stage != loginManual {
		return
	}
	v := ""
	if f.stage == loginKey {
		v = strings.Repeat("*", min(len(f.field.data), 32)) + "▏"
	} else {
		if f.stage == loginURL && sensitiveAddress(f.field.Text()) {
			v = "認証情報やクエリを含む URL は使用できません"
		} else {
			v = SafeText(string(f.field.data[:f.field.cursor])) + "▏" + SafeText(string(f.field.data[f.field.cursor:]))
			if f.field.Selected {
				v = "［" + SafeText(f.field.Text()) + "］"
			}
		}
	}
	f.picker.Options = []string{v}
}
func sensitiveAddress(text string) bool {
	return strings.ContainsAny(text, "@?#") || strings.ContainsAny(strings.TrimSpace(text), " \t")
}
func (f *loginFlow) choose(id string) string {
	switch id {
	case configureGo:
		f.show(loginKey)
	case addCompatible:
		f.profile = &provider.Compatible{}
		f.newProfile = true
		f.show(loginURL)
	case "existing":
		i := f.picker.Selection - (len(f.choices) - len(f.profiles))
		f.profile = &f.profiles[i]
		if f.manual {
			f.show(loginManual)
		} else {
			f.show(loginManage)
		}
	default:
		return id
	}
	return ""
}

// Parse only an exact endpoint suffix, retaining the entire deployment prefix.
// A models listing or a failed request cannot prove a wire format.
func connectionURL(text string, known []provider.Compatible) (provider.Compatible, error) {
	raw := strings.TrimRight(text, "/")
	invalid := errors.New("接続先の URL だけを入力してください（認証情報・クエリなし）")
	u, err := url.Parse(raw)
	if err != nil || sensitiveAddress(raw) || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return provider.Compatible{}, invalid
	}
	p := provider.Compatible{Name: u.Hostname(), BaseURL: raw, Models: []string{"model"}}
	for _, v := range []string{provider.ChatCompletions, provider.Responses} {
		if base, ok := strings.CutSuffix(raw, "/"+v); ok {
			p.BaseURL = base
			p.Protocol = v
			break
		}
	}
	if p.Protocol == "" {
		for _, old := range known {
			if old.BaseURL != raw {
				continue
			}
			if p.Protocol != "" && p.Protocol != old.Protocol {
				p.Protocol = ""
				break
			}
			p.Protocol = old.Protocol
		}
	}
	check := p
	if check.Protocol == "" {
		check.Protocol = provider.Responses
	}
	if _, err := check.Selection(); err != nil {
		return provider.Compatible{}, err
	}
	if p.Protocol == "" {
		return provider.Compatible{}, errors.New("提供元の使用例にあるリクエスト URL を末尾まで貼り付けてください")
	}
	p.Models = nil
	return p, nil
}

func (f *loginFlow) previous() string {
	if f.models.cancel != nil {
		f.models.stop()
		f.catalogHint()
		return ""
	}
	switch f.stage {
	case loginList:
		if f.newProfile {
			f.secret = credential.Secret{}
			f.show(loginKey)
		} else if f.back != nil {
			return "cancel"
		} else {
			f.show(loginManage)
		}
	case loginManual:
		if f.newProfile {
			f.secret = credential.Secret{}
			f.show(loginKey)
		} else {
			f.show(loginMenu)
		}
	case loginKey:
		if f.newProfile {
			f.show(loginName)
		} else if f.profile != nil {
			f.show(loginManage)
		} else if f.back != nil {
			return "cancel"
		} else {
			f.show(loginMenu)
		}
	case loginName:
		f.show(loginURL)
	case loginDelete:
		f.show(loginManage)
		f.picker.Selection = 2
	case loginURL, loginManage:
		if f.back != nil {
			return "cancel"
		}
		f.show(loginMenu)
	default:
		return "cancel"
	}
	return ""
}

func (f *loginFlow) key(ctx context.Context, k Key, store ConnectionStore) (string, error) {
	if !k.Paste {
		if k.Name == "cancel" {
			f.reset()
			return "cancel", nil
		}
		if k.Name == "escape" {
			return f.previous(), nil
		}
	}
	if f.stage == loginList {
		return f.catalogKey(ctx, k, store)
	}
	if f.stage == loginMenu || f.stage == loginManage || f.stage == loginDelete {
		if k.Paste {
			return "", nil
		}
		switch k.Name {
		case "up":
			f.picker.move(-1)
		case "down", "tab":
			f.picker.move(1)
		case "enter":
			if f.stage == loginMenu {
				return f.choose(f.choices[f.picker.Selection]), nil
			}
			if f.stage == loginDelete {
				if f.picker.Selection == 1 {
					f.picker.Selection = 0
					return "delete", nil
				}
				return f.previous(), nil
			}
			if f.picker.Selection == 2 && f.removable {
				f.show(loginDelete)
			} else if f.picker.Selection == 1 {
				f.show(loginKey)
			} else {
				f.openCatalog(store)
			}
		}
		return "", nil
	}
	if k.Name != "enter" || k.Paste {
		if k.Paste {
			k.Text = strings.TrimSpace(k.Text)
		}
		if strings.IndexFunc(k.Text, unicode.IsControl) >= 0 {
			return "", errors.New("改行を含まない値を入力してください")
		}
		// Do not materialize a long-paste marker (or store a key in the paste history).
		k.Paste = false
		f.field.Apply(k)
		f.renderField()
		return "", nil
	}
	text := strings.TrimSpace(f.field.Text())
	if text == "" {
		return "", errors.New("値を入力してください")
	}
	switch f.stage {
	case loginURL:
		p, err := connectionURL(text, f.profiles)
		if err != nil {
			return "", err
		}
		if p.BaseURL == f.profile.BaseURL && p.Protocol == f.profile.Protocol {
			p.Name = f.profile.Name
		}
		f.profile = &p
		f.show(loginName)
	case loginName:
		for _, old := range f.profiles {
			if strings.EqualFold(old.Name, text) {
				f.field.Apply(Key{Name: "selectall"})
				f.renderField()
				return "", errors.New("この表示名は使用中です。別の名前を入力するか、APIキーを変更する場合は登録済みの接続先を選んでください。")
			}
		}
		check := *f.profile
		check.Name = text
		check.Models = []string{"model"}
		if _, err := check.Selection(); err != nil {
			return "", err
		}
		f.profile.Name = text
		f.show(loginKey)
	case loginManual:
		return f.registerModels(ctx, store, strings.Split(text, ","))
	case loginKey:
		f.field.Clear()
		f.renderField()
		if store == nil {
			return "", errors.New("認証情報の保存先がありません")
		}
		if f.newProfile {
			f.secret = credential.NewSecret(text)
			if f.manual {
				f.show(loginManual)
				return "", nil
			}
			f.models = loginModels{}
			f.show(loginList)
			return f.beginFetch(store)
		}
		if err := store.SaveKey(ctx, f.profile, credential.NewSecret(text)); err != nil {
			return "", err
		}
		return "saved", nil
	}
	return "", nil
}
