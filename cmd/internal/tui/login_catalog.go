package tui

import (
	"context"
	"errors"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"slices"
	"strings"
	"time"
)

// A fetch belongs to this dialog only. Closing it abandons its result rather
// than letting a slow directory overwrite a different picker.
type loginModels struct {
	fetched    []string
	fresh      map[string]bool
	when       time.Time
	selected   []string
	candidates []string
	message    string
	refresh    bool // explicit refresh of a visible list, not its initial fetch
	reselect   bool
	cancel     context.CancelFunc
}

func (m *loginModels) stop() {
	m.refresh = false
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
}

type catalogReply struct {
	ids []string
	err error
}

func (f *loginFlow) openCatalog(store ConnectionStore) {
	f.models = loginModels{}
	if d, ok := store.(modelDirectory); ok {
		f.models.fetched, f.models.when = d.CachedModels(*f.profile)
	}
	f.show(loginList)
}
func (f *loginFlow) beginFetch(store ConnectionStore) (string, error) {
	if _, ok := store.(modelDirectory); !ok {
		return "", errors.New("この接続ではモデル一覧を取得できません。")
	}
	return "fetch", nil
}
func (f *loginFlow) fetch(ctx context.Context, store ConnectionStore) <-chan catalogReply {
	d, ok := store.(modelDirectory)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	f.models.cancel = cancel
	f.catalogHint()
	p, key := *f.profile, f.secret
	ch := make(chan catalogReply, 1)
	go func() {
		defer cancel()
		ids, err := d.FetchModels(ctx, p, key)
		ch <- catalogReply{ids: ids, err: err}
	}()
	return ch
}
func (f *loginFlow) acceptCatalog(reply catalogReply) {
	m := &f.models
	refresh := m.refresh
	m.stop()
	if reply.err != nil || len(reply.ids) == 0 {
		m.message = "モデル一覧を取得できません。R で再試行してください。"
		if credential.IsCode(reply.err, "api_key_rejected") {
			m.message = "認証が拒否されました。APIキーを確認してください。"
		}
		if reply.err == nil {
			m.message = "一覧が空です。"
			if len(m.fetched) > 0 {
				m.message = "取得結果が空のため、前回の一覧を表示しています。"
			}
		}
		f.catalogHint()
		return
	}
	previous := m.candidates
	i, offset := f.picker.Selection, f.picker.Offset
	checked := len(m.selected)
	// Existing unregistered models are still available for addition, but
	// only mark IDs absent from the previous successful list as new.
	prior := make(map[string]bool, len(m.fetched))
	for _, id := range m.fetched {
		prior[id] = true
	}
	m.fresh = make(map[string]bool)
	if !f.newProfile {
		for _, id := range reply.ids {
			if !prior[id] {
				m.fresh[id] = true
			}
		}
	}
	m.fetched = slices.Clone(reply.ids)
	m.selected = slices.DeleteFunc(m.selected, func(id string) bool { return !slices.Contains(m.fetched, id) })
	m.when = time.Now()
	m.message = ""
	f.drawCatalog()
	if refresh {
		p := f.picker
		if i < len(previous) {
			// Match by the original ID, not its rendered label or former index.
			pos := slices.Index(m.candidates, previous[i])
			if pos < 0 {
				m.reselect = true
			} else {
				p.Selection = pos
			}
		} else if len(previous) > 0 || i != 0 {
			// Actions and registered rows follow the candidates. With no
			// candidates the default refresh row gives way to the first result.
			p.Selection = len(m.candidates) + i - len(previous)
		}
		p.Offset = min(offset, p.Selection)
	}
	if checked != len(m.selected) {
		m.reselect = true
	}
	if m.reselect {
		f.catalogHint()
	}
}

func (f *loginFlow) catalogHint() {
	m, p := &f.models, f.picker
	p.keys = confirmKeys
	switch {
	case m.cancel != nil:
		p.Hint = "モデル一覧を取得中…"
		p.keys = "Esc 中止"
	case m.message != "":
		p.Hint = m.message
	case m.reselect && len(m.candidates) > 0:
		p.Hint = "選択したモデルが一覧から消えました。選び直してください。"
	case len(m.selected) > 0:
		p.Hint = fmt.Sprintf("%d件を選択中　Space 選択・解除", len(m.selected))
	default:
		p.Hint = "Space 複数選択"
	}
}

func (m *loginModels) option(id string, checked bool) string {
	label := "[ ] "
	if checked {
		label = "[x] "
	}
	if m.fresh[id] {
		label += "新着　"
	}
	return label + SafeText(id)
}

func (f *loginFlow) drawCatalog() {
	m := &f.models
	p := &Picker{Kind: "login", Title: SafeText(f.profile.Name) + "　·　モデル一覧"}
	reg := f.profile.ModelIDs()
	seen := make(map[string]bool)
	for _, id := range reg {
		seen[id] = true
	}
	m.candidates = nil
	for _, id := range m.fetched {
		if seen[id] {
			continue
		}
		seen[id] = true
		m.candidates = append(m.candidates, id)
	}
	if !m.when.IsZero() {
		note := fmt.Sprintf("最終取得 %s　未登録 %d件", m.when.Local().Format("01/02 15:04"), len(m.candidates))
		if !f.newProfile && m.fresh != nil {
			count := 0
			for _, id := range m.candidates {
				if m.fresh[id] {
					count++
				}
			}
			note += fmt.Sprintf("　新着 %d 件", count)
		}
		p.Instructions = []string{note}
	}
	for _, id := range m.candidates {
		p.Options = append(p.Options, m.option(id, slices.Contains(m.selected, id)))
	}
	p.Options = append(p.Options, "R モデル一覧を更新")
	for _, id := range reg {
		label := "登録済み　" + SafeText(id)
		if !m.when.IsZero() && !slices.Contains(m.fetched, id) {
			label += "　·　今回の一覧になし"
		}
		p.Options = append(p.Options, label)
	}

	f.picker = p
	f.catalogHint()
}

func (f *loginFlow) catalogKey(ctx context.Context, k Key, store ConnectionStore) (string, error) {
	m := &f.models
	if k.Paste || m.cancel != nil {
		return "", nil
	}
	i := f.picker.Selection
	n := len(m.candidates)
	if strings.EqualFold(k.Text, "r") || k.Name == "enter" && i == n {
		m.refresh = true
		return f.beginFetch(store)
	}
	switch k.Name {
	case "up":
		f.picker.move(-1)
	case "down", "tab":
		f.picker.move(1)
	case "pageup":
		f.picker.move(-8)
	case "pagedown":
		f.picker.move(8)
	case "home":
		f.picker.Selection = 0
	case "end":
		f.picker.Selection = len(f.picker.Options) - 1
	case "enter":

		if i > n {
			f.picker.Hint = "登録済みです。/model から使用できます"
			return "", nil
		}
		if m.reselect {
			m.message = ""
			f.catalogHint()
			return "", nil
		}
		ids := m.selected
		if len(ids) == 0 {
			ids = []string{m.candidates[i]}
		}
		return f.registerModels(ctx, store, ids)
	}
	if (k.Text == " " || k.Name == "space") && i < n {
		m.message = ""
		id := m.candidates[i]
		j := slices.Index(m.selected, id)
		if j >= 0 {
			m.selected = slices.Delete(m.selected, j, j+1)
		} else {
			m.selected = append(m.selected, id)
		}
		f.picker.Options[i] = m.option(id, j < 0)
		m.reselect = false
		f.catalogHint()
	} else if m.reselect {
		switch k.Name {
		case "up", "down", "tab", "pageup", "pagedown", "home", "end":
			m.reselect = false
			m.message = ""
			f.catalogHint()
		}
	}
	return "", nil
}
func (f *loginFlow) registerModels(ctx context.Context, store ConnectionStore, raw []string) (string, error) {
	ids := slices.Clone(raw)
	for i := range ids {
		ids[i] = strings.TrimSpace(ids[i])
	}
	p := *f.profile
	check := p
	check.Models = slices.Concat(p.ModelIDs(), ids)
	check.AdditionalModels = nil
	if _, err := check.Selection(); err != nil {
		return "", err
	}
	if f.newProfile {
		if err := store.SaveKey(ctx, &check, f.secret); err != nil {
			return "", err
		}
		f.profile = &check
		return "saved", nil
	}
	d, ok := store.(modelDirectory)
	if !ok {
		return "", errors.New("この接続ではモデルを追加できません")
	}
	if err := d.AddModels(ctx, p, ids); err != nil {
		return "", err
	}
	f.profile.AdditionalModels = slices.Concat(p.AdditionalModels, ids)
	if f.manual {
		return "saved", nil
	}
	f.models.selected = nil
	f.models.reselect = false
	f.models.message = fmt.Sprintf("%d 件を追加しました。使用中のモデルは維持します", len(ids))
	f.show(loginList)
	return "added", nil
}
