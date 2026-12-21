//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

// mobileInputRequest は POST /sessions/{id}/input の本文（4.1）。
type mobileInputRequest struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// serveInput は POST /sessions/{id}/input に答える（4章）。
func (b *mobileBridge) serveInput(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では POST だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	var request mobileInputRequest
	if err := json.UnmarshalDecode(jsontext.NewDecoder(r.Body), &request); err != nil {
		b.fail(w, r, mobileFail("invalid_input", err))
		return
	}
	if request.ID == "" || strings.TrimSpace(request.Text) == "" {
		b.fail(w, r, mobileFail("invalid_input", nil))
		return
	}
	mobileReply(w, b.output, http.StatusOK, mobileInputPart(r.Context(), view, inbox.ID(request.ID), request.Text))
}

// mobileInputPart は1行を 4.2 のコマンドかチャットに振り分ける。
func mobileInputPart(ctx context.Context, view *mobileView, inputID inbox.ID, text string) any {
	if line, command := mobileRoute(text); command {
		return mobileRunCommand(ctx, view, inputID, line)
	}
	return mobileSendChat(ctx, view, inputID, text)
}

// mobileInputProvider は失敗の通知に添える接続先（4.6）。
func mobileInputProvider(snap tui.Snapshot) string {
	if snap.Selection == nil {
		return ""
	}
	return snap.Selection.Provider
}

// mobileSendChat はチャットを1つ送って 4.5 の部品を返す（4.3）。
func mobileSendChat(ctx context.Context, view *mobileView, inputID inbox.ID, text string) any {
	payload, err := json.Marshal(text)
	if err != nil {
		// 行は JSON の文字列から来ていて UTF-8 として正しいので、ここには来ない。
		return mobileNotice(mobileLevelError, mobileFailureText(err, ""), false)
	}
	input := inbox.Input{ID: inputID, Kind: inbox.InputExternal, Payload: payload}
	snap := view.take()
	return mobileSubmitNew(ctx, view, snap, &mobileRetry{
		id: inputID, generation: snap.Generation, inputs: []inbox.Input{input},
	})
}

// mobileRunCommand はコマンドを1つ実行して 4.5 の部品を返す（5章、7章）。
func mobileRunCommand(ctx context.Context, view *mobileView, inputID inbox.ID, line string) any {
	parts := strings.Fields(line)
	switch parts[0] {
	case "/stop":
		return mobileInputStop(ctx, view, inputID, parts)
	case "/resume":
		snap := view.take()
		if _, err := view.host.Open(ctx, host.Resume, view.name); err != nil {
			return mobileNotice(mobileLevelError, mobileFailureText(err, mobileInputProvider(snap)), false)
		}
		return mobileNotice(mobileLevelInfo, "セッションを再開しました", false)
	case "/retry":
		return mobileInputRetry(ctx, view)
	case "/login":
		return mobileSheetReply{Kind: mobilePartSheet, Title: "ログイン", Text: strings.Join([]string{
			"Codex: Bash で codex login を実行してください。",
			"Claude: 別の Bash で claude を起動し、その中で /login を実行してください。",
			"ログイン後は /model refresh、または /model で接続先を選んでください。",
		}, "\n")}
	case "/help":
		return mobileNotice(mobileLevelInfo, "コマンドの一覧は、入力欄の左のボタンから開けます", false)
	case "/view", "/detach":
		return mobileNotice(mobileLevelInfo, "スマホでは使いません", false)
	case "/analyze",
		"/children", "/child", "/child-history", "/child-next", "/child-send", "/child-cancel", "/child-resume", "/child-retry":
		return mobileNotice(mobileLevelInfo, "スマホではまだ使えません。PC の TUI で使ってください", false)
	case "/permissions":
		if len(parts) > 1 {
			return mobileNotice(mobileLevelWarning, "使い方: /permissions", false)
		}
		return mobilePermissionPicker(ctx, view)
	case "/model":
		switch {
		case len(parts) == 1:
			return mobileStartModel(ctx, view, false)
		case len(parts) == 2 && parts[1] == "refresh":
			return mobileStartModel(ctx, view, true)
		case len(parts) == 2 && parts[1] == "versions":
			return mobileModelVersions(ctx, view, "")
		case len(parts) == 3 && parts[1] == "versions" && (parts[2] == "latest" || parts[2] == "all"):
			return mobileModelVersions(ctx, view, parts[2])
		case len(parts) >= 2 && parts[1] == "versions":
			return mobileNotice(mobileLevelWarning, "使い方: /model [refresh] | /model versions [latest | all]", false)
		}
		return mobileNotice(mobileLevelWarning, "使い方: /model [refresh]", false)
	case "/export":
		return mobileStartExport(ctx, view, strings.Join(parts[1:], " "))
	case "/copy":
		return mobileStartCopy(ctx, view, strings.Join(parts[1:], " "))
	}
	// TUI にだけあるコマンドや将来追加されるコマンドも会話には送信しない。
	return mobileNotice(mobileLevelInfo, "スマホではまだ使えません。PC の TUI で使ってください", false)
}

// mobileModelVersions runs /model versions [latest | all] (run.go:1206-1232).
func mobileModelVersions(ctx context.Context, view *mobileView, want string) any {
	snapshot := view.take()
	reply, err := modelExchange(ctx, view.host.Extension, modelRequest{Action: "model.versions", ID: view.name, ModelVersions: want})
	if err != nil {
		return mobileNotice(mobileLevelWarning, mobileFailureText(err, mobileInputProvider(snapshot)), false)
	}
	text := "モデルの版: " + reply.ModelVersions
	if reply.ModelVersionsProblem != "" {
		text += "\nmodel-versions.json が読めません（latest として扱います）: " + reply.ModelVersionsProblem
	}
	return mobileNotice(mobileLevelInfo, text, false)
}

// mobileInputStop は /stop を実行して 4.5 の部品を返す（5.2）。
func mobileInputStop(ctx context.Context, view *mobileView, inputID inbox.ID, parts []string) any {
	if len(parts) == 1 {
		return mobileStartStop(ctx, view)
	}
	var modes []inbox.ControlMode
	if len(parts) == 2 {
		modes = map[string][]inbox.ControlMode{
			"sub":      {inbox.CancelChildren},
			"main":     {inbox.InterruptAgent},
			"main+sub": {inbox.InterruptAgent, inbox.CancelChildren},
			"session":  {inbox.StopHard},
			"now":      {inbox.StopHard},
			"idle":     {inbox.StopWhenIdle},
		}[parts[1]]
	}
	if len(modes) == 0 {
		return mobileNotice(mobileLevelWarning, "使い方: /stop [sub | main | main+sub | session]", false)
	}
	snap := view.take()
	generation := mobilePickerGeneration(ctx, snap.Generation)
	inputs := make([]inbox.Input, len(modes))
	for i, mode := range modes {
		payload, _ := json.Marshal(inbox.ControlMessage{Mode: mode, Reason: "mobile user requested stop"})
		inputs[i] = inbox.Input{ID: inbox.ID(string(inputID) + "." + strconv.Itoa(i+1)), Kind: inbox.InputControl, Payload: payload}
	}
	return mobileSubmitNew(ctx, view, snap, &mobileRetry{id: inputID, generation: generation, inputs: inputs})
}

// Only the unacknowledged suffix is eligible for /retry. In particular, if
// cancelling children failed, do not interrupt the main agent a second time.
func mobileSubmitInputs(ctx context.Context, view *mobileView, generation string, inputs []inbox.Input) ([]inbox.Input, error) {
	for i, input := range inputs {
		if _, err := view.host.Submit(ctx, view.name, generation, input); err != nil {
			return inputs[i:], err
		}
	}
	return nil, nil
}

func mobileSubmitNew(ctx context.Context, view *mobileView, snap tui.Snapshot, request *mobileRetry) any {
	for _, pending := range view.retryChoices(ctx) {
		if pending.id == request.id {
			return mobileNotice(mobileLevelWarning, "この操作は送信結果を確認できませんでした。/retry で未完了の操作を再送できます。", true)
		}
	}
	remaining, err := mobileSubmitInputs(ctx, view, request.generation, request.inputs)
	if err != nil {
		request.inputs = remaining
		if !view.rememberRetry(ctx, request) {
			return mobileNotice(mobileLevelError, mobileFailureText(err, mobileInputProvider(snap))+" 再送待ちが上限に達したため、今回の入力は保持できません。", false)
		}
		return mobileRetryFailure(err, snap, remaining)
	}
	return mobileInputDelivered(request)
}

func mobileInputDelivered(request *mobileRetry) any {
	if request.inputs[0].Kind == inbox.InputControl {
		return mobileNotice(mobileLevelInfo, "停止を要求しました", false)
	}
	return mobileSent()
}

func mobileRetryFailure(err error, snap tui.Snapshot, remaining []inbox.Input) mobileNoticeReply {
	message := mobileFailureText(err, mobileInputProvider(snap))
	if remaining[0].Kind == inbox.InputControl && strings.HasSuffix(string(remaining[0].ID), ".2") {
		message += " メインの中断は要求済みです。/retry で子の停止だけを再送できます。"
	}
	return mobileNotice(mobileLevelError, message, true)
}

// mobileInputRetry は複数の送信結果が不明なときだけ対象を選び直す。
// 未送信の本文を再送するつもりで停止要求が送られることを防ぐ。
func mobileInputRetry(ctx context.Context, view *mobileView) any {
	choices := view.retryChoices(ctx)
	switch len(choices) {
	case 0:
		return mobileNotice(mobileLevelInfo, "送り直す入力はありません", false)
	case 1:
		return mobileRetrySelected(ctx, view, choices[0])
	}
	options := make([]string, len(choices))
	for i, retry := range choices {
		options[i] = strconv.Itoa(i+1) + ". " + mobileRetryLabel(retry.inputs)
	}
	return mobileStartPicker(ctx, view, &mobilePickerState{
		kind: mobilePickerRetry, title: "再送する操作", options: options, data: choices,
	})
}

func mobileRetryLabel(inputs []inbox.Input) string {
	if inputs[0].Kind == inbox.InputControl {
		if len(inputs) > 1 {
			return "メインと子を停止"
		}
		var control inbox.ControlMessage
		_ = json.Unmarshal(inputs[0].Payload, &control)
		switch control.Mode {
		case inbox.CancelChildren:
			return "子だけを停止"
		case inbox.InterruptAgent:
			return "メインを中断"
		case inbox.StopWhenIdle:
			return "作業完了時にセッションを停止"
		default:
			return "セッションを停止"
		}
	}
	var text string
	_ = json.Unmarshal(inputs[0].Payload, &text)
	preview := []rune(strings.Join(strings.Fields(tui.SafeText(text)), " "))
	if len(preview) > 48 {
		preview = append(preview[:48], '…')
	}
	return "メッセージ「" + string(preview) + "」"
}

func mobileRetrySelected(ctx context.Context, view *mobileView, retry *mobileRetry) any {
	if !view.claimRetry(ctx, retry) {
		return mobileNotice(mobileLevelInfo, "この操作は送信中か、すでに再送済みです", false)
	}
	snap := view.take()
	// A message can be retried after /resume (I3). A control command can
	// only affect the session generation that was displayed when requested.
	if retry.inputs[0].Kind == inbox.InputControl && (retry.generation == "" || retry.generation != snap.Generation) {
		view.finishRetry(ctx, retry, nil)
		return mobileNotice(mobileLevelWarning, "セッションが変わったため、停止要求は再送しません。必要な場合は /stop を開き直してください。", false)
	}
	remaining, err := mobileSubmitInputs(ctx, view, snap.Generation, retry.inputs)
	view.finishRetry(ctx, retry, remaining)
	if err != nil {
		return mobileRetryFailure(err, snap, remaining)
	}
	return mobileInputDelivered(retry)
}
