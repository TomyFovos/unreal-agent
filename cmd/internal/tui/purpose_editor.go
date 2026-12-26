package tui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/internal/usertext"
)

// UnconfirmedChoice means the host may have applied the selection.
// Do not retry it through another provider.
type UnconfirmedChoice struct{ Err error }

func (e *UnconfirmedChoice) Error() string { return e.Err.Error() }
func (e *UnconfirmedChoice) Unwrap() error { return e.Err }

// Passing nil reads settings; saving returns the new snapshot and revision.
// Changing a live Session's main model is always a separate, explicit action.
type PurposeSettingsFunc func(context.Context, string, bool, *orchestration.Config) (orchestration.Settings, error)

const purposeMenuID = "local-orchestration-settings"
const purposeApplyID = "local-orchestration-main"

// A new Session inherits its main candidate list at creation. Expose a
// shortcut here without changing the launcher selection, reading API
// catalogs at startup or switching an existing conversation on resume.
func purposeMenu(ctx context.Context, c Config, s Snapshot, providers []modelcatalog.Provider) []modelcatalog.Provider {
	rows := append(slices.Clone(providers), modelcatalog.Provider{ID: purposeMenuID, Name: "オーケストレーション", Availability: "モデル・役割・親子関係・並列数を設定"})
	if s.Selection == nil || c.SelectModel == nil {
		return rows
	}
	cfg, err := c.PurposeSettings(ctx, s.Generation, false, nil)
	if err != nil {
		return rows
	}
	return withMainShortcut(rows, s, firstMain(cfg.Config))
}

func withMainShortcut(rows []modelcatalog.Provider, s Snapshot, first orchestration.Choice) []modelcatalog.Provider {
	active := s.Selection
	if s.PendingSelection != nil {
		active = s.PendingSelection
	}
	if active != nil && first.Provider != "" && (active.Provider != first.Provider || active.Model != first.Model || active.Effort != first.Effort || active.Fast != first.Fast) {
		rows = append(rows, modelcatalog.Provider{ID: purposeApplyID, Name: "メイン第1候補を確認・適用", Availability: formatChoice(first)})
	}
	return rows
}

type purposeEditor struct {
	ctx                         context.Context
	cancel                      context.CancelFunc
	updates                     chan<- purposeUpdate
	settings                    PurposeSettingsFunc
	fetch                       func(context.Context, string, bool) (modelcatalog.Catalog, error)
	selectMain                  func(context.Context, string, uint64, sessionstore.RuntimeSelection) error
	generation                  string
	canApply                    bool
	savedMain                   *orchestration.Choice
	picker, back                *Picker
	providers                   []modelcatalog.Provider
	pending                     map[string]bool
	defaults                    bool
	original                    orchestration.Settings
	draft                       orchestration.Config
	page, field, query, message string
	input                       Editor
	index, column               int
	reviewIndex                 int
	reviewEdit                  orchestration.Review
	rows                        []candidateRow
	desired                     map[[2]string]orchestration.Choice
	busy, quick                 bool
}

type purposeUpdate struct {
	owner         *purposeEditor
	settings      orchestration.Settings
	err           error
	provider      string
	catalog       modelcatalog.Catalog
	save, applied bool
	appliedChoice orchestration.Choice
}

type candidateRow struct {
	provider string
	label    string
	model    modelcatalog.Model
	offline  bool
}

func (r candidateRow) id() [2]string { return [2]string{r.provider, r.model.ID} }

func newPurposeEditor(ctx context.Context, c Config, back *Picker, s Snapshot, updates chan<- purposeUpdate) *purposeEditor {
	ctx, cancel := context.WithCancel(ctx)
	e := &purposeEditor{ctx: ctx, cancel: cancel, updates: updates, settings: c.PurposeSettings, fetch: c.ProviderCatalog, selectMain: c.SelectModel, generation: s.Generation, canApply: s.Selection != nil && c.SelectModel != nil, back: back, picker: &Picker{}, page: "scope", pending: map[string]bool{}}
	for _, p := range back.Providers {
		if p.ID == purposeMenuID || p.ID == purposeApplyID || p.ID == addCompatible || p.ID == configureGo {
			continue
		}
		e.providers = append(e.providers, p)
	}
	e.redraw()
	return e
}

func (e *purposeEditor) send(update purposeUpdate) {
	update.owner = e
	select {
	case <-e.ctx.Done():
	case e.updates <- update:
	}
}

// Opening the provider menu alone never reads explicit API catalogs. Once
// the user enters this editor, new connections resolve independently.
func (e *purposeEditor) load() {
	e.defaults = e.picker.Selection == 1
	e.busy = true
	e.message = "用途を読み込んでいます"
	go func() {
		settings, err := e.settings(e.ctx, e.generation, e.defaults, nil)
		e.send(purposeUpdate{settings: settings, err: err})
	}()
	if e.quick {
		return
	}
	for _, p := range e.providers {
		if p.Availability != "available" || len(p.Catalog.Models) > 0 || e.fetch == nil || e.pending[p.ID] {
			continue
		}
		e.pending[p.ID] = true
		go func() {
			c, err := e.fetch(e.ctx, p.ID, false)
			e.send(purposeUpdate{provider: p.ID, catalog: c, err: err})
		}()
	}
}

func (e *purposeEditor) accept(u purposeUpdate) {
	if u.provider != "" {
		delete(e.pending, u.provider)
		for i, p := range e.providers {
			if p.ID == u.provider {
				if u.err != nil || !u.catalog.Available {
					e.providers[i].Availability = "unavailable"
				} else {
					e.providers[i].Catalog = u.catalog
				}
			}
		}
		e.redraw()
		return
	}
	e.busy = false
	quick := e.quick
	e.quick = false
	if u.settings.Config.Version != 0 {
		e.original = u.settings
		e.draft = u.settings.Config.Clone()
		if !u.save {
			e.index, e.column = 0, 0
		}
		e.show("roles", e.index)
		if quick && !u.save {
			e.show("apply", 0)
		}
		e.message = ""
		if u.save {
			if !e.defaults {
				first := e.first()
				e.savedMain = &first
			}
			e.message = "設定を保存しました。現在のメインは切り替わりません。"
		}
		if u.applied {
			e.message = "設定を保存しました。次の応答から指定したモデルを使用します。"
			if u.appliedChoice != e.first() {
				e.message = "許可した候補に切替　" + SafeText(formatChoice(u.appliedChoice)) + "　·　次の応答から使用"
			}
			// The provider picker has a stale revision. Reopen /model to do
			// another switch rather than assuming which runtime was applied.
			e.canApply = false
			// This snapshot predates the selection request. Do not describe
			// it as the current runtime after we hand off to the Host.
			e.original.Inherited = maps.Clone(e.original.Inherited)
			delete(e.original.Inherited, "main")
			e.back = nil
		}
	}
	if u.err != nil {
		e.message = SafeText(u.err.Error())
		if u.save && u.settings.Config.Version != 0 {
			var unknown *UnconfirmedChoice
			if errors.As(u.err, &unknown) || errors.Is(u.err, context.Canceled) || errors.Is(u.err, context.DeadlineExceeded) {
				e.message = "設定を保存しました。モデルの切替結果を確認できませんでした。"
			} else {
				e.message = "設定を保存しましたが、モデルの切替に失敗しました。" + usertext.Failure("", u.err.Error(), e.first().Provider)
			}
		}
	}
	e.redraw()
}

// Refresh the shortcut from the saved session, never from unsaved edits
// or future defaults. Keep all provider rows and the original switch revision.
func (e *purposeEditor) returnPicker(c Config, s Snapshot) *Picker {
	back := e.back
	if back == nil || !e.canApply || e.savedMain == nil {
		return back
	}
	rows := slices.DeleteFunc(slices.Clone(back.Providers), func(p modelcatalog.Provider) bool { return p.ID == purposeApplyID })
	next := providerPicker(withMainShortcut(rows, s, *e.savedMain), s.Selection)
	next.withProviderActions(c)
	next.Revision = back.Revision
	next.Selection = min(back.Selection, len(next.Providers)-1)
	next.Offset = min(back.Offset, next.Selection)
	return next
}

func (e *purposeEditor) save(apply bool) {
	if err := e.draft.Validate(); err != nil {
		e.message = err.Error()
		return
	}
	cfg := e.draft.Clone()
	var main orchestration.Choice
	if apply {
		main = e.first()
		if e.defaults || !e.canApply || main.Provider == "" {
			e.message = "この会話のメイン統括に候補を登録してください"
			return
		}
	}
	e.busy = true
	e.message = "設定を保存しています"
	changed := e.changed()
	go func() {
		var commit *orchestration.Config
		if changed {
			commit = &cfg
		}
		saved, err := e.settings(e.ctx, e.generation, e.defaults, commit)
		if err == nil && !changed && saved.Config.Revision != cfg.Revision {
			err = errors.New("設定が変更されました。開き直してください")
		}
		if err != nil {
			e.send(purposeUpdate{err: err})
			return
		}
		if apply {
			main, err = e.applyRankedMain(saved.Config)
		}
		e.send(purposeUpdate{settings: saved, save: true, err: err, appliedChoice: main, applied: apply && err == nil})
	}()
}

func (e *purposeEditor) first() orchestration.Choice {
	return firstMain(e.draft)
}
func firstMain(cfg orchestration.Config) orchestration.Choice {
	for _, p := range cfg.Purposes {
		if p.ID == "main" && len(p.Candidates) > 0 {
			return p.Candidates[0]
		}
	}
	return orchestration.Choice{}
}

func samePurpose(a, b orchestration.Purpose) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Description == b.Description && a.Role == b.Role && a.Disabled == b.Disabled && a.MaxActive == b.MaxActive && a.MaxPerParent == b.MaxPerParent && slices.Equal(a.Parents, b.Parents) && slices.Equal(a.Candidates, b.Candidates)
}
func (e *purposeEditor) role() *orchestration.Purpose { return &e.draft.Purposes[e.index] }
func (e *purposeEditor) rank(r candidateRow) int {
	return slices.IndexFunc(e.role().Candidates, func(c orchestration.Choice) bool { return c.Provider == r.provider && c.Model == r.model.ID })
}
func (e *purposeEditor) selected() (candidateRow, bool) {
	i := e.picker.Selection
	if i < 0 || i >= len(e.rows) {
		return candidateRow{}, false
	}
	return e.rows[i], true
}

func (e *purposeEditor) rebuild() {
	prev, selected := e.selected()
	e.rows = nil
	seen := map[[2]string]bool{}
	add := func(row candidateRow) {
		if seen[row.id()] {
			return
		}
		seen[row.id()] = true
		if e.query != "" && !strings.Contains(strings.ToLower(strings.Join([]string{row.label, row.provider, row.model.Name, row.model.ID}, " ")), strings.ToLower(e.query)) {
			return
		}
		if selected && row.id() == prev.id() {
			e.picker.Selection = len(e.rows)
		}
		e.rows = append(e.rows, row)
	}
	for _, p := range e.providers {
		if p.Availability != "available" || !p.Catalog.Available {
			continue
		}
		for _, m := range p.Catalog.Models {
			add(candidateRow{p.ID, p.Name, m, false})
		}
	}
	// Missing saved choices stay visible, removable and searchable.
	for _, c := range e.role().Candidates {
		add(candidateRow{c.Provider, c.Provider, modelcatalog.Model{ID: c.Model}, true})
	}
	e.picker.Selection = min(e.picker.Selection, max(0, len(e.rows)-1))
}

func efforts(m modelcatalog.Model) []llm.ReasoningEffort {
	if m.EffortUnknown || m.SupportsEffort != nil && !*m.SupportsEffort {
		return []llm.ReasoningEffort{""}
	}
	return slices.DeleteFunc(slices.Clone(m.Efforts), func(v llm.ReasoningEffort) bool { return !m.AllowsEffort(v) })
}
func (e *purposeEditor) choice(r candidateRow) orchestration.Choice {
	if i := e.rank(r); i >= 0 {
		return e.role().Candidates[i]
	}
	if c, ok := e.desired[r.id()]; ok {
		return c
	}
	effort := r.model.RequestEffort(r.model.DefaultEffort)
	if !r.model.AllowsEffort(effort) {
		opts := efforts(r.model)
		effort = ""
		if len(opts) > 0 {
			effort = opts[0]
		}
	}
	return orchestration.Choice{Provider: r.provider, Model: r.model.ID, Effort: effort}
}
func (e *purposeEditor) adjust(r candidateRow, delta int) {
	if r.offline {
		e.message = "接続先を確認してください"
		return
	}
	c := e.choice(r)
	if delta == 0 {
		if !r.model.AllowsFast(r.provider) {
			e.message = "このモデルは Fast に対応していません"
			return
		}
		c.Fast = !c.Fast
	} else {
		options := efforts(r.model)
		if len(options) == 0 || len(options) == 1 && c.Effort == options[0] {
			e.message = "選択できる強度はありません"
			return
		}
		c.Effort = options[(slices.Index(options, c.Effort)+delta+len(options))%len(options)]
	}
	if i := e.rank(r); i >= 0 {
		// Permission is for one exact provider/model/effort/Fast tuple.
		c.AllowFallback = false
		e.role().Candidates[i] = c
	} else {
		e.desired[r.id()] = c
		e.message = "順位または Space で候補に追加"
	}
}

func (e *purposeEditor) place(r candidateRow, rank int) bool {
	p := e.role()
	i := e.rank(r)
	n := len(p.Candidates)
	if i < 0 {
		n++
	}
	if r.offline && rank == 1 && i != 0 {
		e.message = "利用できない候補です。接続を確認してください"
		return false
	}
	if rank < 1 || rank > n {
		e.message = fmt.Sprintf("1〜%d 位を指定してください", n)
		return false
	}
	c := e.choice(r)

	if !r.offline && !r.model.AllowsEffort(c.Effort) {
		e.message = "この強度は利用できません"
		return false
	}
	if i >= 0 {
		p.Candidates = slices.Delete(p.Candidates, i, i+1)
	}
	p.Candidates = slices.Insert(p.Candidates, rank-1, c)
	e.column = rank - 1
	p.Candidates[0].AllowFallback = false
	return true
}

func formatChoice(c orchestration.Choice) string {
	if c.Provider == "" {
		return "テンプレートの既定"
	}
	if c.Model == "" {
		return c.Provider + " / テンプレートの既定"
	}
	return strings.TrimSpace(c.Provider + " / " + c.Model + " " + choiceMode(c))
}
func choiceMode(c orchestration.Choice) string {
	v := string(c.Effort)
	if v == "" {
		v = "既定"
	}
	if c.Fast {
		v += " Fast"
	}
	return v
}
