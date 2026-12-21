//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// mobileTestToolDetailCommand is the Bash of J19 that runs. Its output is the
// second block of the detail.
const mobileTestToolDetailCommand = "printf tool-detail"

// mobileTestToolDetailUserCommand is the Bash of J20 the user starts.
const mobileTestToolDetailUserCommand = "printf tool-detail-user"

// mobileTestToolDetailWire is the body of 5.3 as the phone reads it.
type mobileTestToolDetailWire struct {
	Name   string            `json:"name"`
	Target string            `json:"target"`
	Status string            `json:"status"`
	Reason string            `json:"reason"`
	Blocks []mobileToolBlock `json:"blocks"`
}

// mobileTestToolDetailStage is the real Host of J19 and J20: one model turn
// whose response holds a Bash call that runs and a Bash call that fails, with
// the bridge's stream open on the session. The operator ceiling grants the
// tools, so neither call waits for an approval.
type mobileTestToolDetailStage struct {
	target    mobileTarget
	server    *mobileTestServer
	client    *gateway.Client
	id        string
	opened    host.View
	collected *mobileTestCollected
}

// mobileTestToolDetailStart starts the stage and waits for the first display.
func mobileTestToolDetailStart(t *testing.T) *mobileTestToolDetailStage {
	t.Helper()
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var outputs []any
		if calls.Add(1) == 1 {
			outputs = []any{
				map[string]any{"type": "function_call", "id": "mobile-detail-run", "call_id": "mobile-detail-run", "name": "Bash", "arguments": fmt.Sprintf(`{"command":%q}`, mobileTestToolDetailCommand)},
				map[string]any{"type": "function_call", "id": "mobile-detail-fail", "call_id": "mobile-detail-fail", "name": "Bash", "arguments": `{}`},
			}
		} else {
			outputs = []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "the tool detail ran"}}}}
		}
		event, err := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"id": "mobile-detail-response", "status": "completed", "output": outputs}})
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", event)
	}))
	t.Cleanup(endpoint.Close)
	configuration := codexServeConfiguration(target.workspace, endpoint.URL)
	configuration.Permissions = permission.Config{Tools: []string{"read", "grep", "glob", "Bash"}, FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted}
	mobileTestRuntimeConfig(t, target, configuration)
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	server := mobileTestServe(t, home)
	id := mobileSessionID(target.state, target.name)
	mobileTestOpenOK(t, server, id)
	client := gateway.NewClient(target.socket)
	t.Cleanup(func() { client.Close() })
	opened := inspectInteractive(t, client, session.ID(target.name), func(view host.View) bool { return view.Running })
	mobileTestInputWaitGeneration(t, server.bridge, id, opened.Generation)
	reader, closeStream := mobileTestStreamConnect(t, server.server, id, "")
	t.Cleanup(closeStream)
	collected := mobileTestCollect(reader)
	collected.wait(t, "the first display", func(events []mobileEvent) bool {
		display := mobileTestDisplayApply(t, events)
		status, ok := display.part(mobileStatusID)
		return ok && mobileTestWireData(t, status.Data).Connected
	})
	return &mobileTestToolDetailStage{target: target, server: server, client: client, id: id, opened: opened, collected: collected}
}

// mobileTestToolDetailTurn submits the input of J19 and waits for the turn's
// last response and for both calls to settle, so the detail reads a completed
// and a failed call (5.2).
func (s *mobileTestToolDetailStage) turn(t *testing.T) []mobileEvent {
	t.Helper()
	submitInteractive(t, s.client, s.opened, "mobile-detail-input", "Tool detail input")
	s.collected.wait(t, "the end of the turn", func(events []mobileEvent) bool {
		for _, part := range mobileTestAdds(t, events, mobileKindMessage, "agent") {
			if strings.Contains(part.Text, "the tool detail ran") {
				return true
			}
		}
		return false
	})
	// The display's snapshot lags the history: wait until both calls settled.
	return s.collected.wait(t, "the settled calls", func(events []mobileEvent) bool {
		for _, part := range mobileTestToolDetailParts(t, events) {
			if len(part.Calls) != 2 {
				continue
			}
			if part.Calls[0].Status == string(operation.StatusCompleted) && part.Calls[1].Status == string(operation.StatusFailed) {
				return true
			}
		}
		return false
	})
}

// run submits the user-started Bash of J20 and waits until the display shows
// it completed.
func (s *mobileTestToolDetailStage) run(t *testing.T) []mobileEvent {
	t.Helper()
	spec, err := operation.NewShellSpec(operation.ShellInput{Shell: "/bin/sh", Directory: s.target.workspace, Command: mobileTestToolDetailUserCommand}, s.target.workspace, 256)
	if err != nil {
		t.Fatalf("the user operation spec: %v", err)
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("the user operation spec: %v", err)
	}
	payload, err := json.Marshal(inbox.ControlMessage{Mode: inbox.DispatchOperation, Parameters: inbox.OperationIntent{OperationID: "mobile-detail-user-operation", ToolName: "Bash", Spec: encoded}})
	if err != nil {
		t.Fatalf("the user operation input: %v", err)
	}
	input := inbox.Input{ID: "mobile-detail-user-input", Kind: inbox.InputControl, Payload: payload}
	if _, err = s.client.Submit(t.Context(), session.ID(s.target.name), s.opened.Generation, input); err != nil {
		t.Fatalf("the user operation did not go through: %v", err)
	}
	return s.collected.wait(t, "the user operation", func(events []mobileEvent) bool {
		for _, part := range mobileTestToolDetailParts(t, events) {
			if len(part.Calls) == 1 && part.Calls[0].Target == "" && part.Calls[0].Status == string(operation.StatusCompleted) {
				return true
			}
		}
		return false
	})
}

// mobileTestToolDetailParts returns the tools parts of the display, in order,
// the list the app reads an ID from.
func mobileTestToolDetailParts(t *testing.T, events []mobileEvent) []mobileToolsData {
	t.Helper()
	var parts []mobileToolsData
	for _, part := range mobileTestDisplayApply(t, events).parts {
		if part.Kind != mobileKindTools {
			continue
		}
		var data mobileToolsData
		if err := json.Unmarshal(part.Data, &data); err != nil {
			t.Fatalf("part %q: %v", part.ID, err)
		}
		parts = append(parts, data)
	}
	return parts
}

// mobileTestToolDetailPart returns the one tools part of the display that holds
// want calls.
func mobileTestToolDetailPart(t *testing.T, events []mobileEvent, want int) mobileToolsData {
	t.Helper()
	var found []mobileToolsData
	for _, part := range mobileTestToolDetailParts(t, events) {
		if len(part.Calls) == want {
			found = append(found, part)
		}
	}
	if len(found) != 1 {
		t.Fatalf("the display holds %d tools parts with %d calls, want 1: %+v", len(found), want, found)
	}
	return found[0]
}

// mobileTestToolDetailGet asks GET /sessions/{id}/tools/{part}/{n}.
func mobileTestToolDetailGet(t *testing.T, server *httptest.Server, id, part, n string) (int, []byte) {
	t.Helper()
	response, err := http.Get(server.URL + "/sessions/" + id + "/tools/" + part + "/" + n)
	if err != nil {
		t.Fatalf("GET the tool detail of %q: %v", part, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read the tool detail of %q: %v", part, err)
	}
	return response.StatusCode, body
}

// mobileTestToolDetailRead reads the 5.3 body of a 200.
func mobileTestToolDetailRead(t *testing.T, body []byte) mobileTestToolDetailWire {
	t.Helper()
	var reply mobileTestToolDetailWire
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	return reply
}

// mobileTestToolDetailKeys returns the member names of one 5.3 body, so an
// omitted member can be told from an empty one.
func mobileTestToolDetailKeys(t *testing.T, body []byte) map[string]jsontext.Value {
	t.Helper()
	var members map[string]jsontext.Value
	if err := json.Unmarshal(body, &members); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	return members
}

// mobileTestToolDetailFailed requires one failure of 5.6.
func mobileTestToolDetailFailed(t *testing.T, status int, body []byte, wantStatus int, code, message string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d, want %d (body %s)", status, wantStatus, body)
	}
	reply := mobileTestErrorBody(t, body)
	if reply["error"] != code || reply["message"] != message {
		t.Errorf("body = %#v, want error %q and message %q", reply, code, message)
	}
}

// J17（8.1）・J20（8.1）: 本物の Host で、応答の2つの呼び出しの詳細が 5.3 の形で
// 返る。理由は失敗のときだけにある。範囲の外の n は 404、形の合わない部品と n は
// 400。
func TestMobileToolDetailResponse(t *testing.T) {
	stage := mobileTestToolDetailStart(t)
	events := stage.turn(t)
	part := mobileTestToolDetailPart(t, events, 2)

	// 走った呼び出し: 名前、対象、状態、ブロックがそろう。理由は無い。
	status, body := mobileTestToolDetailGet(t, stage.server.server, stage.id, part.ID, "0")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d (body %s)", status, http.StatusOK, body)
	}
	reply := mobileTestToolDetailRead(t, body)
	if want := "Bash"; reply.Name != want {
		t.Errorf("name = %q, want %q", reply.Name, want)
	}
	if want := mobileTestToolDetailCommand; reply.Target != want {
		t.Errorf("target = %q, want %q", reply.Target, want)
	}
	if want := string(operation.StatusCompleted); reply.Status != want {
		t.Errorf("status = %q, want %q", reply.Status, want)
	}
	if _, ok := mobileTestToolDetailKeys(t, body)["reason"]; ok {
		t.Errorf("the completed call has a reason, want none (5.3): %s", body)
	}
	if len(reply.Blocks) != 2 {
		t.Fatalf("blocks = %+v, want the command and its output", reply.Blocks)
	}
	if got, want := reply.Blocks[0].Title, "コマンド"; got != want {
		t.Errorf("blocks[0].title = %q, want %q", got, want)
	}
	if got, want := reply.Blocks[0].Text, mobileTestToolDetailCommand; got != want {
		t.Errorf("blocks[0].text = %q, want %q", got, want)
	}
	if got, want := reply.Blocks[0].Kind, mobileToolBlockText; got != want {
		t.Errorf("blocks[0].kind = %q, want %q", got, want)
	}
	if got, want := reply.Blocks[1].Title, "出力"; got != want {
		t.Errorf("blocks[1].title = %q, want %q", got, want)
	}
	if got := reply.Blocks[1].Text; !strings.Contains(got, "tool-detail") {
		t.Errorf("blocks[1].text = %q, want the command's output", got)
	}

	// 壊れた呼び出し: 状態は failed で、理由がある。対象は無い。
	status, body = mobileTestToolDetailGet(t, stage.server.server, stage.id, part.ID, "1")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d (body %s)", status, http.StatusOK, body)
	}
	reply = mobileTestToolDetailRead(t, body)
	if want := "Bash"; reply.Name != want {
		t.Errorf("name = %q, want %q", reply.Name, want)
	}
	if reply.Target != "" {
		t.Errorf("target = %q, want none for empty arguments", reply.Target)
	}
	if want := string(operation.StatusFailed); reply.Status != want {
		t.Errorf("status = %q, want %q", reply.Status, want)
	}
	if reply.Reason == "" || !strings.Contains(reply.Reason, "command") {
		t.Errorf("reason = %q, want the argument error", reply.Reason)
	}
	if len(reply.Blocks) != 1 || reply.Blocks[0].Title != "結果" || !strings.Contains(reply.Blocks[0].Text, "command") {
		t.Errorf("blocks = %+v, want one result block with the error", reply.Blocks)
	}

	// 範囲の外の n は 404 tool_not_found（J17）。
	status, body = mobileTestToolDetailGet(t, stage.server.server, stage.id, part.ID, "2")
	mobileTestToolDetailFailed(t, status, body, http.StatusNotFound, "tool_not_found", "このツール実行は見つかりません")
	// 部品の点の後ろの順は確かめない（5.2 の1）。違う順でも、同じ通し番号の
	// 呼び出しは同じように返る。
	_, sequence, order, ok := mobileHistoryKey(part.ID)
	if !ok {
		t.Fatalf("the display's part %q is not a history part", part.ID)
	}
	other := fmt.Sprintf("t%d.%d", sequence, order+1)
	status, body = mobileTestToolDetailGet(t, stage.server.server, stage.id, other, "0")
	if status != http.StatusOK {
		t.Fatalf("status = %d with another order, want %d (body %s)", status, http.StatusOK, body)
	}
	if want := "Bash"; mobileTestToolDetailRead(t, body).Name != want {
		t.Errorf("name with another order = %q, want %q", mobileTestToolDetailRead(t, body).Name, want)
	}

	// 形の合わない部品と n は 400 invalid_part（J17）。
	for _, probe := range []struct{ what, part, n string }{
		{"a message part", "m1.0", "0"},
		{"a part without an order", "t1", "0"},
		{"a part without a sequence", "t.0", "0"},
		{"a part of an unknown kind", "x1.0", "0"},
		{"a part with too many members", "t1.0.0", "0"},
		{"an empty part", "", "0"},
		{"a signed call number", part.ID, "-1"},
		{"a call number that is not a number", part.ID, "x"},
		{"a missing call number", part.ID, ""},
	} {
		t.Run(probe.what, func(t *testing.T) {
			status, body := mobileTestToolDetailGet(t, stage.server.server, stage.id, probe.part, probe.n)
			mobileTestToolDetailFailed(t, status, body, http.StatusBadRequest, "invalid_part", "部品の指定が正しくありません")
		})
	}
	// 10進の数字で、大きすぎて数にできない n は範囲の外（5.2）。
	for _, n := range []string{"2147483648", "99999999999999999999"} {
		t.Run("a call number too large: "+n, func(t *testing.T) {
			status, body := mobileTestToolDetailGet(t, stage.server.server, stage.id, part.ID, n)
			mobileTestToolDetailFailed(t, status, body, http.StatusNotFound, "tool_not_found", "このツール実行は見つかりません")
		})
	}

	mobileTestStopHosts(t, stage.target)
	mobileTestNoHosts(t, stage.target)
}

// J19（8.1）: 利用者が始めた操作の詳細も返る。n は 0 だけを受け付け、部品の ID は
// 一覧に出たものを使う。
func TestMobileToolDetailUserOperation(t *testing.T) {
	stage := mobileTestToolDetailStart(t)
	events := stage.run(t)
	part := mobileTestToolDetailPart(t, events, 1)

	status, body := mobileTestToolDetailGet(t, stage.server.server, stage.id, part.ID, "0")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d (body %s)", status, http.StatusOK, body)
	}
	reply := mobileTestToolDetailRead(t, body)
	if want := "Bash"; reply.Name != want {
		t.Errorf("name = %q, want %q", reply.Name, want)
	}
	if reply.Target != "" {
		t.Errorf("target = %q, want none for a user-started operation", reply.Target)
	}
	if _, ok := mobileTestToolDetailKeys(t, body)["target"]; ok {
		t.Errorf("the user-started operation has a target, want none (5.3): %s", body)
	}
	if want := string(operation.StatusCompleted); reply.Status != want {
		t.Errorf("status = %q, want %q", reply.Status, want)
	}
	if _, ok := mobileTestToolDetailKeys(t, body)["reason"]; ok {
		t.Errorf("the completed operation has a reason, want none (5.3): %s", body)
	}
	if len(reply.Blocks) == 0 || reply.Blocks[0].Title != "出力" || !strings.Contains(reply.Blocks[0].Text, "tool-detail-user") {
		t.Errorf("blocks = %+v, want the operation's output", reply.Blocks)
	}

	// 利用者の操作の部品は n が 0 のときだけ（J20）。
	status, body = mobileTestToolDetailGet(t, stage.server.server, stage.id, part.ID, "1")
	mobileTestToolDetailFailed(t, status, body, http.StatusNotFound, "tool_not_found", "このツール実行は見つかりません")

	mobileTestStopHosts(t, stage.target)
	mobileTestNoHosts(t, stage.target)
}

// J20（8.1）: ビューのないセッションは 409 not_open、POST は 405。詳細は output
// にだけ出て、本文には出ない。405 の本文は既存の経路と同じく、コードと文言だけ。
func TestMobileToolDetailNotOpen(t *testing.T) {
	var output bytes.Buffer
	bridge := newMobileBridge(t.TempDir(), &output)
	t.Cleanup(bridge.close)
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	const id = "r-0123456789abcdef.default"

	status, body := mobileTestToolDetailGet(t, server, id, "t1.0", "0")
	mobileTestToolDetailFailed(t, status, body, http.StatusConflict, "not_open", "先にセッションを開いてください")
	if strings.Contains(string(body), "t1.0") {
		t.Errorf("body %s holds the part, want it on the output only", body)
	}

	request, err := http.NewRequest(http.MethodPost, server.URL+"/sessions/"+id+"/tools/t1.0/0", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("POST the tool detail: %v", err)
	}
	posted, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatalf("read the POST answer: %v", err)
	}
	mobileTestToolDetailFailed(t, response.StatusCode, posted, http.StatusMethodNotAllowed, "method_not_allowed", "この経路では GET だけを使えます")

	if strings.Contains(string(posted), "t1.0") || strings.Contains(string(posted), "tools") {
		t.Errorf("POST body %s holds the route, want the 4.3 body of code and wording only", posted)
	}
	if !strings.Contains(output.String(), "GET /sessions/"+id+"/tools/t1.0/0") {
		t.Errorf("output %q does not name the GET, want the detail there", output.String())
	}
}

// J21（8.1）: 認証が要る。トークンなしは 401、ペアリングしたトークンなら経路の
// 答えまで届く（段階6）。
func TestMobileToolDetailAuth(t *testing.T) {
	home := t.TempDir()
	token, _ := mobileTestDevice(t, home)
	handler := newMobileHandler(home, io.Discard)
	guard, ok := handler.(mobileGuard)
	if !ok {
		t.Fatalf("newMobileHandler returned %T, want mobileGuard", handler)
	}
	t.Cleanup(guard.bridge.close)
	const id = "r-0123456789abcdef.default"
	path := "/sessions/" + id + "/tools/t1.0/0"

	recorder := mobileTestGuardRequest(t, handler, http.MethodGet, path, "")
	mobileTestToolDetailFailed(t, recorder.Code, recorder.Body.Bytes(), http.StatusUnauthorized, "unauthorized", "この端末はペアリングされていないか、PC で無効にされています。PC で unreal-agent mobile pair を実行して、ペアリングし直してください")

	recorder = mobileTestGuardRequest(t, handler, http.MethodGet, path, token)
	mobileTestToolDetailFailed(t, recorder.Code, recorder.Body.Bytes(), http.StatusConflict, "not_open", "先にセッションを開いてください")
}

// 5.3: 呼び出しの名前は、TUI の clipBytes と同じく、書記素の境目で128バイト
// までに切る。結合文字が境目をまたぐとき、文字の境目では切らない。
func TestMobileToolDetailNameGraphemes(t *testing.T) {
	name := strings.Repeat("a", mobileToolDetailNameBytes-1) + "e\u0301" + strings.Repeat("b", 8)
	if got, want := mobileToolDetailCallName(name), strings.Repeat("a", mobileToolDetailNameBytes-1); got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
}
