//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// mobileProviderStage は、/model の接続先のピッカーが選んだ後に持つもの。
// 接続先の一覧と、始めに決めた版番号（7.1）。
type mobileProviderStage struct {
	providers []modelcatalog.Provider
	revision  uint64
}

// mobileModelStage は、/model のモデルのピッカーが選んだ後に持つもの。
// モデルの一覧、その接続先、始めの選択、始めに決めた版番号（7.1）。
type mobileModelStage struct {
	providers  []modelcatalog.Provider
	catalog    modelcatalog.Catalog
	provider   string
	current    *sessionstore.RuntimeSelection
	revision   uint64
	title      string
	hint       string
	tools      []bool
	toolBridge string
}

// mobileEffortStage は、/model の推論の深さのピッカーが選んだ後に持つもの。
// 選んだモデルと、その下の段（7.1）。
type mobileEffortStage struct {
	model modelcatalog.Model
	stage mobileModelStage
}

// mobileFastStage is what the Fast picker carries after it is chosen.
type mobileFastStage struct {
	model    modelcatalog.Model
	effort   llm.ReasoningEffort
	stage    mobileModelStage
	previous *mobilePickerState
}

// mobilePickRequest は POST /sessions/{id}/pick の本文（6.3）。choice は
// ポインタにして、無い場合と 0 を区別する。back は真偽値なので、どちらも
// 無い本文は受け付けない。
type mobilePickRequest struct {
	Picker string `json:"picker"`
	Choice *int   `json:"choice"`
	Back   bool   `json:"back"`
}

// mobileStartModel は /model の流れを開き、最初の 4.5 の部品を返す（7.1）。
func mobileStartModel(ctx context.Context, view *mobileView, refresh bool) any {
	snapshot := view.take()
	current := snapshot.Selection
	if current == nil {
		return mobileNotice(mobileLevelWarning, "モデルの情報を読み込んでいます。少し待ってからもう一度開いてください", false)
	}
	ctx = context.WithValue(ctx, mobilePickerGenerationKey{}, snapshot.Generation)
	catalog, err := mobileModelCatalog(ctx, view, snapshot.Generation, "", refresh)
	if err != nil {
		// 7.1: 始めの一覧の読み込みが失敗しても、一覧なしでピッカーを開く。
		catalog = modelcatalog.Catalog{Problem: "catalog unavailable"}
	}
	providers, err := mobileModelProviders(ctx, view)
	if err != nil {
		return mobileNotice(mobileLevelError, mobileFailureText(err, current.Provider), false)
	}
	revision := current.Revision
	if snapshot.PendingSelection != nil {
		revision = snapshot.PendingSelection.Revision
	}
	switch {
	case len(providers) > 1:
		return mobileStartPicker(ctx, view, mobileProviderPicker(providers, current, revision))
	case len(providers) == 1:
		stage := mobileModelStage{
			providers:  providers,
			catalog:    catalog,
			provider:   providers[0].ID,
			current:    current,
			revision:   revision,
			title:      tui.SafeText(providers[0].Name) + " · モデル",
			tools:      []bool{providers[0].Tools},
			toolBridge: providers[0].ToolBridge,
		}
		return mobileStartPicker(ctx, view, mobileModelPicker(stage))
	default:
		stage := mobileModelStage{
			providers: providers,
			catalog:   catalog,
			provider:  current.Provider,
			current:   current,
			revision:  revision,
			title:     "モデル",
		}
		return mobileStartPicker(ctx, view, mobileModelPicker(stage))
	}
}

// mobileStartStop は 6.4 の /stop のピッカーを返す。
func mobileStartStop(ctx context.Context, view *mobileView) any {
	labels := []string{
		"サブエージェント: 子をすべて取り消す",
		"メインエージェント: いまの作業を中断する（子は続く）",
		"メインエージェントとサブエージェント",
		"セッション: すぐ止める（/resume で再開できる）",
	}
	lines := []string{"/stop sub", "/stop main", "/stop main+sub", "/stop session"}
	return mobileStartPicker(ctx, view, mobileNewCommandPicker("止める", labels, lines, 1))
}

// mobileNewCommandPicker は、選択肢ごとにコマンドの行を持ち、選ぶとその行を
// 実行するピッカーを作る（6.4）。
func mobileNewCommandPicker(title string, labels, lines []string, selection int) *mobilePickerState {
	return &mobilePickerState{
		kind:      mobilePickerCommand,
		title:     title,
		options:   labels,
		selection: selection,
		data:      lines,
	}
}

type mobilePickerGenerationKey struct{}

// Preserve the generation across a chain of choices. The Host independently
// checks the same generation when applying the final selection.
func mobilePickerGeneration(ctx context.Context, fallback string) string {
	if generation, ok := ctx.Value(mobilePickerGenerationKey{}).(string); ok {
		return generation
	}
	return fallback
}

// mobileStartPicker はピッカーを開き、その部品を返す（6.1、6.2）。
func mobileStartPicker(ctx context.Context, view *mobileView, state *mobilePickerState) mobilePickerReply {
	if state.generation == "" {
		state.generation = mobilePickerGeneration(ctx, view.take().Generation)
	}
	return view.startPicker(ctx, state)
}

// servePick は POST /sessions/{id}/pick に答える（6.3）。
func (b *mobileBridge) servePick(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では POST だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		b.fail(w, r, mobileFail("invalid_input", err))
		return
	}
	var request mobilePickRequest
	if err = json.Unmarshal(body, &request); err != nil {
		b.fail(w, r, mobileFail("invalid_input", err))
		return
	}
	if (request.Choice != nil) == request.Back {
		// 6.3: choice と back は、どちらか一方だけ。
		b.fail(w, r, mobileFail("invalid_input", nil))
		return
	}
	ctx := r.Context()
	state, ok := view.takePicker(ctx, request.Picker)
	if !ok || state.generation != view.take().Generation {
		b.fail(w, r, mobileFail("picker_changed", nil))
		return
	}
	if request.Back {
		if !state.back {
			// 選び直せるように、開いたままにする（6.3）。
			view.startPicker(ctx, state)
			b.fail(w, r, mobileFail("invalid_choice", nil))
			return
		}
	} else if *request.Choice < 0 || *request.Choice >= len(state.options) {
		view.startPicker(ctx, state)
		b.fail(w, r, mobileFail("invalid_choice", nil))
		return
	}
	choice := 0
	if request.Choice != nil {
		choice = *request.Choice
	}
	ctx = context.WithValue(ctx, mobilePickerGenerationKey{}, state.generation)
	mobileReply(w, b.output, http.StatusOK, mobilePick(ctx, view, state, choice, request.Back))
}

// mobilePick は、開いているピッカーの選択か、前の段に戻る操作を行う（6.3、7章）。
// 呼び出し側が状態を表示から取り出しているので、次のピッカーを返さない部品は
// 表示にピッカーを残さない。
func mobilePick(ctx context.Context, view *mobileView, state *mobilePickerState, choice int, back bool) any {
	if back {
		return mobilePickBack(ctx, view, state)
	}
	switch state.kind {
	case mobilePickerRetry:
		return mobileRetrySelected(ctx, view, state.data.([]*mobileRetry)[choice])
	case mobilePickerCommand:
		// 6.4: 選んだ行を、入力したのと同じに実行する。入力 ID は毎回新しく作る。
		lines := state.data.([]string)
		return mobileRunCommand(ctx, view, mobileNewInputID(), lines[choice])
	case mobilePickerProvider:
		return mobilePickProvider(ctx, view, state, choice)
	case mobilePickerModel:
		stage := state.data.(mobileModelStage)
		model := stage.catalog.Models[choice]
		state.selection = choice
		if model.EffortUnknown {
			return mobileChooseFast(ctx, view, stage, model, "", state)
		}
		return mobileStartPicker(ctx, view, mobileEffortPicker(stage, model, view.take().Selection))
	case mobilePickerEffort:
		data := state.data.(mobileEffortStage)
		state.selection = choice
		return mobileChooseFast(ctx, view, data.stage, data.model, mobileSelectedEffort(data, choice), state)
	case mobilePickerFast:
		data := state.data.(mobileFastStage)
		return mobileCommitModel(ctx, view, data.stage, data.model, data.effort, choice == 1)
	case mobilePickerExport:
		return mobilePickExport(ctx, view, state, choice)
	case mobilePickerPermission:
		// 6.2: いまのモードなら、何も変えずにピッカーを閉じるだけにする。
		if choice == state.selection {
			return mobileDone()
		}
		switch choice {
		case 0:
			return mobileSetMode(ctx, view, permission.ReadOnly, state)
		case 1:
			return mobileSetMode(ctx, view, permission.Ask, state)
		case 2:
			return mobileFullAccessPicker(ctx, view, state)
		}
		return nil
	case mobilePickerFullAccess:
		// 6.3: 0 は Full Access、1 はやめる。
		if choice == 0 {
			return mobileSetMode(ctx, view, permission.FullAccess, state)
		}
		return mobileDone()
	}
	return nil
}

// mobilePickBack は、その状態の1つ上の段のピッカーを返す（7.1）。
func mobilePickBack(ctx context.Context, view *mobileView, state *mobilePickerState) any {
	snapshot := view.take()
	switch state.kind {
	case mobilePickerModel:
		// 7.1: 接続先のピッカーに戻る（run.go:597-599）。
		stage := state.data.(mobileModelStage)
		return mobileStartPicker(ctx, view, mobileProviderPicker(stage.providers, snapshot.Selection, stage.revision))
	case mobilePickerFullAccess:
		// 6.3: 戻ると、6.1 のピッカー。
		return mobilePermissionPicker(ctx, view)
	case mobilePickerFast:
		data := state.data.(mobileFastStage)
		return mobileStartPicker(ctx, view, data.previous)
	case mobilePickerEffort:
		// 7.1: モデルのピッカーに戻る（run.go:587-596）。
		data := state.data.(mobileEffortStage)
		stage := data.stage
		stage.current = nil
		if snapshot.Selection != nil && snapshot.Selection.Provider == stage.provider {
			stage.current = snapshot.Selection
		}
		next := mobileModelPicker(stage)
		// 戻ったときの補足は、TUI と同じく深さのピッカーのものを引き継ぐ
		// （run.go:594）。
		next.hint = state.hint
		back := next.data.(mobileModelStage)
		back.hint = state.hint
		next.data = back
		return mobileStartPicker(ctx, view, next)
	}
	return nil
}

// mobilePickProvider は、選んだ接続先のモデルの一覧を読み、そのモデルの
// ピッカーを返す（7.1、run.go:686-714）。
func mobilePickProvider(ctx context.Context, view *mobileView, state *mobilePickerState, choice int) any {
	stage := state.data.(mobileProviderStage)
	provider := stage.providers[choice]
	snapshot := view.take()
	catalog, err := mobileModelCatalog(ctx, view, snapshot.Generation, provider.ID, provider.Availability != "available")
	if err != nil {
		return mobileNotice(mobileLevelError, mobileFailureText(err, provider.ID), false)
	}
	var current *sessionstore.RuntimeSelection
	if snapshot.Selection != nil && snapshot.Selection.Provider == provider.ID {
		current = snapshot.Selection
	}
	next := mobileModelStage{
		providers:  stage.providers,
		catalog:    catalog,
		provider:   provider.ID,
		current:    current,
		revision:   stage.revision,
		title:      tui.SafeText(provider.Name) + " · モデル",
		tools:      []bool{provider.Tools},
		toolBridge: provider.ToolBridge,
	}
	return mobileStartPicker(ctx, view, mobileModelPicker(next))
}

// mobileChooseFast opens the Fast picker when the chosen model allows it and
// otherwise commits with fast off (run.go:963-969).
func mobileChooseFast(ctx context.Context, view *mobileView, stage mobileModelStage, model modelcatalog.Model, effort llm.ReasoningEffort, previous *mobilePickerState) any {
	if !model.AllowsFast(stage.provider) {
		return mobileCommitModel(ctx, view, stage, model, effort, false)
	}
	return mobileStartPicker(ctx, view, mobileFastPicker(stage, model, effort, view.take().Selection, previous))
}

// mobileFastPicker mirrors the TUI's Fast picker (picker.go:223-233).
func mobileFastPicker(stage mobileModelStage, model modelcatalog.Model, effort llm.ReasoningEffort, current *sessionstore.RuntimeSelection, previous *mobilePickerState) *mobilePickerState {
	selection := 0
	if current != nil && current.Provider == stage.provider && model.Matches(current.Model) && current.Fast {
		selection = 1
	}
	return &mobilePickerState{
		kind:      mobilePickerFast,
		title:     tui.SafeText(model.Name) + " · Fast mode",
		options:   []string{"Off (Standard)", "On (higher usage)"},
		selection: selection,
		back:      true,
		data:      mobileFastStage{model: model, effort: effort, stage: stage, previous: previous},
	}
}

// mobileCommitModel sends model.select and returns its notice (7.1,
// run.go:753-764, 993-995).
func mobileCommitModel(ctx context.Context, view *mobileView, stage mobileModelStage, model modelcatalog.Model, effort llm.ReasoningEffort, fast bool) any {
	selected := sessionstore.RuntimeSelection{
		Version:       1,
		RequestID:     mobileRandomID(),
		Provider:      stage.provider,
		Model:         model.ID,
		Name:          model.Name,
		Effort:        effort,
		Fast:          fast,
		ContextWindow: model.ContextWindow,
	}
	_, err := modelExchange(ctx, view.host.Extension, modelRequest{
		Action:     "model.select",
		ID:         view.name,
		Generation: mobilePickerGeneration(ctx, view.take().Generation),
		Expected:   stage.revision,
		Selection:  selected,
	})
	if err != nil {
		return mobileNotice(mobileLevelWarning, mobileFailureText(err, stage.provider), false)
	}
	return mobileNotice(mobileLevelInfo, "モデルを変更しました: "+mobileSelectionLabel(selected)+"（次の区切りから）", false)
}

// mobileSelectedEffort は、選んだ選択肢が送る推論の深さ（picker.go:203-210）。
func mobileSelectedEffort(data mobileEffortStage, choice int) llm.ReasoningEffort {
	if data.model.EffortUnknown {
		return ""
	}
	if data.model.SupportsEffort != nil && !*data.model.SupportsEffort {
		return ""
	}
	return data.model.Efforts[choice]
}

// mobileSelectionLabel は、変更した選択のモデルの名前と推論の深さ（7.1）。
// 通知には接続先ではなくモデルの名前を出す。
func mobileSelectionLabel(selection sessionstore.RuntimeSelection) string {
	name := selection.Name
	if name == "" {
		name = selection.Model
	}
	name = tui.SafeText(name)
	if selection.Effort != "" {
		name += " · " + string(selection.Effort)
	}
	if selection.Fast {
		name += " · fast on"
	}
	return name
}

// mobileProviderPicker は TUI の接続先のピッカーを写す（picker.go:53-73、7.1）。
func mobileProviderPicker(providers []modelcatalog.Provider, current *sessionstore.RuntimeSelection, revision uint64) *mobilePickerState {
	state := &mobilePickerState{
		kind:  mobilePickerProvider,
		title: "接続先",
		data:  mobileProviderStage{providers: providers, revision: revision},
	}
	for index, provider := range providers {
		label := tui.SafeText(provider.Name) + " · " + tui.SafeText(provider.Availability)
		if provider.Reason != "" {
			if hint := provider.Reason.ProviderHint(provider.ID); hint != "" {
				label += " · " + hint
			}
		}
		state.options = append(state.options, label)
		if current != nil && provider.ID == current.Provider {
			state.selection = index
		}
	}
	return state
}

// mobileModelPicker は TUI のモデルのピッカーを写す（picker.go:91-141、7.1）。
func mobileModelPicker(stage mobileModelStage) *mobilePickerState {
	catalog := stage.catalog.Clone()
	hint := ""
	if !catalog.Available {
		hint = "catalog unavailable; current selection only"
		if reason := modelcatalog.CodexProblemHint(catalog.ProblemCode); reason != "" {
			hint = "catalog unavailable · " + reason + "; current selection only"
		}
	} else if strings.HasPrefix(catalog.Source, "Codex CLI model/list") {
		hint = "Codex CLI catalog · model access unverified"
	}
	current := stage.current
	if current != nil {
		if current.Provider == "claude-code" {
			toolBridge := len(stage.tools) > 0 && stage.tools[0] || len(stage.tools) == 0 && sessionstore.ToolBridgeEnabledFromConfiguration([]byte(current.Binding))
			hint = mobileClaudeModelHint(catalog, toolBridge)
		}
		found := false
		for _, model := range catalog.Models {
			if model.Matches(current.Model) {
				found = true
			}
		}
		if !found && catalog.Authoritative {
			hint = "Claude Code · discovered catalog; current model unavailable"
		} else if !found {
			if catalog.Available {
				hint = "catalog unavailable for current model; current effort only"
			}
			catalog.Models = append(catalog.Models, modelcatalog.Model{
				ID:            current.Model,
				Name:          current.Name,
				Efforts:       []llm.ReasoningEffort{current.Effort.Normalize()},
				DefaultEffort: current.Effort.Normalize(),
			})
		}
	}
	state := &mobilePickerState{
		kind:  mobilePickerModel,
		title: stage.title,
		hint:  hint,
		back:  len(stage.providers) > 1,
	}
	selected := false
	for index, model := range catalog.Models {
		state.options = append(state.options, tui.SafeText(model.Name))
		if current != nil && (model.ID == current.Model || !selected && model.Matches(current.Model)) {
			state.selection = index
			selected = true
		}
	}
	if len(state.options) == 0 {
		state.hint = "catalog unavailable; no observed current selection"
		if reason := modelcatalog.CodexProblemHint(catalog.ProblemCode); reason != "" {
			state.hint = "catalog unavailable · " + reason + "; no observed current selection"
		}
		if catalog.Authoritative {
			state.hint = "Claude Code · discovered catalog; no selectable models"
		}
	}
	if stage.provider == "claude-code" && stage.toolBridge != "" {
		if state.hint == "" {
			state.hint = mobileClaudeModelHint(catalog, len(stage.tools) > 0 && stage.tools[0])
		}
		state.hint += "; Tool Bridge: " + tui.SafeText(stage.toolBridge)
	}
	stage.catalog = catalog
	stage.hint = state.hint
	state.data = stage
	return state
}

// mobileClaudeModelHint は TUI の Claude の補足を写す（picker.go:143-159）。
func mobileClaudeModelHint(catalog modelcatalog.Catalog, tools bool) string {
	hint := "Claude Code · text-only; explicit configured catalog"
	if catalog.Problem != "" && catalog.Available {
		hint = "Claude Code · text-only; discovery unavailable; explicit configured catalog"
	}
	if catalog.Authoritative {
		hint = "Claude Code · text-only; discovered catalog"
	}
	if !catalog.Available {
		hint = "Claude Code · text-only; catalog unavailable; current selection only"
	}
	if tools {
		hint = strings.Replace(hint, "text-only", "Unreal tool bridge", 1)
	}
	return hint
}

// mobileEffortPicker は TUI の推論の深さのピッカーを写す（picker.go:168-201、
// 7.1）。ultra は出さない。
func mobileEffortPicker(stage mobileModelStage, model modelcatalog.Model, current *sessionstore.RuntimeSelection) *mobilePickerState {
	model.Efforts = slices.DeleteFunc(slices.Clone(model.Efforts), func(effort llm.ReasoningEffort) bool {
		return effort == llm.ReasoningEffortUltra
	})
	model.DefaultEffort = model.RequestEffort(model.DefaultEffort)
	state := &mobilePickerState{
		kind:  mobilePickerEffort,
		title: tui.SafeText(model.Name) + " · 推論の深さ",
		hint:  stage.hint,
		back:  true,
		data:  mobileEffortStage{model: model, stage: stage},
	}
	if model.SupportsEffort != nil && !*model.SupportsEffort {
		state.options = []string{"No effort parameter (not supported by this model)"}
		return state
	}
	if model.EffortUnknown {
		state.options = []string{"No effort parameter (capability unverified)"}
		return state
	}
	if model.UnsupportedEfforts {
		state.hint = "catalog efforts unsupported by this harness are omitted"
	}
	for index, effort := range model.Efforts {
		state.options = append(state.options, string(effort))
		if effort == model.DefaultEffort {
			state.selection = index
		}
	}
	if current != nil && current.Provider == stage.provider && model.Matches(current.Model) {
		for index, effort := range model.Efforts {
			if effort == current.Effort.Normalize() {
				state.selection = index
			}
		}
	}
	if len(state.options) == 0 {
		state.hint = "catalog has no effort levels supported by this harness"
	}
	return state
}

// mobileModelCatalog は Host からモデルの一覧を1つ読む（7.1）。接続先が空なら、
// 表示のスナップショットの接続先を読む。
func mobileModelCatalog(ctx context.Context, view *mobileView, generation, provider string, refresh bool) (modelcatalog.Catalog, error) {
	reply, err := modelExchange(ctx, view.host.Extension, modelRequest{
		Action:     "model.catalog",
		ID:         view.name,
		Generation: generation,
		Provider:   provider,
		Refresh:    refresh,
	})
	if err != nil {
		return modelcatalog.Catalog{}, err
	}
	if reply.Catalog == nil {
		return modelcatalog.Catalog{}, nil
	}
	return *reply.Catalog, nil
}

// mobileModelProviders は Host から接続先の一覧を読む（7.1）。
func mobileModelProviders(ctx context.Context, view *mobileView) ([]modelcatalog.Provider, error) {
	reply, err := modelExchange(ctx, view.host.Extension, modelRequest{Action: "model.providers", ID: view.name})
	return reply.Providers, err
}
