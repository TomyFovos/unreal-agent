//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// 6.1 と 6.3 と 6.4 の文言は、ブリッジの言い回しが変わったらここで分かるように
// 書き出す。
const (
	mobileTestModeHint         = "権限を選んでください"
	mobileTestModeDisabledHint = "この設定では権限を変更できません。権限を選べる設定で起動してください"
	mobileTestModeStoppedHint  = "/resume で再開すると、前に選んだ権限を使います"
	mobileTestModeChangedAsk   = "権限を変更しました: Ask for Approval"
	mobileTestModeChangedFull  = "権限を変更しました: Full Access"
	mobileTestModeFailed       = "権限や承認待ちが更新されました。/permissions を開いてもう一度選んでください"
)

// mobileTestModeOptions は 6.1 の選択肢（文言は仕様のまま）。
var mobileTestModeOptions = []string{"Read Only · 読むだけ", "Ask · 書き込みと実行の前に確認", "Full Access · 確認なし。OS の隔離ではありません"}

// mobileTestModeDetail は 6.3 の本文（3行、先頭の「・」込み）。
const mobileTestModeDetail = "・PC 上で、承認なしにコマンドやファイル変更が実行されます。OS の隔離ではありません。\n" +
	"・この設定は、このセッションだけのものではありません。ワークスペースに保存され、以後に開くセッションと再開するセッションの初めの権限になります。Host を起動し直しても残ります。\n" +
	"・切り替えた時点の承認待ちは、すべて拒否されます。実行中の操作は取り消されます（子エージェントの開始と、読むだけのコマンドは除きます）。"

// mobileTestModeView は、表示が採っている権限の状態を持つ表示を作る（4.4）。
// ピッカーは表示のスナップショットから状態を得るので（6.1）、スナップショットも
// 同じ状態にする。
func mobileTestModeView(t *testing.T, state permission.ModeSnapshot) *mobileView {
	t.Helper()
	view := mobileNewView(t.Context(), "r-0123456789abcdef.default", session.ID("default"), nil, 0)
	t.Cleanup(view.stop)
	view.mu.Lock()
	view.adopted = mobileAdopted{generation: "generation-mode", state: state}
	view.mu.Unlock()
	view.take = func() tui.Snapshot {
		return tui.Snapshot{ID: view.name, Generation: "generation-mode", Permissions: state}
	}
	return view
}

// mobileTestModeHost は 6.4 の Inspect、WatchPermissions、Request を差し替える。
// 何回、どの順で呼ばれたかと、送った Expected を記録する。
type mobileTestModeHost struct {
	mu sync.Mutex

	// views は Inspect の答えを順に返す。足りなければ失敗させる。
	views      []host.View
	inspectErr error

	initial   permission.ModeSnapshot
	updates   chan permission.ModeSnapshot
	watchErr  error
	responses []error

	inspections []session.ID
	watched     []string
	requests    []permission.ControlRequest
}

func (h *mobileTestModeHost) Inspect(_ context.Context, id session.ID, _ sessionstore.Sequence, _ int) (host.View, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.inspections = append(h.inspections, id)
	if h.inspectErr != nil {
		return host.View{}, h.inspectErr
	}
	if len(h.inspections) > len(h.views) {
		return host.View{}, errors.New("mobileTestModeHost: unexpected Inspect")
	}
	return h.views[len(h.inspections)-1], nil
}

func (h *mobileTestModeHost) ObservePermissions(_ context.Context, _ session.ID, generation string) (permission.ControlConnection, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.watched = append(h.watched, generation)
	if h.watchErr != nil {
		return permission.ControlConnection{}, h.watchErr
	}
	return permission.ControlConnection{
		Initial: h.initial,
		Updates: h.updates,
		Cancel:  func() {},
		Request: h.request,
	}, nil
}

func (h *mobileTestModeHost) request(_ context.Context, request permission.ControlRequest) (permission.ControlReply, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, request)
	if index := len(h.requests) - 1; index < len(h.responses) && h.responses[index] != nil {
		return permission.ControlReply{}, h.responses[index]
	}
	return permission.ControlReply{Snapshot: permission.ModeSnapshot{Enabled: true, Mode: request.Mode, Revision: request.Expected + 1}}, nil
}

// mobileTestModeCalls は Inspect の回数と、watch を開いた世代、送った要求を返す。
func (h *mobileTestModeHost) mobileTestModeCalls() (int, []string, []permission.ControlRequest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.inspections), slices.Clone(h.watched), slices.Clone(h.requests)
}

// K9（13.2）: /permissions のピッカー。通常は3つの選択肢といまのモードの位置、
// 権限の管理が無効、またはセッションが止まっているときは選択肢なしで補足（6.1）。
func TestMobilePermissionModeK9Picker(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		cases := []struct {
			mode      permission.Mode
			title     string
			selection int
		}{
			{permission.ReadOnly, "権限 · Read Only", 0},
			{permission.Ask, "権限 · Ask for Approval", 1},
			{permission.FullAccess, "権限 · Full Access", 2},
		}
		for _, test := range cases {
			view := mobileTestModeView(t, permission.ModeSnapshot{Enabled: true, Mode: test.mode, Revision: 12})
			part, state := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
			if part.Kind != mobilePartPicker || state.kind != mobilePickerPermission {
				t.Fatalf("%s: part = %#v (kind %q), want the permission picker", test.mode, part, state.kind)
			}
			if part.Title != test.title {
				t.Errorf("%s: title = %q, want %q", test.mode, part.Title, test.title)
			}
			if !slices.Equal(part.Options, mobileTestModeOptions) {
				t.Errorf("%s: options = %#v, want %#v", test.mode, part.Options, mobileTestModeOptions)
			}
			if part.Selection != test.selection {
				t.Errorf("%s: selection = %d, want %d (the current mode)", test.mode, part.Selection, test.selection)
			}
			if part.Hint != mobileTestModeHint {
				t.Errorf("%s: hint = %q, want %q", test.mode, part.Hint, mobileTestModeHint)
			}
			if part.Back {
				t.Errorf("%s: the permission picker goes back, want a picker without back", test.mode)
			}
		}
	})
	t.Run("disabled", func(t *testing.T) {
		view := mobileTestModeView(t, permission.ModeSnapshot{Enabled: false, Mode: permission.ReadOnly, Revision: 3})
		part, _ := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
		if len(part.Options) != 0 {
			t.Errorf("options = %#v, want none", part.Options)
		}
		if part.Hint != mobileTestModeDisabledHint {
			t.Errorf("hint = %q, want %q", part.Hint, mobileTestModeDisabledHint)
		}
		if part.Back {
			t.Error("the disabled picker goes back, want a picker without back")
		}
	})
	t.Run("stopped", func(t *testing.T) {
		state := permission.ModeSnapshot{Enabled: true, Mode: permission.ReadOnly, Stopped: true, SelectedMode: permission.Ask, Revision: 4}
		view := mobileTestModeView(t, state)
		part, _ := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
		if want := "権限 · 停止中"; part.Title != want {
			t.Errorf("title = %q, want %q", part.Title, want)
		}
		if len(part.Options) != 0 {
			t.Errorf("options = %#v, want none while stopped", part.Options)
		}
		if part.Hint != mobileTestModeStoppedHint {
			t.Errorf("hint = %q, want %q", part.Hint, mobileTestModeStoppedHint)
		}
		if part.Back {
			t.Error("the stopped picker goes back, want a picker without back")
		}
	})
}

// K9（13.2）: /permissions のピッカーは、表示が採っている権限の状態を使う（6.1、
// 4.4）。poll がまだ何も採っていないふだんの表示でも、いまのモードを映す。
func TestMobilePermissionModePickerDisplayState(t *testing.T) {
	view := mobileNewView(t.Context(), "r-0123456789abcdef.default", session.ID("default"), nil, 0)
	t.Cleanup(view.stop)
	view.take = func() tui.Snapshot {
		return tui.Snapshot{ID: view.name, Generation: "generation-mode",
			Permissions: permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 7}}
	}
	view.mu.Lock()
	adopted := view.adopted
	view.mu.Unlock()
	if adopted.generation != "" || adopted.state.Revision != 0 {
		t.Fatalf("adopted = %#v, want nothing taken yet (the ordinary display)", adopted)
	}

	part, state := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
	if part.Kind != mobilePartPicker || state.kind != mobilePickerPermission {
		t.Fatalf("part = %#v (kind %q), want the permission picker", part, state.kind)
	}
	if want := "権限 · Ask for Approval"; part.Title != want {
		t.Errorf("title = %q, want %q", part.Title, want)
	}
	if !slices.Equal(part.Options, mobileTestModeOptions) {
		t.Errorf("options = %#v, want %#v", part.Options, mobileTestModeOptions)
	}
	if part.Selection != 1 {
		t.Errorf("selection = %d, want 1 (Ask)", part.Selection)
	}
	if part.Hint != mobileTestModeHint {
		t.Errorf("hint = %q, want %q", part.Hint, mobileTestModeHint)
	}
}

// K10（13.2）: Ask の再選択では承認待ちを維持し、実際にモードを
// 切り替えたときだけ拒否する。どちらでもツールを実行しない。
func TestMobilePermissionModeK10Ask(t *testing.T) {
	stage := mobileTestApprovalStageStart(t)
	view := stage.server.bridge.view(stage.id)
	if view == nil {
		t.Fatalf("view %s is not open", stage.id)
	}

	_, selected := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
	part := mobileSetMode(t.Context(), view, permission.Ask, selected)
	notice, ok := part.(mobileNoticeReply)
	if !ok {
		t.Fatalf("part = %#v, want a notice", part)
	}
	if notice.Kind != mobilePartNotice || notice.Level != mobileLevelInfo || notice.Text != mobileTestModeChangedAsk || notice.Retry {
		t.Fatalf("notice = %#v, want the info of the Ask change", notice)
	}

	waiting := inspectInteractive(t, stage.client, session.ID(stage.target.name), func(view host.View) bool {
		if view.Failure != "" {
			t.Fatal(view.Failure)
		}
		return true
	})
	state := waiting.Permissions
	if state.Mode != permission.Ask || state.Revision != selected.revision || len(state.Pending) != 1 || state.Pending[0].ID != stage.operation {
		t.Fatalf("reselecting Ask changed the pending approval: %+v", state)
	}
	effect := filepath.Join(stage.target.workspace, "mobile-approved.txt")
	if _, err := os.Stat(effect); !os.IsNotExist(err) {
		t.Fatalf("reselecting Ask ran the tool: %v", err)
	}

	_, next := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
	changed, ok := mobileSetMode(t.Context(), view, permission.ReadOnly, next).(mobileNoticeReply)
	if !ok || changed.Level != mobileLevelInfo || changed.Retry {
		t.Fatalf("Read Only = %#v, want a successful mode change", changed)
	}
	observed := inspectInteractive(t, stage.client, session.ID(stage.target.name), func(view host.View) bool {
		if view.Failure != "" {
			t.Fatal(view.Failure)
		}
		if len(view.Permissions.Pending) != 0 {
			return false
		}
		for _, op := range view.Operations {
			if op.ToolName == "Bash" && (op.Status == operation.StatusCompleted || op.Status == operation.StatusFailed || op.Status == operation.StatusCanceled) {
				return true
			}
		}
		return false
	})
	if observed.Permissions.Mode != permission.ReadOnly {
		t.Errorf("mode = %q, want %q", observed.Permissions.Mode, permission.ReadOnly)
	}
	var bash []operation.Operation
	for _, op := range observed.Operations {
		if op.ToolName == "Bash" {
			bash = append(bash, op)
		}
	}
	if len(bash) != 1 {
		t.Fatalf("Bash operations = %+v, want the one the mode change denied", bash)
	}
	// 6.3: 承認待ちは拒否として記録され、ツールは走らない。
	if bash[0].Status != operation.StatusCanceled || bash[0].Denial == nil {
		t.Errorf("the Bash operation = %+v, want canceled with a denial", bash[0])
	}
	if _, err := os.Stat(effect); !os.IsNotExist(err) {
		t.Errorf("the denied tool ran: %v", err)
	}

	mobileTestApprovalStop(t, stage)
}

// K11（13.2）: Full Access を選ぶと確認のピッカー（detail に3点、初めの選択は
// 「やめる」、back は真）。「Full Access にする」でモードが変わり、「やめる」で
// 変わらずに done。戻ると 6.1 のピッカー（6.2、6.3）。
func TestMobilePermissionModeK11FullAccess(t *testing.T) {
	fake := &mobileTestModeHost{
		views: []host.View{
			{Generation: "generation-mode", Permissions: permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 7}},
		},
		// watch を開いても表示時の版番号が変わらない。
		initial: permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 7},
	}
	view := mobileTestModeView(t, permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 7})
	view.permissions = fake

	// 6.2: Full Access を選ぶと、確認のピッカーになる。
	part, state := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
	confirm, confirmState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, state, 2, false))
	if confirm.Picker == part.Picker {
		t.Error("the confirmation reused the permission picker's ID, want a new picker")
	}
	if want := "Full Access にしますか？"; confirm.Title != want {
		t.Errorf("title = %q, want %q", confirm.Title, want)
	}
	if want := []string{"Full Access にする", "やめる"}; !slices.Equal(confirm.Options, want) {
		t.Errorf("options = %#v, want %#v", confirm.Options, want)
	}
	if confirm.Selection != 1 {
		t.Errorf("selection = %d, want 1 (やめる)", confirm.Selection)
	}
	if !confirm.Back {
		t.Error("the confirmation does not go back, want back")
	}
	// 6.3: 本文は3行で、先頭は「・」。OS の隔離ではないことを伝える。
	if confirm.Detail != mobileTestModeDetail {
		t.Errorf("detail = %q, want the three lines of 6.3", confirm.Detail)
	}
	lines := strings.Split(confirm.Detail, "\n")
	if len(lines) != 3 {
		t.Errorf("detail has %d lines, want 3: %q", len(lines), confirm.Detail)
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, "・") {
			t.Errorf("detail line %d = %q, want the bullet of 6.3", i, line)
		}
	}
	if !strings.Contains(confirm.Detail, "OS の隔離ではありません") {
		t.Error("the detail does not say that Full Access is no OS sandbox")
	}

	// 6.3: 戻ると、6.1 のピッカー。
	back, backState := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, confirmState, 0, true))
	if want := "権限 · Ask for Approval"; back.Title != want {
		t.Errorf("back title = %q, want %q", back.Title, want)
	}
	if back.Selection != 1 || !slices.Equal(back.Options, mobileTestModeOptions) {
		t.Errorf("back = selection %d, options %#v, want the current mode with the three options", back.Selection, back.Options)
	}

	// 6.3: 「やめる」は何も送らずに done。
	_, confirmState = mobileTestPickerTake(t, view, mobilePick(t.Context(), view, backState, 2, false))
	if done, ok := mobilePick(t.Context(), view, confirmState, 1, false).(mobileDoneReply); !ok || done.Kind != mobilePartDone {
		t.Fatalf("やめる = %#v, want done", done)
	}
	if inspections, watched, requests := fake.mobileTestModeCalls(); inspections != 0 || len(watched) != 0 || len(requests) != 0 {
		t.Fatalf("やめる reached the Host (%d Inspect, %v watches, %d requests), want nothing", inspections, watched, len(requests))
	}

	// 6.3: 「Full Access にする」は 6.4 の手順でモードを変え、成功の notice。
	_, state = mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
	_, confirmState = mobileTestPickerTake(t, view, mobilePick(t.Context(), view, state, 2, false))
	changed := mobilePick(t.Context(), view, confirmState, 0, false)
	notice, ok := changed.(mobileNoticeReply)
	if !ok {
		t.Fatalf("part = %#v, want a notice", changed)
	}
	if notice.Kind != mobilePartNotice || notice.Level != mobileLevelInfo || notice.Text != mobileTestModeChangedFull || notice.Retry {
		t.Fatalf("notice = %#v, want the info of the Full Access change", notice)
	}
	inspections, watched, requests := fake.mobileTestModeCalls()
	if inspections != 1 {
		t.Errorf("Inspect = %d times, want 1 (the generation of 6.4)", inspections)
	}
	if want := []string{"generation-mode"}; !slices.Equal(watched, want) {
		t.Errorf("watches = %#v, want one watch on %#v", watched, want)
	}
	if len(requests) != 1 {
		t.Fatalf("set_mode = %d times, want 1: %#v", len(requests), requests)
	}
	if request := requests[0]; request.Action != "set_mode" || request.Mode != permission.FullAccess || request.Expected != 7 {
		t.Errorf("request = %#v, want set_mode to Full Access with the displayed revision 7", request)
	}
}

// K12（13.2）: いまのモードを選ぶと、set_mode を送らず、done が返る。承認待ちは
// そのまま残る（6.2、15章の2）。
func TestMobilePermissionModeK12CurrentMode(t *testing.T) {
	fake := &mobileTestModeHost{}
	state := permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 7,
		Pending: []permission.Pending{{ID: "op-1", Tool: "Bash"}}}
	view := mobileTestModeView(t, state)
	view.permissions = fake

	part, picker := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
	if part.Selection != 1 {
		t.Fatalf("selection = %d, want 1 (Ask)", part.Selection)
	}
	done, ok := mobilePick(t.Context(), view, picker, part.Selection, false).(mobileDoneReply)
	if !ok || done.Kind != mobilePartDone {
		t.Fatalf("picking the current mode = %#v, want done", done)
	}
	if inspections, watched, requests := fake.mobileTestModeCalls(); inspections != 0 || len(watched) != 0 || len(requests) != 0 {
		t.Errorf("the current mode reached the Host (%d Inspect, %v watches, %d requests), want nothing", inspections, watched, len(requests))
	}
	view.mu.Lock()
	adopted := view.adopted.state
	view.mu.Unlock()
	if len(adopted.Pending) != 1 || adopted.Pending[0].ID != "op-1" {
		t.Errorf("adopted pending = %#v, want op-1 to stay", adopted.Pending)
	}
}

// K13（13.2）: 権限版が変わったら、モードの変更を再送せず warning を返す。
func TestMobilePermissionModeK13NoRetry(t *testing.T) {
	fake := &mobileTestModeHost{
		views: []host.View{
			{Generation: "generation-mode", Permissions: permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 5}},
			{Generation: "generation-mode", Permissions: permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 9}},
		},
		initial:   permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 5},
		responses: []error{&gateway.Error{Code: "stale_permission_control"}, &gateway.Error{Code: "stale_permission_control"}},
	}
	view := mobileTestModeView(t, permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 5})
	view.permissions = fake

	_, selected := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
	part := mobileSetMode(t.Context(), view, permission.Ask, selected)
	notice, ok := part.(mobileNoticeReply)
	if !ok {
		t.Fatalf("part = %#v, want a notice", part)
	}
	if notice.Kind != mobilePartNotice || notice.Level != mobileLevelWarning || notice.Text != mobileTestModeFailed || notice.Retry {
		t.Fatalf("notice = %#v, want the warning of a mode change that did not go through", notice)
	}

	inspections, watched, requests := fake.mobileTestModeCalls()
	if inspections != 1 {
		t.Errorf("Inspect = %d times, want 1 (no automatic reload)", inspections)
	}
	if want := []string{"generation-mode"}; !slices.Equal(watched, want) {
		t.Errorf("watches = %#v, want one watch for %#v", watched, want)
	}
	if len(requests) != 1 {
		t.Fatalf("set_mode = %d times, want one send without retry: %#v", len(requests), requests)
	}
	for i, request := range requests {
		if request.Action != "set_mode" || request.Mode != permission.Ask {
			t.Errorf("request %d = %#v, want set_mode to Ask", i, request)
		}
	}
	if requests[0].Expected != 5 {
		t.Errorf("Expected = %d, want the displayed revision 5", requests[0].Expected)
	}

	// 6.4: 採った状態は書き換えない。watch が届ける（4.4）。
	view.mu.Lock()
	adopted := view.adopted.state
	view.mu.Unlock()
	if adopted.Mode != permission.Ask || adopted.Revision != 5 {
		t.Errorf("adopted = %#v, want the state before the change", adopted)
	}
}

// K17（13.2）: /permissions に引数を付けると、使い方の通知を返す（6.1）。
func TestMobilePermissionModeK17Usage(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	status, body := mobileTestInputSend(t, fake.server, fake.id, mobileTestInputBody(t, "permissions-k17", "/permissions foo"))
	mobileTestInputNotice(t, status, body, mobileLevelWarning, "使い方: /permissions", false)
	if submits, opens := fake.host.calls(); len(submits) != 0 || len(opens) != 0 {
		t.Errorf("the Host got %d submits and %d opens, want none", len(submits), len(opens))
	}
}

func TestMobilePermissionModeFullAccessBoundToSelection(t *testing.T) {
	for _, change := range []string{"session", "revision", "watch"} {
		t.Run(change, func(t *testing.T) {
			initial := permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 7}
			current := host.View{Generation: "generation-mode", Permissions: initial}
			fake := &mobileTestModeHost{initial: initial}
			switch change {
			case "session":
				current.Generation = "reopened"
			case "revision":
				current.Permissions.Revision++
			case "watch":
				fake.initial.Revision++
			}
			fake.views = []host.View{current}
			view := mobileTestModeView(t, initial)
			view.permissions = fake
			_, first := mobileTestPickerTake(t, view, mobilePermissionPicker(t.Context(), view))
			// The confirmation must retain the original revision even when
			// the phone has received a newer state in the meantime.
			view.mu.Lock()
			view.adopted.state.Revision++
			view.mu.Unlock()
			_, confirm := mobileTestPickerTake(t, view, mobilePick(t.Context(), view, first, 2, false))
			if confirm.revision != 7 || confirm.generation != "generation-mode" {
				t.Fatal("confirmation switched its target")
			}
			mobileTestApprovalNoticed(t, mobilePick(t.Context(), view, confirm, 0, false), mobileLevelWarning, mobileTestModeFailed)
			if _, _, requests := fake.mobileTestModeCalls(); len(requests) != 0 {
				t.Fatalf("stale Full Access sent: %+v", requests)
			}
		})
	}
}
