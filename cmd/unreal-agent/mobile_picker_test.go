//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// mobileTestPickerHost は 7.1 の /model のやりとりを表で答える。
// ブリッジが送ったものを確かめられるように、要求をすべて記録する。
type mobileTestPickerHost struct {
	mu       sync.Mutex
	requests []modelRequest
	submits  []inbox.Input

	catalogs       map[string]modelcatalog.Catalog
	providers      []modelcatalog.Provider
	catalogError   string
	providersError string
	selectReply    modelReply
	versionsReply  modelReply

	// block は閉じるまで model.catalog を止め、entered は読み込みが
	// 始まったことをテストに知らせる（I28）。
	block   chan struct{}
	entered chan struct{}
}

func (h *mobileTestPickerHost) Submit(_ context.Context, _ session.ID, _ string, input inbox.Input) (host.Receipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.submits = append(h.submits, input)
	return host.Receipt{ID: input.ID}, nil
}

func (h *mobileTestPickerHost) Open(context.Context, host.Mode, session.ID) (host.View, error) {
	return host.View{}, nil
}

func (h *mobileTestPickerHost) Extension(ctx context.Context, value jsontext.Value) (jsontext.Value, error) {
	var request modelRequest
	if err := json.Unmarshal(value, &request); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.requests = append(h.requests, request)
	block, entered := h.block, h.entered
	h.mu.Unlock()
	if request.Action == "model.catalog" {
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		if block != nil {
			select {
			case <-block:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch request.Action {
	case "model.catalog":
		if h.catalogError != "" {
			return json.Marshal(modelReply{Error: h.catalogError})
		}
		catalog := h.catalogs[request.Provider]
		return json.Marshal(modelReply{Catalog: &catalog})
	case "model.providers":
		if h.providersError != "" {
			return json.Marshal(modelReply{Error: h.providersError})
		}
		return json.Marshal(modelReply{Providers: h.providers})
	case "model.select":
		return json.Marshal(h.selectReply)
	case "model.versions":
		return json.Marshal(h.versionsReply)
	}
	return nil, fmt.Errorf("mobileTestPickerHost: unexpected action %q", request.Action)
}

func (h *mobileTestPickerHost) recorded() []modelRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]modelRequest(nil), h.requests...)
}

func (h *mobileTestPickerHost) submitted() []inbox.Input {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]inbox.Input(nil), h.submits...)
}

// mobileTestPickerView は take だけで動く表示を作る（7.3）。
func mobileTestPickerView(t *testing.T, host mobileHost, take func() tui.Snapshot) *mobileView {
	t.Helper()
	view := mobileNewView(t.Context(), "r-0123456789abcdef.default", session.ID("default"), nil, 0)
	t.Cleanup(view.stop)
	view.host = host
	view.take = take
	return view
}

// mobileTestPickerSnapshot は流れの始めのスナップショット（7.1）。
func mobileTestPickerSnapshot(selection *sessionstore.RuntimeSelection) tui.Snapshot {
	return tui.Snapshot{ID: "default", Generation: "generation-7", Revision: 41, Selection: selection}
}

// mobileTestPickerSelection は流れの始めのモデル（I13）。
func mobileTestPickerSelection() *sessionstore.RuntimeSelection {
	return &sessionstore.RuntimeSelection{
		Version:  1,
		Revision: 41,
		Provider: "openai-codex",
		Model:    "gpt-5",
		Name:     "gpt-5",
		Effort:   llm.ReasoningEffortMedium,
	}
}

func mobileTestPickerBool(value bool) *bool { return &value }

// mobileTestPickerCodexCatalog は、いまの接続先のモデルの一覧（I13）。
func mobileTestPickerCodexCatalog() modelcatalog.Catalog {
	return modelcatalog.Catalog{
		Available: true,
		Models: []modelcatalog.Model{
			{ID: "gpt-5", Name: "gpt-5", Efforts: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh}, DefaultEffort: llm.ReasoningEffortMedium, ContextWindow: 400000},
			{ID: "gpt-5-mini", Name: "gpt-5 mini", SupportsEffort: mobileTestPickerBool(false), ContextWindow: 128000},
		},
	}
}

// mobileTestPickerClaudeCatalog は、2つ目の接続先のモデルの一覧（I13）。
func mobileTestPickerClaudeCatalog() modelcatalog.Catalog {
	return modelcatalog.Catalog{
		Available: true,
		Models: []modelcatalog.Model{
			{ID: "claude-sonnet-4", Name: "claude-sonnet-4", Efforts: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh, llm.ReasoningEffortUltra}, DefaultEffort: llm.ReasoningEffortHigh, ContextWindow: 200000},
		},
	}
}

// mobileTestPickerProviders は I13 の2つの接続先の用意。
func mobileTestPickerProviders() []modelcatalog.Provider {
	return []modelcatalog.Provider{
		{ID: "openai-codex", Name: "OpenAI Codex", Availability: "available"},
		{ID: "claude-code", Name: "Claude Code", Availability: "available"},
	}
}

// mobileTestPickerTake は、部品が知らせたピッカーを servePick と同じく取り出す
// （6.3）。選択は、もう開いていない状態に対して行う。
func mobileTestPickerTake(t *testing.T, view *mobileView, part any) (mobilePickerReply, *mobilePickerState) {
	t.Helper()
	reply, ok := part.(mobilePickerReply)
	if !ok {
		t.Fatalf("part = %#v, want a picker", part)
	}
	state, ok := view.takePicker(t.Context(), reply.Picker)
	if !ok {
		t.Fatalf("picker %q is not open", reply.Picker)
	}
	return reply, state
}

// 7.1（始め）: まだモデルがなければ、/model は最初のスナップショットを待つ。
func TestMobilePickerStartWaitsForSelection(t *testing.T) {
	host := &mobileTestPickerHost{}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return tui.Snapshot{Generation: "generation-7"} })
	part := mobileStartModel(t.Context(), view, false)
	notice, ok := part.(mobileNoticeReply)
	if !ok {
		t.Fatalf("part = %#v, want a notice", part)
	}
	if notice.Level != mobileLevelWarning || notice.Text != "モデルの情報を読み込んでいます。少し待ってからもう一度開いてください" {
		t.Errorf("notice = %#v, want the wait warning", notice)
	}
	if requests := host.recorded(); len(requests) != 0 {
		t.Errorf("requests = %#v, want none before the model is known", requests)
	}
}

// 7.1（始め）: 接続先の一覧の失敗は、4.6 のエラーの通知。
func TestMobilePickerStartProviderFailure(t *testing.T) {
	host := &mobileTestPickerHost{providersError: "provider_unavailable"}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
	part := mobileStartModel(t.Context(), view, false)
	notice, ok := part.(mobileNoticeReply)
	if !ok {
		t.Fatalf("part = %#v, want a notice", part)
	}
	if notice.Level != mobileLevelError {
		t.Errorf("level = %q, want error", notice.Level)
	}
	want := mobileFailureText(errors.New("provider_unavailable"), "openai-codex")
	if notice.Text != want {
		t.Errorf("text = %q, want %q", notice.Text, want)
	}
}

// 7.1（始め）: モデルの一覧の失敗でも、一覧なしでピッカーを開く。
func TestMobilePickerStartCatalogFailure(t *testing.T) {
	host := &mobileTestPickerHost{catalogError: "catalog_unavailable"}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
	part, _ := mobileTestPickerTake(t, view, mobileStartModel(t.Context(), view, false))
	if part.Title != "モデル" {
		t.Errorf("title = %q, want the model picker", part.Title)
	}
	if want := []string{"gpt-5"}; !slices.Equal(part.Options, want) {
		t.Errorf("options = %#v, want %#v (the current model only)", part.Options, want)
	}
	if part.Hint != "catalog unavailable; current selection only" {
		t.Errorf("hint = %q, want the TUI's catalog-unavailable hint", part.Hint)
	}
}

// 7.1（始め）: 未確定の選択があれば、その版番号を送る。
func TestMobilePickerPendingSelectionRevision(t *testing.T) {
	snapshot := mobileTestPickerSnapshot(mobileTestPickerSelection())
	snapshot.PendingSelection = &sessionstore.RuntimeSelection{Revision: 77}
	host := &mobileTestPickerHost{
		catalogs:  map[string]modelcatalog.Catalog{"": mobileTestPickerCodexCatalog()},
		providers: []modelcatalog.Provider{{ID: "openai-codex", Name: "OpenAI Codex", Availability: "available"}},
	}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return snapshot })
	_, modelState := mobileTestPickerTake(t, view, mobileStartModel(t.Context(), view, false))
	_, effortState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, modelState, 0, false))
	mobilePick(t.Context(), view, effortState, 1, false)
	requests := host.recorded()
	last := requests[len(requests)-1]
	if last.Action != "model.select" || last.Expected != 77 {
		t.Errorf("select request = %#v, want the pending selection's revision", last)
	}
}

// 7.1（接続先）: 使えない状態の接続先は、一覧を読み直す。
func TestMobilePickerProviderRefreshWhenUnavailable(t *testing.T) {
	host := &mobileTestPickerHost{
		catalogs: map[string]modelcatalog.Catalog{"": mobileTestPickerCodexCatalog()},
		providers: []modelcatalog.Provider{
			{ID: "openai-codex", Name: "OpenAI Codex", Availability: "available"},
			{ID: "claude-code", Name: "Claude Code", Availability: "auth_required", Reason: modelcatalog.AuthRequired},
		},
	}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
	_, providerState := mobileTestPickerTake(t, view, mobileStartModel(t.Context(), view, false))
	mobileTestPickerTake(t, view, mobilePick(t.Context(), view, providerState, 1, false))
	requests := host.recorded()
	last := requests[len(requests)-1]
	if last.Action != "model.catalog" || last.Provider != "claude-code" || !last.Refresh {
		t.Errorf("catalog request = %#v, want claude-code refreshed", last)
	}
}

// I13: /model は接続先 → モデル → 推論の深さと進み、model.select を送る（7.1）。
func TestMobilePickerI13ModelFlowSelects(t *testing.T) {
	host := &mobileTestPickerHost{
		catalogs: map[string]modelcatalog.Catalog{
			"":            mobileTestPickerCodexCatalog(),
			"claude-code": mobileTestPickerClaudeCatalog(),
		},
		providers: mobileTestPickerProviders(),
	}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })

	providers, providerState := mobileTestPickerTake(t, view, mobileStartModel(t.Context(), view, false))
	if providers.Kind != mobilePartPicker || providers.Title != "接続先" {
		t.Fatalf("first part = %#v, want the provider picker", providers)
	}
	if providers.Back || providers.Selection != 0 {
		t.Errorf("provider picker back = %v, selection = %d, want false, 0", providers.Back, providers.Selection)
	}
	if want := []string{"OpenAI Codex · available", "Claude Code · available"}; !slices.Equal(providers.Options, want) {
		t.Errorf("provider options = %#v, want %#v", providers.Options, want)
	}

	models, modelState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, providerState, 1, false))
	if models.Title != "Claude Code · モデル" || !models.Back {
		t.Errorf("model picker title = %q, back = %v, want %q, true", models.Title, models.Back, "Claude Code · モデル")
	}
	if want := []string{"claude-sonnet-4"}; !slices.Equal(models.Options, want) {
		t.Errorf("model options = %#v, want %#v", models.Options, want)
	}

	efforts, effortState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, modelState, 0, false))
	if efforts.Title != "claude-sonnet-4 · 推論の深さ" || !efforts.Back {
		t.Errorf("effort picker title = %q, back = %v", efforts.Title, efforts.Back)
	}
	if want := []string{"low", "medium", "high"}; !slices.Equal(efforts.Options, want) {
		t.Errorf("effort options = %#v, want %#v (ultra is not offered)", efforts.Options, want)
	}
	if efforts.Selection != 2 {
		t.Errorf("effort selection = %d, want 2 (the model's default high)", efforts.Selection)
	}

	part := mobilePick(t.Context(), view, effortState, 2, false)
	notice, ok := part.(mobileNoticeReply)
	if !ok {
		t.Fatalf("last part = %#v, want a notice", part)
	}
	if notice.Level != mobileLevelInfo || notice.Text != "モデルを変更しました: claude-sonnet-4 · high（次の区切りから）" {
		t.Errorf("notice = %#v, want the model change notice", notice)
	}

	requests := host.recorded()
	if len(requests) != 4 {
		t.Fatalf("requests = %#v, want catalog, providers, catalog, select", requests)
	}
	if requests[0].Action != "model.catalog" || requests[0].Provider != "" || requests[0].Refresh || requests[0].Generation != "generation-7" {
		t.Errorf("first request = %#v, want the active connection's catalog", requests[0])
	}
	if requests[1].Action != "model.providers" {
		t.Errorf("second request = %#v, want model.providers", requests[1])
	}
	if requests[2].Action != "model.catalog" || requests[2].Provider != "claude-code" || requests[2].Refresh {
		t.Errorf("third request = %#v, want claude-code's catalog without refresh", requests[2])
	}
	selectRequest := requests[3]
	if selectRequest.Action != "model.select" || selectRequest.Generation != "generation-7" || selectRequest.Expected != 41 {
		t.Errorf("select request = %#v, want the start generation and revision", selectRequest)
	}
	selection := selectRequest.Selection
	if selection.Version != 1 || selection.Provider != "claude-code" || selection.Model != "claude-sonnet-4" || selection.Name != "claude-sonnet-4" {
		t.Errorf("select selection = %#v, want the chosen model", selection)
	}
	if selection.Effort != llm.ReasoningEffortHigh || selection.ContextWindow != 200000 {
		t.Errorf("select selection effort = %q, context window = %d, want high, 200000", selection.Effort, selection.ContextWindow)
	}
	if len(selection.RequestID) != 36 {
		t.Errorf("request ID = %q, want a UUID-shaped new ID", selection.RequestID)
	}
}

// I14: どの戻る操作も、1つ上の段のピッカーを返す（7.1）。
func TestMobilePickerI14ModelBackSteps(t *testing.T) {
	host := &mobileTestPickerHost{
		catalogs: map[string]modelcatalog.Catalog{
			"":            mobileTestPickerCodexCatalog(),
			"claude-code": mobileTestPickerClaudeCatalog(),
		},
		providers: mobileTestPickerProviders(),
	}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })

	providers, providerState := mobileTestPickerTake(t, view, mobileStartModel(t.Context(), view, false))
	if providers.Title != "接続先" {
		t.Fatalf("first part = %#v, want the provider picker", providers)
	}
	_, modelState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, providerState, 1, false))

	back, backState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, modelState, 0, true))
	if back.Title != "接続先" || back.Selection != 0 {
		t.Errorf("back from the model = %#v, want the provider picker on the current connection", back)
	}

	_, modelState = mobileTestPickerTake(t, view, mobilePick(t.Context(), view, backState, 1, false))
	efforts, effortState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, modelState, 0, false))
	if !efforts.Back {
		t.Error("effort picker back = false, want true")
	}

	modelBack, modelBackState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, effortState, 0, true))
	if modelBack.Title != "Claude Code · モデル" || !modelBack.Back {
		t.Errorf("back from the effort = %#v, want the model picker with back", modelBack)
	}
	if modelBack.Selection != 0 {
		t.Errorf("model picker selection after back = %d, want 0", modelBack.Selection)
	}

	providerBack, _ := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, modelBackState, 0, true))
	if providerBack.Title != "接続先" {
		t.Errorf("back from the model again = %#v, want the provider picker", providerBack)
	}
}

// I15: 流れを開いている間に選択が変わると、4.6 の selection_changed の文言を
// 返す。送る版番号は、始めに決めたもの（7.1）。
func TestMobilePickerI15SelectionChangedNotice(t *testing.T) {
	snapshot := mobileTestPickerSnapshot(mobileTestPickerSelection())
	host := &mobileTestPickerHost{
		catalogs:    map[string]modelcatalog.Catalog{"": mobileTestPickerCodexCatalog()},
		selectReply: modelReply{Error: "selection_changed"},
	}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return snapshot })

	_, modelState := mobileTestPickerTake(t, view, mobileStartModel(t.Context(), view, false))
	_, effortState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, modelState, 0, false))

	// 別の画面でモデルが変わった。世代はいま読み、版番号は始めのままにする。
	snapshot.Revision = 99
	snapshot.Generation = "generation-8"
	part := mobilePick(t.Context(), view, effortState, 0, false)
	notice, ok := part.(mobileNoticeReply)
	if !ok {
		t.Fatalf("part = %#v, want a notice", part)
	}
	if notice.Level != mobileLevelWarning || notice.Text != "モデルを変更できませんでした。/model を開き直して選んでください。" {
		t.Errorf("notice = %#v, want the selection_changed wording", notice)
	}
	requests := host.recorded()
	last := requests[len(requests)-1]
	if last.Action != "model.select" || last.Expected != 41 || last.Generation != "generation-8" {
		t.Errorf("select request = %#v, want expected 41 and the current generation", last)
	}
}

// I16: 接続先が1つなら、接続先の段を飛ばす（7.1）。
func TestMobilePickerI16SingleProviderSkipsStage(t *testing.T) {
	host := &mobileTestPickerHost{
		catalogs:  map[string]modelcatalog.Catalog{"": mobileTestPickerCodexCatalog()},
		providers: []modelcatalog.Provider{{ID: "openai-codex", Name: "OpenAI Codex", Availability: "available", Tools: true}},
	}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })

	models, modelState := mobileTestPickerTake(t, view, mobileStartModel(t.Context(), view, false))
	if models.Title != "OpenAI Codex · モデル" || models.Back {
		t.Errorf("first part title = %q, back = %v, want the model picker without back", models.Title, models.Back)
	}
	if want := []string{"gpt-5", "gpt-5 mini"}; !slices.Equal(models.Options, want) {
		t.Errorf("model options = %#v, want %#v", models.Options, want)
	}
	_, effortState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, modelState, 0, false))
	mobilePick(t.Context(), view, effortState, 1, false)

	requests := host.recorded()
	catalogs := 0
	for _, request := range requests {
		if request.Action != "model.catalog" {
			continue
		}
		catalogs++
		if request.Provider != "" {
			t.Errorf("start catalog provider = %q, want the active connection", request.Provider)
		}
	}
	if catalogs != 1 {
		t.Errorf("model.catalog requests = %d, want the single one of the start", catalogs)
	}
	last := requests[len(requests)-1]
	if last.Action != "model.select" || last.Selection.Provider != "openai-codex" {
		t.Errorf("select request = %#v, want the single connection", last)
	}
}

// I17: 選択肢の文と初めの選択は、TUI のピッカーと同じ規則（picker.go:53-201）。
func TestMobilePickerI17PickerRules(t *testing.T) {
	t.Run("provider options and selection", func(t *testing.T) {
		providers := []modelcatalog.Provider{
			{ID: "openai-codex", Name: "OpenAI Codex", Availability: "available"},
			{ID: "claude-code", Name: "Claude Code", Availability: "auth_required", Reason: modelcatalog.AuthRequired},
		}
		current := &sessionstore.RuntimeSelection{Provider: "claude-code", Model: "x", Name: "x"}
		state := mobileProviderPicker(providers, current, 7)
		want := []string{"OpenAI Codex · available", "Claude Code · auth_required · claude を起動して /login でログインしてください"}
		if !slices.Equal(state.options, want) {
			t.Errorf("options = %#v, want %#v", state.options, want)
		}
		if state.selection != 1 || state.back {
			t.Errorf("selection = %d, back = %v, want 1, false", state.selection, state.back)
		}
		if stage, ok := state.data.(mobileProviderStage); !ok || stage.revision != 7 {
			t.Errorf("data = %#v, want the start revision", state.data)
		}
	})

	t.Run("current model missing from the list", func(t *testing.T) {
		catalog := modelcatalog.Catalog{Available: true, Models: []modelcatalog.Model{{ID: "a", Name: "a"}}}
		current := &sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "c", Name: "c", Effort: llm.ReasoningEffortHigh}
		state := mobileModelPicker(mobileModelStage{catalog: catalog, provider: "openai-codex", current: current, revision: 3, title: "OpenAI Codex · モデル"})
		if want := []string{"a", "c"}; !slices.Equal(state.options, want) {
			t.Errorf("options = %#v, want %#v (the current model is added)", state.options, want)
		}
		if state.selection != 1 {
			t.Errorf("selection = %d, want the added current model", state.selection)
		}
		if state.hint != "catalog unavailable for current model; current effort only" {
			t.Errorf("hint = %q", state.hint)
		}
	})

	t.Run("authoritative list without the current model", func(t *testing.T) {
		catalog := modelcatalog.Catalog{Available: true, Authoritative: true, Models: []modelcatalog.Model{{ID: "a", Name: "a"}}}
		current := &sessionstore.RuntimeSelection{Provider: "claude-code", Model: "c", Name: "c"}
		state := mobileModelPicker(mobileModelStage{catalog: catalog, provider: "claude-code", current: current, revision: 3, title: "Claude Code · モデル"})
		if want := []string{"a"}; !slices.Equal(state.options, want) {
			t.Errorf("options = %#v, want %#v (nothing is added)", state.options, want)
		}
		if state.hint != "Claude Code · discovered catalog; current model unavailable" {
			t.Errorf("hint = %q", state.hint)
		}
	})

	t.Run("effort rules", func(t *testing.T) {
		stage := mobileModelStage{provider: "openai-codex", hint: "model hint"}
		model := modelcatalog.Model{
			ID:            "m",
			Name:          "m",
			Efforts:       []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh, llm.ReasoningEffortUltra},
			DefaultEffort: llm.ReasoningEffortMedium,
		}
		current := &sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "m", Name: "m", Effort: llm.ReasoningEffortHigh}
		state := mobileEffortPicker(stage, model, current)
		if want := []string{"low", "medium", "high"}; !slices.Equal(state.options, want) {
			t.Errorf("options = %#v, want %#v", state.options, want)
		}
		if state.selection != 2 {
			t.Errorf("selection = %d, want the current effort high", state.selection)
		}
		if !state.back {
			t.Error("back = false, want true")
		}
		if state.hint != "model hint" {
			t.Errorf("hint = %q, want the model picker's hint", state.hint)
		}
		data := state.data.(mobileEffortStage)
		if got := mobileSelectedEffort(data, 2); got != llm.ReasoningEffortHigh {
			t.Errorf("selected effort = %q, want high", got)
		}
	})

	t.Run("effort default when the current model differs", func(t *testing.T) {
		stage := mobileModelStage{provider: "openai-codex"}
		model := modelcatalog.Model{ID: "m", Name: "m", Efforts: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium}, DefaultEffort: llm.ReasoningEffortMedium}
		state := mobileEffortPicker(stage, model, nil)
		if state.selection != 1 {
			t.Errorf("selection = %d, want the model's default medium", state.selection)
		}
	})

	t.Run("effort unsupported by the model", func(t *testing.T) {
		model := modelcatalog.Model{ID: "m", Name: "m", SupportsEffort: mobileTestPickerBool(false), Efforts: []llm.ReasoningEffort{llm.ReasoningEffortHigh}, DefaultEffort: llm.ReasoningEffortHigh}
		state := mobileEffortPicker(mobileModelStage{provider: "openai-codex"}, model, nil)
		if want := []string{"No effort parameter (not supported by this model)"}; !slices.Equal(state.options, want) {
			t.Errorf("options = %#v, want %#v", state.options, want)
		}
		if got := mobileSelectedEffort(state.data.(mobileEffortStage), 0); got != "" {
			t.Errorf("selected effort = %q, want none", got)
		}
	})

	t.Run("effort capability unverified", func(t *testing.T) {
		model := modelcatalog.Model{ID: "m", Name: "m", EffortUnknown: true}
		state := mobileEffortPicker(mobileModelStage{provider: "openai-codex"}, model, nil)
		if want := []string{"No effort parameter (capability unverified)"}; !slices.Equal(state.options, want) {
			t.Errorf("options = %#v, want %#v", state.options, want)
		}
		if got := mobileSelectedEffort(state.data.(mobileEffortStage), 0); got != "" {
			t.Errorf("selected effort = %q, want none", got)
		}
	})

	t.Run("unsupported efforts keep the hint", func(t *testing.T) {
		model := modelcatalog.Model{ID: "m", Name: "m", Efforts: []llm.ReasoningEffort{llm.ReasoningEffortLow}, DefaultEffort: llm.ReasoningEffortLow, UnsupportedEfforts: true}
		state := mobileEffortPicker(mobileModelStage{provider: "openai-codex", hint: "model hint"}, model, nil)
		if state.hint != "catalog efforts unsupported by this harness are omitted" {
			t.Errorf("hint = %q", state.hint)
		}
	})

	t.Run("ultra becomes max", func(t *testing.T) {
		model := modelcatalog.Model{
			ID:            "m",
			Name:          "m",
			Efforts:       []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMax, llm.ReasoningEffortUltra},
			DefaultEffort: llm.ReasoningEffortUltra,
		}
		current := &sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "m", Name: "m", Effort: llm.ReasoningEffortUltra}
		state := mobileEffortPicker(mobileModelStage{provider: "openai-codex"}, model, current)
		if want := []string{"low", "max"}; !slices.Equal(state.options, want) {
			t.Errorf("options = %#v, want %#v", state.options, want)
		}
		if state.selection != 1 {
			t.Errorf("selection = %d, want max", state.selection)
		}
		if got := mobileSelectedEffort(state.data.(mobileEffortStage), 1); got != llm.ReasoningEffortMax {
			t.Errorf("selected effort = %q, want max", got)
		}
	})

	t.Run("empty list hints", func(t *testing.T) {
		state := mobileModelPicker(mobileModelStage{catalog: modelcatalog.Catalog{}})
		if len(state.options) != 0 {
			t.Fatalf("options = %#v, want none", state.options)
		}
		if state.hint != "catalog unavailable; no observed current selection" {
			t.Errorf("hint = %q", state.hint)
		}
	})
}

// I10: /stop は4つの選択肢を開き、メインエージェントを初めに選ぶ（6.4）。
func TestMobilePickerI10StopPicker(t *testing.T) {
	view := mobileTestPickerView(t, &mobileTestPickerHost{}, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
	part, state := mobileTestPickerTake(t, view, mobileStartStop(t.Context(), view))
	if part.Kind != mobilePartPicker || part.Title != "止める" {
		t.Fatalf("part = %#v, want the /stop picker", part)
	}
	want := []string{
		"サブエージェント: 子をすべて取り消す",
		"メインエージェント: いまの作業を中断する（子は続く）",
		"メインエージェントとサブエージェント",
		"セッション: すぐ止める（/resume で再開できる）",
	}
	if !slices.Equal(part.Options, want) {
		t.Errorf("options = %#v, want %#v", part.Options, want)
	}
	if part.Selection != 1 {
		t.Errorf("selection = %d, want the main agent", part.Selection)
	}
	if part.Back {
		t.Error("back = true, want false")
	}
	if want := []string{"/stop sub", "/stop main", "/stop main+sub", "/stop session"}; !slices.Equal(state.data.([]string), want) {
		t.Errorf("lines = %#v, want %#v", state.data, want)
	}
}

// mobileTestPickerServer は、表示を1つ開いた状態で pick の経路を配る（6.3）。
func mobileTestPickerServer(t *testing.T, view *mobileView) *httptest.Server {
	t.Helper()
	bridge := newMobileBridge(t.TempDir(), io.Discard)
	bridge.mu.Lock()
	bridge.views[view.id] = view
	bridge.mu.Unlock()
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	return server
}

// mobileTestPickerPost は pick の要求を1つ送り、状態コードと本文を返す。
func mobileTestPickerPost(t *testing.T, server *httptest.Server, id, body string) (int, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/sessions/"+id+"/pick", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("POST pick: %v", err)
	}
	defer response.Body.Close()
	return response.StatusCode, mustRead(t, response.Body)
}

func mustRead(t *testing.T, body io.Reader) []byte {
	t.Helper()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return raw
}

// mobileTestPickerOpen は、この ID のピッカーがまだ開いているかを返す。
func mobileTestPickerOpen(view *mobileView, id string) bool {
	view.pickMu.Lock()
	defer view.pickMu.Unlock()
	picker := view.pickers[mobileDeviceRef{}]
	return picker != nil && picker.id == id
}

// I10（選択）: 選んだ行は、pick の経路から入力したのと同じに実行される（6.4）。
// 入力 ID は、pick のたびに新しく作る。
func TestMobilePickerI10PickStopMain(t *testing.T) {
	host := &mobileTestPickerHost{}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
	server := mobileTestPickerServer(t, view)
	part := mobileStartStop(t.Context(), view).(mobilePickerReply)

	status, raw := mobileTestPickerPost(t, server, view.id, fmt.Sprintf(`{"picker":%q,"choice":1}`, part.Picker))
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", status, raw)
	}
	var notice mobileNoticeReply
	if err := json.Unmarshal(raw, &notice); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if notice.Kind != mobilePartNotice || notice.Level != mobileLevelInfo || notice.Text != "停止を要求しました" {
		t.Errorf("part = %#v, want the stop notice of 5.2", notice)
	}
	inputs := host.submitted()
	if len(inputs) != 1 {
		t.Fatalf("submitted %d inputs, want the one interrupt", len(inputs))
	}
	control, err := inputs[0].DecodeControlMessage()
	if err != nil {
		t.Fatalf("decode control: %v", err)
	}
	if control.Mode != inbox.InterruptAgent || control.Reason != "mobile user requested stop" {
		t.Errorf("control = %#v, want the interrupt of 5.2", control)
	}
	if !strings.HasSuffix(string(inputs[0].ID), ".1") {
		t.Errorf("input ID = %q, want <id>.1", inputs[0].ID)
	}
	if mobileTestPickerOpen(view, part.Picker) {
		t.Error("the picker is still open after its choice, want it closed")
	}
}

// I24: pick は、変わったピッカー、範囲外の選択、戻れない back を断る（6.3）。
func TestMobilePickerI24PickErrors(t *testing.T) {
	view := mobileTestPickerView(t, &mobileTestPickerHost{}, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })
	server := mobileTestPickerServer(t, view)
	part := mobileStartStop(t.Context(), view).(mobilePickerReply)
	stop := func(body string) (int, mobileErrorReply) {
		t.Helper()
		status, raw := mobileTestPickerPost(t, server, view.id, body)
		var reply mobileErrorReply
		if status != http.StatusOK {
			if err := json.Unmarshal(raw, &reply); err != nil {
				t.Fatalf("decode %s: %v", raw, err)
			}
		}
		return status, reply
	}

	t.Run("method", func(t *testing.T) {
		response, err := http.Get(server.URL + "/sessions/" + view.id + "/pick")
		if err != nil {
			t.Fatalf("GET pick: %v", err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("status = %d, want %d", response.StatusCode, http.StatusMethodNotAllowed)
		}
		var reply mobileErrorReply
		if err = json.Unmarshal(mustRead(t, response.Body), &reply); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if reply.Error != "method_not_allowed" || reply.Message != "この経路では POST だけを使えます" {
			t.Errorf("reply = %#v", reply)
		}
	})

	t.Run("not opened", func(t *testing.T) {
		status, raw := mobileTestPickerPost(t, server, "unknown.default", fmt.Sprintf(`{"picker":%q,"choice":0}`, part.Picker))
		var reply mobileErrorReply
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		if status != http.StatusConflict || reply.Error != "not_open" {
			t.Errorf("status = %d, reply = %#v, want 409 not_open", status, reply)
		}
	})

	t.Run("changed picker", func(t *testing.T) {
		status, reply := stop(`{"picker":"0123456789abcdef","choice":1}`)
		if status != http.StatusConflict || reply.Error != "picker_changed" {
			t.Errorf("status = %d, reply = %#v, want 409 picker_changed", status, reply)
		}
	})

	t.Run("both choice and back", func(t *testing.T) {
		status, reply := stop(fmt.Sprintf(`{"picker":%q,"choice":1,"back":true}`, part.Picker))
		if status != http.StatusBadRequest || reply.Error != "invalid_input" {
			t.Errorf("status = %d, reply = %#v, want 400 invalid_input", status, reply)
		}
	})

	t.Run("neither choice nor back", func(t *testing.T) {
		status, reply := stop(fmt.Sprintf(`{"picker":%q}`, part.Picker))
		if status != http.StatusBadRequest || reply.Error != "invalid_input" {
			t.Errorf("status = %d, reply = %#v, want 400 invalid_input", status, reply)
		}
	})

	t.Run("malformed body", func(t *testing.T) {
		status, reply := stop(`{"picker":`)
		if status != http.StatusBadRequest || reply.Error != "invalid_input" {
			t.Errorf("status = %d, reply = %#v, want 400 invalid_input", status, reply)
		}
	})

	t.Run("choice of another type", func(t *testing.T) {
		status, reply := stop(fmt.Sprintf(`{"picker":%q,"choice":"1"}`, part.Picker))
		if status != http.StatusBadRequest || reply.Error != "invalid_input" {
			t.Errorf("status = %d, reply = %#v, want 400 invalid_input", status, reply)
		}
	})

	t.Run("choice out of range", func(t *testing.T) {
		status, reply := stop(fmt.Sprintf(`{"picker":%q,"choice":4}`, part.Picker))
		if status != http.StatusBadRequest || reply.Error != "invalid_choice" {
			t.Errorf("status = %d, reply = %#v, want 400 invalid_choice", status, reply)
		}
		if !mobileTestPickerOpen(view, part.Picker) {
			t.Error("the picker closed on an invalid choice, want it open to choose again")
		}
	})

	t.Run("back where the picker offers none", func(t *testing.T) {
		status, reply := stop(fmt.Sprintf(`{"picker":%q,"back":true}`, part.Picker))
		if status != http.StatusBadRequest || reply.Error != "invalid_choice" {
			t.Errorf("status = %d, reply = %#v, want 400 invalid_choice", status, reply)
		}
		if !mobileTestPickerOpen(view, part.Picker) {
			t.Error("the picker closed on an invalid back step, want it open to choose")
		}
	})
}

// I28: モデルの一覧を読み込み中でも、/stop は止まらない（5.1、7.1）。
func TestMobilePickerI28StopWhileModelListLoads(t *testing.T) {
	host := &mobileTestPickerHost{
		catalogs:  map[string]modelcatalog.Catalog{"": mobileTestPickerCodexCatalog()},
		providers: mobileTestPickerProviders(),
		block:     make(chan struct{}),
		entered:   make(chan struct{}, 1),
	}
	view := mobileTestPickerView(t, host, func() tui.Snapshot { return mobileTestPickerSnapshot(mobileTestPickerSelection()) })

	loaded := make(chan any, 1)
	go func() { loaded <- mobileStartModel(t.Context(), view, false) }()
	select {
	case <-host.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the model list read did not start")
	}

	stopped := make(chan mobilePickerReply, 1)
	go func() { stopped <- mobileStartStop(t.Context(), view).(mobilePickerReply) }()
	select {
	case part := <-stopped:
		if part.Title != "止める" || part.Selection != 1 {
			t.Errorf("stop picker = %#v, want the main agent selected", part)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mobileStartStop waited for the model list")
	}

	close(host.block)
	select {
	case part := <-loaded:
		reply, ok := part.(mobilePickerReply)
		if !ok {
			t.Fatalf("loaded part = %#v, want a picker", part)
		}
		if reply.Title != "接続先" {
			t.Errorf("loaded picker = %#v, want the provider picker", reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mobileStartModel did not return after the model list loaded")
	}
}
