//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// mobileTestInputPart は 4.5 の部品をテストが読む形にしたもの。
type mobileTestInputPart struct {
	Kind  string `json:"kind"`
	Level string `json:"level"`
	Text  string `json:"text"`
	Title string `json:"title"`
	Retry bool   `json:"retry"`
}

// mobileTestInputSubmit は差し替えた Host の Submit 1回。
type mobileTestInputSubmit struct {
	id         session.ID
	generation string
	input      inbox.Input
}

// mobileTestInputHost はブリッジが送ったものを記録し、呼び出しを失敗させられる。
// Host を使わないテストの mobileHost（14.2）。
type mobileTestInputHost struct {
	mu      sync.Mutex
	submits []mobileTestInputSubmit
	opens   []host.Mode
	fail    func(call int, input inbox.Input) error
}

func (h *mobileTestInputHost) Submit(ctx context.Context, id session.ID, generation string, input inbox.Input) (host.Receipt, error) {
	h.mu.Lock()
	h.submits = append(h.submits, mobileTestInputSubmit{id: id, generation: generation, input: input})
	call, fail := len(h.submits), h.fail
	h.mu.Unlock()
	if fail != nil {
		if err := fail(call, input); err != nil {
			return host.Receipt{}, err
		}
	}
	return host.Receipt{}, nil
}

func (h *mobileTestInputHost) Open(ctx context.Context, mode host.Mode, id session.ID) (host.View, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opens = append(h.opens, mode)
	return host.View{}, nil
}

func (h *mobileTestInputHost) Extension(ctx context.Context, value jsontext.Value) (jsontext.Value, error) {
	return nil, errors.New("mobileTestInputHost: Extension is not used")
}

func (h *mobileTestInputHost) calls() ([]mobileTestInputSubmit, []host.Mode) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]mobileTestInputSubmit(nil), h.submits...), append([]host.Mode(nil), h.opens...)
}

// mobileTestInputFake は開いた表示1つだけを持つ、Host のないブリッジ。
type mobileTestInputFake struct {
	host   *mobileTestInputHost
	bridge *mobileBridge
	server *httptest.Server
	view   *mobileView
	id     string
}

// mobileTestInputFakeSetup は Host がいらないコマンドのテストのブリッジを組む（14.1、14.2）。
func mobileTestInputFakeSetup(t *testing.T) *mobileTestInputFake {
	t.Helper()
	id := mobileSessionID("r-0123456789abcdef", "default")
	recorder := &mobileTestInputHost{}
	view := mobileNewView(t.Context(), id, session.ID("default"), nil, time.Hour)
	view.host = recorder
	view.take = func() tui.Snapshot {
		return tui.Snapshot{ID: view.name, Generation: "fake-generation"}
	}
	bridge := newMobileBridge(mobileTestShortHome(t), io.Discard)
	bridge.views[id] = view
	t.Cleanup(bridge.close)
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	return &mobileTestInputFake{host: recorder, bridge: bridge, server: server, view: view, id: id}
}

// mobileTestInputBody は 4.1 の本文を JSON にする。
func mobileTestInputBody(t *testing.T, id, text string) string {
	t.Helper()
	encoded, err := json.Marshal(mobileInputRequest{ID: id, Text: text})
	if err != nil {
		t.Fatalf("encoding the input %q: %v", text, err)
	}
	return string(encoded)
}

// mobileTestInputCall はブリッジの経路へリクエストを1つ送る。
func mobileTestInputCall(t *testing.T, server *httptest.Server, method, action, id, body string) (int, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, server.URL+"/sessions/"+id+"/"+action, strings.NewReader(body))
	if err != nil {
		t.Fatalf("%s /sessions/%s/%s: %v", method, id, action, err)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s /sessions/%s/%s: %v", method, id, action, err)
	}
	defer response.Body.Close()
	encoded, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s /sessions/%s/%s: %v", method, id, action, err)
	}
	return response.StatusCode, encoded
}

// mobileTestInputSend は POST /sessions/{id}/input を1つ送る。
func mobileTestInputSend(t *testing.T, server *httptest.Server, id, body string) (int, []byte) {
	t.Helper()
	return mobileTestInputCall(t, server, http.MethodPost, "input", id, body)
}

// mobileTestInputPartOf は 4.5 の 200 を確かめて部品を読む。
func mobileTestInputPartOf(t *testing.T, status int, body []byte) mobileTestInputPart {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("input = %d %s, want 200", status, body)
	}
	var part mobileTestInputPart
	if err := json.Unmarshal(body, &part); err != nil {
		t.Fatalf("input body %q: %v", body, err)
	}
	return part
}

// mobileTestInputSent は 4.5 の sent を確かめる。
func mobileTestInputSent(t *testing.T, status int, body []byte) {
	t.Helper()
	if part := mobileTestInputPartOf(t, status, body); part.Kind != mobilePartSent {
		t.Errorf("part = %+v, want kind %q", part, mobilePartSent)
	}
}

// mobileTestInputNotice は 4.5 の notice を確かめる。
func mobileTestInputNotice(t *testing.T, status int, body []byte, level, text string, retry bool) mobileTestInputPart {
	t.Helper()
	part := mobileTestInputPartOf(t, status, body)
	if part.Kind != mobilePartNotice || part.Level != level || part.Text != text || part.Retry != retry {
		t.Errorf("part = %+v, want notice %s %q retry=%v", part, level, text, retry)
	}
	return part
}

// mobileTestInputFailure は 4.3 のエラー本文を確かめる。
func mobileTestInputFailure(t *testing.T, status int, body []byte, wantStatus int, code string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("input = %d %s, want %d %s", status, body, wantStatus, code)
	}
	var reply mobileErrorReply
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("input body %q: %v", body, err)
	}
	if reply.Error != code {
		t.Errorf("input failure = %q (%s), want %q", reply.Error, reply.Message, code)
	}
}

// mobileTestInputItems は表示の正本の入力を返す（14.2）。
func mobileTestInputItems(t *testing.T, view host.View) []inbox.Input {
	t.Helper()
	var inputs []inbox.Input
	for _, item := range view.History.Items {
		if item.Kind != sessionstore.ItemInput {
			continue
		}
		input, ok := item.Data.(inbox.Input)
		if !ok {
			t.Fatalf("input item %d has data %T", item.Sequence, item.Data)
		}
		inputs = append(inputs, input)
	}
	return inputs
}

// mobileTestInputChats は正本の入力からチャットだけを返す。テストの停止の制御も入力の項目になる。
func mobileTestInputChats(t *testing.T, view host.View) []inbox.Input {
	t.Helper()
	var chats []inbox.Input
	for _, input := range mobileTestInputItems(t, view) {
		if input.Kind == inbox.InputExternal {
			chats = append(chats, input)
		}
	}
	return chats
}

// mobileTestInputText は入力のチャットの文を読む。
func mobileTestInputText(t *testing.T, input inbox.Input) string {
	t.Helper()
	var text string
	if err := json.Unmarshal(input.Payload, &text); err != nil {
		t.Fatalf("input %s payload %s: %v", input.ID, input.Payload, err)
	}
	return text
}

// mobileTestInputControl は入力の制御の文を読む。
func mobileTestInputControl(t *testing.T, input inbox.Input) inbox.ControlMessage {
	t.Helper()
	message, err := input.DecodeControlMessage()
	if err != nil {
		t.Fatalf("input %s payload %s: %v", input.ID, input.Payload, err)
	}
	return message
}

// mobileTestInputSetup は PC が作ったセッションと、動いている Host に繋がるブリッジを用意する（13.1）。
func mobileTestInputSetup(t *testing.T) (mobileTarget, *mobileTestServer, string) {
	t.Helper()
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	server := mobileTestServe(t, home)
	id := mobileSessionID(target.state, target.name)
	mobileTestOpenOK(t, server, id)
	// コマンドは表示の世代を使う（5.1）。表示は open の直後に Host へ追いつく。
	mobileTestInputWaitGeneration(t, server.bridge, id, mobileTestInspect(t, target, target.name).Generation)
	return target, server, id
}

// mobileTestInputStopHost は TUI と同じ制御でセッションを止め、止める前の世代を返す。
func mobileTestInputStopHost(t *testing.T, target mobileTarget) string {
	t.Helper()
	client := gateway.NewClient(target.socket)
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	name := session.ID(target.name)
	view, err := client.Inspect(ctx, name, 0, 1)
	if err != nil {
		t.Fatalf("Inspect(%s): %v", name, err)
	}
	if _, err = client.Stop(ctx, name, view.Generation, inbox.StopHard, "test"); err != nil {
		t.Fatalf("stopping %s: %v", name, err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		current, inspectErr := client.Inspect(ctx, name, 0, 1)
		if inspectErr != nil {
			t.Fatalf("Inspect(%s) after the stop: %v", name, inspectErr)
		}
		if !current.Running {
			// Host はセッションを止めた直後に書き手を手放す。/resume が空いているように少し待つ。
			time.Sleep(50 * time.Millisecond)
			return view.Generation
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s did not stop within 30s", name)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// mobileTestInputWaitGeneration は表示が Host に追いつくまで待つ（7.1）。/retry は表示の世代を使う。
func mobileTestInputWaitGeneration(t *testing.T, bridge *mobileBridge, id, generation string) {
	t.Helper()
	view := bridge.view(id)
	if view == nil {
		t.Fatalf("view %s is not open", id)
	}
	deadline := time.Now().Add(30 * time.Second)
	for view.take().Generation != generation {
		if time.Now().After(deadline) {
			t.Fatalf("the display of %s did not reach generation %q", id, generation)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// I1（14.2）: チャットが Host に届き、正本の you の発言が1つになる。
func TestMobileInputI1ChatSent(t *testing.T) {
	target, server, id := mobileTestInputSetup(t)
	status, body := mobileTestInputSend(t, server.server, id, mobileTestInputBody(t, "chat-i1", "テストを流して"))
	mobileTestInputSent(t, status, body)
	inputs := mobileTestInputItems(t, mobileTestInspect(t, target, target.name))
	if len(inputs) != 1 {
		t.Fatalf("canonical inputs = %d, want 1: %+v", len(inputs), inputs)
	}
	if inputs[0].ID != "chat-i1" || inputs[0].Kind != inbox.InputExternal {
		t.Errorf("input = %s %q, want chat-i1 %q", inputs[0].ID, inputs[0].Kind, inbox.InputExternal)
	}
	if text := mobileTestInputText(t, inputs[0]); text != "テストを流して" {
		t.Errorf("input text = %q, want %q", text, "テストを流して")
	}
}

// I2（14.2）: 同じリクエストを2回送っても、you の発言は1つで sent は2つ。
func TestMobileInputI2Duplicate(t *testing.T) {
	target, server, id := mobileTestInputSetup(t)
	body := mobileTestInputBody(t, "chat-i2", "同じ入力を二度")
	for range 2 {
		status, encoded := mobileTestInputSend(t, server.server, id, body)
		mobileTestInputSent(t, status, encoded)
	}
	inputs := mobileTestInputItems(t, mobileTestInspect(t, target, target.name))
	if len(inputs) != 1 {
		t.Fatalf("canonical inputs = %d, want 1: %+v", len(inputs), inputs)
	}
	if inputs[0].ID != "chat-i2" {
		t.Errorf("input ID = %q, want chat-i2", inputs[0].ID)
	}
}

// I3（14.2）: 止まったセッションへのチャットは retry 付きで失敗し、/resume の後の /retry が同じ入力を1つだけ残す。
func TestMobileInputI3StoppedRetry(t *testing.T) {
	target, server, id := mobileTestInputSetup(t)
	mobileTestInputStopHost(t, target)

	body := mobileTestInputBody(t, "chat-i3", "止まった後の入力")
	status, encoded := mobileTestInputSend(t, server.server, id, body)
	part := mobileTestInputPartOf(t, status, encoded)
	if part.Kind != mobilePartNotice || part.Level != mobileLevelError || !part.Retry {
		t.Fatalf("stopped chat = %+v, want an error notice with retry", part)
	}
	if part.Text == "" {
		t.Error("the failure notice has no text")
	}

	status, encoded = mobileTestInputSend(t, server.server, id, mobileTestInputBody(t, "resume-i3", "/resume"))
	mobileTestInputNotice(t, status, encoded, mobileLevelInfo, "セッションを再開しました", false)
	after := mobileTestInspect(t, target, target.name)
	if !after.Running {
		t.Fatalf("session %s is not running after /resume", target.name)
	}
	mobileTestInputWaitGeneration(t, server.bridge, id, after.Generation)

	status, encoded = mobileTestInputSend(t, server.server, id, mobileTestInputBody(t, "retry-i3", "/retry"))
	mobileTestInputSent(t, status, encoded)
	chats := mobileTestInputChats(t, mobileTestInspect(t, target, target.name))
	if len(chats) != 1 {
		t.Fatalf("chat inputs after /retry = %d, want 1: %+v", len(chats), chats)
	}
	if chats[0].ID != "chat-i3" {
		t.Errorf("retried input ID = %q, want chat-i3", chats[0].ID)
	}
	if text := mobileTestInputText(t, chats[0]); text != "止まった後の入力" {
		t.Errorf("retried input text = %q, want %q", text, "止まった後の入力")
	}
}

// I4（14.2）: 送れたか分からない入力がない /retry は info の通知。
func TestMobileInputI4RetryEmpty(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	status, body := mobileTestInputSend(t, fake.server, fake.id, mobileTestInputBody(t, "retry-i4", "/retry"))
	mobileTestInputNotice(t, status, body, mobileLevelInfo, "送り直す入力はありません", false)
	if submits, opens := fake.host.calls(); len(submits) != 0 || len(opens) != 0 {
		t.Errorf("the Host got %d submits and %d opens, want none", len(submits), len(opens))
	}
}

// I7（14.2）: 案内だけのコマンドは Host の履歴を変えずに通知を返す。
func TestMobileInputI7Guidance(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	chars := []string{"/view", "/detach", "/child foo", "/help"}
	wants := map[string]string{
		"/view":      "スマホでは使いません",
		"/detach":    "スマホでは使いません",
		"/child foo": "スマホではまだ使えません。PC の TUI で使ってください",
		"/help":      "コマンドの一覧は、入力欄の左のボタンから開けます",
	}
	for _, line := range chars {
		status, body := mobileTestInputSend(t, fake.server, fake.id, mobileTestInputBody(t, "char-i7", line))
		mobileTestInputNotice(t, status, body, mobileLevelInfo, wants[line], false)
	}

	status, body := mobileTestInputSend(t, fake.server, fake.id, mobileTestInputBody(t, "login-i7", "/login"))
	part := mobileTestInputPartOf(t, status, body)
	if part.Kind != mobilePartSheet || part.Title != "ログイン" {
		t.Errorf("login part = %+v, want the sheet of /login", part)
	}
	want := strings.Join([]string{
		"Codex: Bash で codex login を実行してください。",
		"Claude: 別の Bash で claude を起動し、その中で /login を実行してください。",
		"ログイン後は /model refresh、または /model で接続先を選んでください。",
	}, "\n")
	if part.Text != want {
		t.Errorf("login text = %q, want %q", part.Text, want)
	}

	if submits, opens := fake.host.calls(); len(submits) != 0 || len(opens) != 0 {
		t.Errorf("the Host got %d submits and %d opens, want none", len(submits), len(opens))
	}
}

// I8（14.2）: /stop main は <id>.1 の中断の入力を1つ記録する。同じリクエストを2回送っても1つ。
func TestMobileInputI8StopMain(t *testing.T) {
	target, server, id := mobileTestInputSetup(t)
	body := mobileTestInputBody(t, "stop-i8", "/stop main")
	for range 2 {
		status, encoded := mobileTestInputSend(t, server.server, id, body)
		mobileTestInputNotice(t, status, encoded, mobileLevelInfo, "停止を要求しました", false)
	}
	inputs := mobileTestInputItems(t, mobileTestInspect(t, target, target.name))
	if len(inputs) != 1 {
		t.Fatalf("canonical inputs = %d, want 1: %+v", len(inputs), inputs)
	}
	if inputs[0].ID != "stop-i8.1" || inputs[0].Kind != inbox.InputControl {
		t.Fatalf("input = %s %q, want stop-i8.1 %q", inputs[0].ID, inputs[0].Kind, inbox.InputControl)
	}
	message := mobileTestInputControl(t, inputs[0])
	if message.Mode != inbox.InterruptAgent || message.Reason != "mobile user requested stop" {
		t.Errorf("control = %q %q, want %q with the mobile reason", message.Mode, message.Reason, inbox.InterruptAgent)
	}
}

// I9（14.2）: /stop main+sub は中断、子の取り消しの順に、<id>.1 と <id>.2 で送る。
func TestMobileInputI9StopMainSub(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	status, body := mobileTestInputSend(t, fake.server, fake.id, mobileTestInputBody(t, "stop-i9", "/stop main+sub"))
	mobileTestInputNotice(t, status, body, mobileLevelInfo, "停止を要求しました", false)
	submits, _ := fake.host.calls()
	if len(submits) != 2 {
		t.Fatalf("submits = %d, want 2: %+v", len(submits), submits)
	}
	modes := []inbox.ControlMode{inbox.InterruptAgent, inbox.CancelChildren}
	for i, submit := range submits {
		if submit.id != session.ID("default") {
			t.Errorf("submit %d went to %q, want default", i, submit.id)
		}
		if submit.generation != "fake-generation" {
			t.Errorf("submit %d used generation %q, want the snapshot's", i, submit.generation)
		}
		if want := inbox.ID("stop-i9." + string(rune('1'+i))); submit.input.ID != want {
			t.Errorf("submit %d ID = %q, want %q", i, submit.input.ID, want)
		}
		if submit.input.Kind != inbox.InputControl {
			t.Errorf("submit %d kind = %q, want %q", i, submit.input.Kind, inbox.InputControl)
		}
		if message := mobileTestInputControl(t, submit.input); message.Mode != modes[i] {
			t.Errorf("submit %d mode = %q, want %q", i, message.Mode, modes[i])
		}
	}

	t.Run("failure stops the pair", func(t *testing.T) {
		current := mobileTestInputFakeSetup(t)
		current.host.fail = func(call int, input inbox.Input) error {
			if call == 2 {
				return errors.New("the Host is gone")
			}
			return nil
		}
		status, body := mobileTestInputSend(t, current.server, current.id, mobileTestInputBody(t, "stop-i9b", "/stop main+sub"))
		part := mobileTestInputPartOf(t, status, body)
		if part.Kind != mobilePartNotice || part.Level != mobileLevelError || !part.Retry || !strings.Contains(part.Text, "子の停止だけ") {
			t.Fatalf("failed pair = %+v, want an error notice with retry of children only", part)
		}
		submits, _ := current.host.calls()
		if len(submits) != 2 {
			t.Fatalf("submits = %d, want 2 (the pair stops at the failure): %+v", len(submits), submits)
		}
		status, body = mobileTestInputSend(t, current.server, current.id, mobileTestInputBody(t, "retry-i9b", "/retry"))
		mobileTestInputNotice(t, status, body, mobileLevelInfo, "停止を要求しました", false)
		submits, _ = current.host.calls()
		if len(submits) != 3 || submits[2].input.ID != "stop-i9b.2" || mobileTestInputControl(t, submits[2].input).Mode != inbox.CancelChildren {
			t.Fatalf("completed step repeated or child stop missing: %+v", submits)
		}
	})
}

// I11（14.2）: /stop と /model の引数が合わないときは使い方の通知。
func TestMobileInputI11Usage(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	cases := []struct {
		line, usage string
	}{
		{"/stop foo", "使い方: /stop [sub | main | main+sub | session]"},
		{"/model bar", "使い方: /model [refresh]"},
		{"/model refresh extra", "使い方: /model [refresh]"},
	}
	for _, test := range cases {
		status, body := mobileTestInputSend(t, fake.server, fake.id, mobileTestInputBody(t, "usage-i11", test.line))
		mobileTestInputNotice(t, status, body, mobileLevelWarning, test.usage, false)
	}
	if submits, opens := fake.host.calls(); len(submits) != 0 || len(opens) != 0 {
		t.Errorf("the Host got %d submits and %d opens, want none", len(submits), len(opens))
	}
}

// I11（14.2）: /export と /copy の引数が合わないときの使い方の通知は B4 待ち。
func TestMobileInputI11ExportCopyUsage(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	cases := []struct {
		line, usage string
	}{
		{"/export foo", "使い方: /export [last | all | pick]"},
		{"/copy foo", "使い方: /copy [all | last]"},
	}
	for _, test := range cases {
		status, body := mobileTestInputSend(t, fake.server, fake.id, mobileTestInputBody(t, "usage-i11", test.line))
		mobileTestInputNotice(t, status, body, mobileLevelWarning, test.usage, false)
	}
}

// I12（14.2）: 動いているセッションの /resume はエラー、止まったセッションの /resume は世代を変える。
func TestMobileInputI12Resume(t *testing.T) {
	target, server, id := mobileTestInputSetup(t)
	status, body := mobileTestInputSend(t, server.server, id, mobileTestInputBody(t, "resume-i12", "/resume"))
	part := mobileTestInputPartOf(t, status, body)
	if part.Kind != mobilePartNotice || part.Level != mobileLevelError || part.Retry {
		t.Fatalf("resume of a running session = %+v, want an error notice", part)
	}
	if part.Text == "" {
		t.Error("the failure notice has no text")
	}
	before := mobileTestInspect(t, target, target.name)
	mobileTestInputStopHost(t, target)
	status, body = mobileTestInputSend(t, server.server, id, mobileTestInputBody(t, "resume-i12b", "/resume"))
	mobileTestInputNotice(t, status, body, mobileLevelInfo, "セッションを再開しました", false)
	after := mobileTestInspect(t, target, target.name)
	if !after.Running {
		t.Fatalf("session %s is not running after /resume", target.name)
	}
	if after.Generation == before.Generation {
		t.Errorf("the generation did not change after /resume: %q", after.Generation)
	}
}

// I18（14.2）: /analyze は通知を返し、Host の履歴を変えない。
func TestMobileInputI18Analyze(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	status, body := mobileTestInputSend(t, fake.server, fake.id, mobileTestInputBody(t, "analyze-i18", "/analyze"))
	mobileTestInputNotice(t, status, body, mobileLevelInfo, "スマホではまだ使えません。PC の TUI で使ってください", false)
	if submits, opens := fake.host.calls(); len(submits) != 0 || len(opens) != 0 {
		t.Errorf("the Host got %d submits and %d opens, want none", len(submits), len(opens))
	}
}

// I25（14.2）: 開いていないセッションへの input は 409 not_open。
func TestMobileInputI25NotOpenInput(t *testing.T) {
	bridge := newMobileBridge(mobileTestShortHome(t), io.Discard)
	t.Cleanup(bridge.close)
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	id := mobileSessionID("r-0123456789abcdef", "default")
	status, body := mobileTestInputSend(t, server, id, mobileTestInputBody(t, "chat-i25", "開いていない"))
	mobileTestInputFailure(t, status, body, http.StatusConflict, "not_open")
}

// I25（14.2）: 開いていないセッションへの pick と export は 409 not_open。B3/B4 待ち。
func TestMobileInputI25NotOpenPickExport(t *testing.T) {
	bridge := newMobileBridge(mobileTestShortHome(t), io.Discard)
	t.Cleanup(bridge.close)
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	id := mobileSessionID("r-0123456789abcdef", "default")
	t.Run("pick", func(t *testing.T) {
		status, body := mobileTestInputCall(t, server, http.MethodPost, "pick", id, `{"picker":"p","choice":0,"back":false}`)
		mobileTestInputFailure(t, status, body, http.StatusConflict, "not_open")
	})
	t.Run("export", func(t *testing.T) {
		status, body := mobileTestInputCall(t, server, http.MethodGet, "export", id, "")
		mobileTestInputFailure(t, status, body, http.StatusConflict, "not_open")
	})
}

// I26（14.2）: 読めない本文、空の id、空白だけの text、型違いは 400 invalid_input。ほかのメソッドは 405。
func TestMobileInputI26Invalid(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	cases := []struct {
		name, body string
	}{
		{"unreadable", `not json`},
		{"empty body", ``},
		{"empty id", `{"id":"","text":"こんにちは"}`},
		{"blank text", `{"id":"chat-i26","text":" \n\t"}`},
		{"missing text", `{"id":"chat-i26"}`},
		{"wrong type", `{"id":7,"text":"こんにちは"}`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			status, body := mobileTestInputSend(t, fake.server, fake.id, test.body)
			mobileTestInputFailure(t, status, body, http.StatusBadRequest, "invalid_input")
		})
	}
	t.Run("POST only", func(t *testing.T) {
		status, body := mobileTestInputCall(t, fake.server, http.MethodGet, "input", fake.id, "")
		if status != http.StatusMethodNotAllowed {
			t.Fatalf("GET input = %d %s, want 405", status, body)
		}
		var reply mobileErrorReply
		if err := json.Unmarshal(body, &reply); err != nil {
			t.Fatalf("GET input body %q: %v", body, err)
		}
		if reply.Error != "method_not_allowed" || reply.Message != "この経路では POST だけを使えます" {
			t.Errorf("GET input = %q %q, want method_not_allowed", reply.Error, reply.Message)
		}
	})
	if submits, opens := fake.host.calls(); len(submits) != 0 || len(opens) != 0 {
		t.Errorf("the Host got %d submits and %d opens, want none", len(submits), len(opens))
	}
}

// Exercise the real auth guard. The request body and URL never select a device.
func mobilePairedPost(t *testing.T, f *mobileTestInputFake, token, action, body string) (int, []byte) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/sessions/"+f.id+"/"+action, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	guard := mobileGuard{auth: mobileAuthFor(f.bridge.home), bridge: f.bridge, output: io.Discard}
	guard.ServeHTTP(response, r)
	return response.Code, response.Body.Bytes()
}

func TestMobileInputPairedRetriesAreIndependent(t *testing.T) {
	f := mobileTestInputFakeSetup(t)
	a, _ := mobileTestDevice(t, f.bridge.home, "A")
	b, _ := mobileTestDevice(t, f.bridge.home, "B")
	generation := "before"
	f.view.take = func() tui.Snapshot { return tui.Snapshot{ID: f.view.name, Generation: generation} }
	f.host.fail = func(n int, input inbox.Input) error {
		if n <= 2 {
			return errors.New("disconnected")
		}
		return nil
	}
	send := func(token, id, text string) mobileTestInputPart {
		status, body := mobilePairedPost(t, f, token, "input", mobileTestInputBody(t, id, text))
		return mobileTestInputPartOf(t, status, body)
	}
	if !send(a, "A", "original").Retry || !send(b, "B", "/stop session").Retry {
		t.Fatal("expected two retryable inputs")
	}
	generation = "after"
	if p := send(a, "retry-a", "/retry"); p.Kind != mobilePartSent {
		t.Fatal(p)
	}
	if p := send(b, "retry-b", "/retry"); p.Level != mobileLevelWarning || p.Retry {
		t.Fatal(p)
	}
	if p := send(a, "retry-a-2", "/retry"); p.Level != mobileLevelInfo || p.Retry {
		t.Fatal(p)
	}
	calls, _ := f.host.calls()
	if len(calls) != 3 || calls[2].generation != "after" || calls[2].input.ID != "A" || calls[2].input.Kind != inbox.InputExternal || mobileTestInputText(t, calls[2].input) != "original" {
		t.Fatalf("unexpected replay: %+v", calls)
	}
}

func TestMobileInputPairedPickerAndStopGeneration(t *testing.T) {
	f := mobileTestInputFakeSetup(t)
	a, _ := mobileTestDevice(t, f.bridge.home, "A")
	b, _ := mobileTestDevice(t, f.bridge.home, "B")
	generation := "before"
	f.view.take = func() tui.Snapshot { return tui.Snapshot{ID: f.view.name, Generation: generation} }
	open := func(token string) string {
		status, body := mobilePairedPost(t, f, token, "input", mobileTestInputBody(t, "picker", "/stop"))
		var p mobilePickerReply
		if status != 200 || json.Unmarshal(body, &p) != nil || p.Picker == "" {
			t.Fatalf("picker: %d %s", status, body)
		}
		return p.Picker
	}
	choose := func(token, id string, want int) {
		status, body := mobilePairedPost(t, f, token, "pick", `{"picker":"`+id+`","choice":1}`)
		if status != want || want == 409 && !strings.Contains(string(body), "picker_changed") {
			t.Fatalf("status %d %s, want %d", status, body, want)
		}
	}
	first, second := open(a), open(b)
	choose(b, first, 409)
	choose(a, first, 200)
	choose(b, second, 200)
	stale := open(a)
	generation = "after"
	choose(a, stale, 409)
	if calls, _ := f.host.calls(); len(calls) != 2 || calls[0].generation != "before" || calls[1].generation != "before" {
		t.Fatal(calls)
	}
}

func TestMobileInputUnsupportedTUICommandsAreNotChat(t *testing.T) {
	f := mobileTestInputFakeSetup(t)
	for _, line := range []string{"/usage", " /display", "\t/display name model short", "/analyze", "/child-send text"} {
		status, body := mobileTestInputSend(t, f.server, f.id, mobileTestInputBody(t, "command", line))
		mobileTestInputNotice(t, status, body, mobileLevelInfo, "スマホではまだ使えません。PC の TUI で使ってください", false)
	}
	if inputs, opens := f.host.calls(); len(inputs)+len(opens) != 0 {
		t.Fatal("unsupported command reached Host")
	}
}

// A second retry cannot claim the same message while the first submission
// is blocked. Completing it must not discard a newer uncertain input.
func TestMobileInputRetryInFlight(t *testing.T) {
	f := mobileTestInputFakeSetup(t)
	ctx := t.Context()
	entered, release := make(chan struct{}), make(chan struct{})
	f.host.fail = func(n int, in inbox.Input) error {
		if n == 2 {
			close(entered)
			<-release
			return nil
		}
		if n == 1 || n == 3 {
			return errors.New("disconnected")
		}
		return nil
	}
	mobileInputPart(ctx, f.view, "first", "original")
	done := make(chan any, 1)
	go func() { done <- mobileInputPart(ctx, f.view, "retry-first", "/retry") }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not reach Host")
	}
	again := mobileInputPart(ctx, f.view, "repeat", "/retry")
	next := mobileInputPart(ctx, f.view, "second", "replacement")
	close(release)
	if notice, ok := again.(mobileNoticeReply); !ok || notice.Retry {
		t.Fatal(again)
	}
	if notice, ok := next.(mobileNoticeReply); !ok || !notice.Retry {
		t.Fatal(next)
	}
	if _, ok := (<-done).(mobileSentReply); !ok {
		t.Fatal("first retry did not complete")
	}
	if _, ok := mobileInputPart(ctx, f.view, "retry-second", "/retry").(mobileSentReply); !ok {
		t.Fatal("new retry lost")
	}
	calls, _ := f.host.calls()
	if len(calls) != 4 || calls[1].input.ID != "first" || calls[3].input.ID != "second" {
		t.Fatal(calls)
	}
}

func TestMobileInputRetryMultipleFailures(t *testing.T) {
	f := mobileTestInputFakeSetup(t)
	a, _ := mobileTestDevice(t, f.bridge.home, "A")
	b, _ := mobileTestDevice(t, f.bridge.home, "B")
	f.host.fail = func(n int, in inbox.Input) error {
		if n <= 3 {
			return errors.New("disconnected")
		}
		return nil
	}
	send := func(id, text string) []byte {
		status, body := mobilePairedPost(t, f, a, "input", mobileTestInputBody(t, id, text))
		if status != 200 {
			t.Fatal(status, string(body))
		}
		return body
	}
	for _, request := range [][2]string{{"first", "draft one"}, {"second", "draft two"}, {"stop", "/stop session"}, {"second", "draft two"}} {
		if p := mobileTestInputPartOf(t, 200, send(request[0], request[1])); !p.Retry {
			t.Fatal(p)
		}
	}
	var picker mobilePickerReply
	if err := json.Unmarshal(send("retry", "/retry"), &picker); err != nil || len(picker.Options) != 3 || !strings.Contains(picker.Options[1], "draft two") || !strings.Contains(picker.Options[2], "セッションを停止") {
		t.Fatal(err, picker)
	}
	pick := `{"picker":"` + picker.Picker + `","choice":1}`
	if status, _ := mobilePairedPost(t, f, b, "pick", pick); status != 409 {
		t.Fatal(status)
	}
	status, body := mobilePairedPost(t, f, a, "pick", pick)
	if p := mobileTestInputPartOf(t, status, body); p.Kind != mobilePartSent {
		t.Fatal(p)
	}
	if err := json.Unmarshal(send("retry", "/retry"), &picker); err != nil || len(picker.Options) != 2 || !strings.Contains(picker.Options[0], "draft one") {
		t.Fatal(err, picker)
	}
	status, body = mobilePairedPost(t, f, a, "pick", `{"picker":"`+picker.Picker+`","choice":0}`)
	if p := mobileTestInputPartOf(t, status, body); p.Kind != mobilePartSent {
		t.Fatal(p)
	}
	calls, _ := f.host.calls()
	if len(calls) != 5 || calls[3].input.ID != "second" || calls[4].input.ID != "first" {
		t.Fatalf("wrong draft or accidental stop: %+v", calls)
	}
}

func TestMobileInputRetryPartialStop(t *testing.T) {
	f := mobileTestInputFakeSetup(t)
	f.host.fail = func(n int, in inbox.Input) error {
		if n == 1 || n == 3 {
			return errors.New("disconnected")
		}
		return nil
	}
	for _, line := range []string{"/stop main+sub", "/retry", "/stop main+sub", "/retry"} {
		mobileInputPart(t.Context(), f.view, "same", line)
	}
	calls, _ := f.host.calls()
	if len(calls) != 4 || calls[0].input.ID != "same.1" || calls[1].input.ID != "same.1" || calls[2].input.ID != "same.2" || calls[3].input.ID != "same.2" {
		t.Fatal(calls)
	}
	if len(f.view.retryChoices(t.Context())) != 0 {
		t.Fatal("completed stop retained")
	}
}

func TestMobileInputRetryLimitDoesNotEvict(t *testing.T) {
	f := mobileTestInputFakeSetup(t)
	f.host.fail = func(int, inbox.Input) error { return errors.New("disconnected") }
	for i := 0; i <= mobileRetryLimit; i++ {
		id := inbox.ID(string(rune('a' + i)))
		p := mobileInputPart(t.Context(), f.view, id, "draft").(mobileNoticeReply)
		if p.Retry != (i < mobileRetryLimit) {
			t.Fatal(i, p)
		}
	}
	choices := f.view.retryChoices(t.Context())
	if len(choices) != mobileRetryLimit || choices[0].id != "a" {
		t.Fatal("earliest input evicted")
	}
}

func TestMobileInputRevokedDraftsClosedWithoutStream(t *testing.T) {
	f := mobileTestInputFakeSetup(t)
	a, id := mobileTestDevice(t, f.bridge.home, "A")
	b, other := mobileTestDevice(t, f.bridge.home, "B")
	f.host.fail = func(int, inbox.Input) error { return errors.New("disconnected") }
	for _, token := range []string{a, b} {
		for _, line := range []string{"draft", "second", "/stop"} {
			status, _ := mobilePairedPost(t, f, token, "input", mobileTestInputBody(t, line, line))
			if status != 200 {
				t.Fatal(status)
			}
		}
	}
	firstKey := mobileDeviceRef{id, mobileTokenHash(a)}
	secondKey := mobileDeviceRef{other, mobileTokenHash(b)}
	if !f.view.devicePending(firstKey, false) {
		t.Fatal("nothing stored")
	}
	if err := mobileRunRevoke(mobileAuthFor(f.bridge.home), id, io.Discard); err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(5 * time.Second)
	for f.view.devicePending(firstKey, false) {
		if time.Now().After(end) {
			t.Fatal("draft or picker retained after revoke")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !f.view.devicePending(secondKey, false) {
		t.Fatal("cleared another device")
	}
	status, body := mobilePairedPost(t, f, b, "input", mobileTestInputBody(t, "retry", "/retry"))
	var p mobilePickerReply
	if status != 200 || json.Unmarshal(body, &p) != nil || len(p.Options) != 2 {
		t.Fatal(status, string(body))
	}
}
