//go:build linux || darwin

package main

import (
	"context"

	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// 6.1 と 6.3 のピッカーの種別。
const (
	mobilePickerPermission = "permission"
	mobilePickerFullAccess = "full-access"
)

// mobilePermissionOptions は 6.1 の選択肢。文言は TUI と同じ。
var mobilePermissionOptions = []string{"Read Only · 読むだけ", "Ask · 書き込みと実行の前に確認", "Full Access · 確認なし。OS の隔離ではありません"}

// mobileFullAccessDetail は 6.3 の本文。3行の文をそのまま置く。
const mobileFullAccessDetail = "・PC 上で、承認なしにコマンドやファイル変更が実行されます。OS の隔離ではありません。\n" +
	"・この設定は、このセッションだけのものではありません。ワークスペースに保存され、以後に開くセッションと再開するセッションの初めの権限になります。Host を起動し直しても残ります。\n" +
	"・切り替えた時点の承認待ちは、すべて拒否されます。実行中の操作は取り消されます（子エージェントの開始と、読むだけのコマンドは除きます）。"

// mobilePermissionPicker は /permissions のピッカーを返す（6.1）。
// 権限の状態は、表示が採っている状態を使う（4.4）。承認待ちは並べない（15章の1）。
func mobilePermissionPicker(ctx context.Context, view *mobileView) any {
	snapshot := view.take()
	state := view.permissionState(snapshot)
	picker := &mobilePickerState{
		kind:       mobilePickerPermission,
		generation: snapshot.Generation,
		revision:   state.Revision,
		title:      "権限 · " + state.Mode.Label(),
		hint:       "権限を選んでください",
		options:    append([]string(nil), mobilePermissionOptions...),
	}
	if state.Stopped {
		picker.title = "権限 · 停止中"
		picker.options = nil
		picker.hint = "/resume で再開すると、前に選んだ権限を使います"
		return mobileStartPicker(ctx, view, picker)
	}
	if !state.Enabled {
		picker.options = nil
		picker.hint = "この設定では権限を変更できません。権限を選べる設定で起動してください"
		return mobileStartPicker(ctx, view, picker)
	}
	switch state.Mode {
	case permission.Ask:
		picker.selection = 1
	case permission.FullAccess:
		picker.selection = 2
	}
	return mobileStartPicker(ctx, view, picker)
}

// mobileFullAccessPicker は Full Access にする前の確認を返す（6.3）。
func mobileFullAccessPicker(ctx context.Context, view *mobileView, selection *mobilePickerState) any {
	return mobileStartPicker(ctx, view, &mobilePickerState{
		kind:       mobilePickerFullAccess,
		generation: selection.generation,
		revision:   selection.revision,
		title:      "Full Access にしますか？",
		detail:     mobileFullAccessDetail,
		options:    []string{"Full Access にする", "やめる"},
		selection:  1,
		back:       true,
	})
}

// mobileSetMode は権限モードを変えて、4.5 の部品を返す（6.4）。
// 採った状態は自分で書き換えない。watch が届ける（4.4）。
func mobileSetMode(ctx context.Context, view *mobileView, mode permission.Mode, selected *mobilePickerState) any {
	// 別端末の操作中に、その購読接続を閉じない。
	view.permissionMu.Lock()
	defer view.permissionMu.Unlock()
	stale := mobileNotice(mobileLevelWarning, "権限や承認待ちが更新されました。/permissions を開いてもう一度選んでください", false)
	snapshot, err := view.permissions.Inspect(ctx, view.name, 0, 1)
	if err != nil {
		return mobileNotice(mobileLevelError, "権限を変更できませんでした", false)
	}
	// Full Access の確認を含め、選択を開始した版にだけ適用する。
	if selected.generation == "" || selected.revision == 0 || snapshot.Generation != selected.generation || snapshot.Permissions.Revision != selected.revision {
		return stale
	}
	watch, err := mobileOpenWatch(view, selected.generation)
	if err != nil {
		return mobileWatchError(err, "権限を変更できませんでした")
	}
	if watch.connection.Initial.Revision != selected.revision {
		return stale
	}
	request := permission.ControlRequest{Action: "set_mode", Expected: selected.revision, Mode: mode}
	if _, err = watch.connection.Request(ctx, request); err == nil {
		return mobileNotice(mobileLevelInfo, "権限を変更しました: "+mode.Label(), false)
	}
	if mobileApprovalStale(err) {
		return stale
	}
	return mobileNotice(mobileLevelError, "権限を変更できませんでした", false)
}
