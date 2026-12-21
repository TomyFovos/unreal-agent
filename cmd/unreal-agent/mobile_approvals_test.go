//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// 5.3 の文言は、ブリッジの言い回しが変わったらここで分かるように書き出す。
const (
	mobileTestApprovalAllowed = "許可しました"
	mobileTestApprovalDenied  = "拒否しました"
	mobileTestApprovalDecided = "この操作は、すでに決まっています"
	mobileTestApprovalFailed  = "承認待ちが更新されました。最新の内容を確認してもう一度選んでください"
	mobileTestApprovalNotSent = "承認を送れませんでした。もう一度押してください"
)

// mobileTestApprovalPath は 5.1 の経路の1区切り。アプリと同じくエスケープする。
func mobileTestApprovalPath(operation string) string {
	return "approvals/" + url.PathEscape(operation)
}

// mobileTestApprovalPost は POST /sessions/{id}/approvals/{operation} を1つ送る。
func mobileTestApprovalPost(t *testing.T, server *httptest.Server, id, operation, body string) (int, []byte) {
	t.Helper()
	return mobileTestInputCall(t, server, http.MethodPost, mobileTestApprovalPath(operation), id, body)
}

// mobileTestApprovalNotice は 5.1 の 200 と、5.3 の notice の level と text を
// 確かめる。retry は付かない。
func mobileTestApprovalNotice(t *testing.T, status int, body []byte, level, text string) {
	t.Helper()
	part := mobileTestInputPartOf(t, status, body)
	if part.Kind != mobilePartNotice || part.Level != level || part.Text != text || part.Retry {
		t.Errorf("approval reply = %+v, want notice %s %q without retry", part, level, text)
	}
}

// mobileTestApprovalFailure は 3章のエラー本文を確かめる。
func mobileTestApprovalFailure(t *testing.T, status int, body []byte, wantStatus int, code string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("approval = %d %s, want %d %s", status, body, wantStatus, code)
	}
	var reply mobileErrorReply
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("approval body %q: %v", body, err)
	}
	if reply.Error != code {
		t.Errorf("approval failure = %q (%s), want %q", reply.Error, reply.Message, code)
	}
}

// mobileTestApprovalNoticed は mobileDecide の返した部品を、5.3 の notice と
// して確かめる。
func mobileTestApprovalNoticed(t *testing.T, part any, level, text string) {
	t.Helper()
	notice, ok := part.(mobileNoticeReply)
	if !ok {
		t.Fatalf("reply = %#v, want a notice", part)
	}
	if notice.Kind != mobilePartNotice || notice.Level != level || notice.Text != text || notice.Retry {
		t.Errorf("reply = %+v, want notice %s %q without retry", notice, level, text)
	}
}

// mobileTestApprovalState は偽の Host が返す権限の状態。
func mobileTestApprovalState(revision uint64, pending ...string) permission.ModeSnapshot {
	state := permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, SelectedMode: permission.Ask, Revision: revision}
	for _, id := range pending {
		state.Pending = append(state.Pending, permission.Pending{ID: id, Tool: "Bash"})
	}
	return state
}

// mobileTestApprovalRead は偽の Host の Inspect 1回分。
func mobileTestApprovalRead(generation string, state permission.ModeSnapshot) host.View {
	return host.View{Generation: generation, Permissions: state}
}

// mobileTestApprovalHost は 5.2 の順を決まったとおりに起こす偽の Host。
// Inspect は reads を順に返し、最後の1つを繰り返す。watch を開くと鍵を取り、
// 先に開いていた watch の鍵は無効になる（4.2）。
type mobileTestApprovalHost struct {
	mu sync.Mutex

	reads     []host.View
	inspected int
	opens     int
	watched   []string
	initial   permission.ModeSnapshot
	results   []error
	requests  []permission.ControlRequest
	lease     int
	next      int
	updates   chan permission.ModeSnapshot
}

// mobileTestApprovalFake は 5.2 を順に起こす偽の Host を作る。
func mobileTestApprovalFake(t *testing.T, reads ...host.View) *mobileTestApprovalHost {
	t.Helper()
	if len(reads) == 0 {
		t.Fatal("the fake Host needs at least one read")
	}
	return &mobileTestApprovalHost{reads: reads, updates: make(chan permission.ModeSnapshot, 8)}
}

// Inspect は次の読みを返す（5.2 の 0 と 4）。
func (h *mobileTestApprovalHost) Inspect(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	index := min(h.inspected, len(h.reads)-1)
	h.inspected++
	return h.reads[index], nil
}

// ObservePermissions はブリッジの開いた watch。initial を最初の応答に
// する（4.2）。
func (h *mobileTestApprovalHost) ObservePermissions(_ context.Context, _ session.ID, generation string) (permission.ControlConnection, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opens++
	h.watched = append(h.watched, generation)
	return h.connectionLocked(), nil
}

// other はブリッジより先に開いた watch（PC の TUI）。ブリッジが自分の watch を
// 開くまで鍵を持つ（4.2）。
func (h *mobileTestApprovalHost) other() permission.ControlConnection {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.connectionLocked()
}

// connectionLocked は鍵を1つ取って接続を組む。呼び出しは h.mu の中。
func (h *mobileTestApprovalHost) connectionLocked() permission.ControlConnection {
	h.next++
	key := h.next
	h.lease = key
	return permission.ControlConnection{
		Initial: h.initial,
		Updates: h.updates,
		Cancel:  func() {},
		Request: func(_ context.Context, request permission.ControlRequest) (permission.ControlReply, error) {
			return h.request(key, request)
		},
	}
}

// request は decide 1回を記録し、鍵が古ければ stale、そうでなければ results の
// 次の1つを返す（5.2）。
func (h *mobileTestApprovalHost) request(key int, request permission.ControlRequest) (permission.ControlReply, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, request)
	if key != h.lease {
		return permission.ControlReply{}, &gateway.Error{Code: "stale_permission_control"}
	}
	if len(h.results) == 0 {
		return permission.ControlReply{}, nil
	}
	next := h.results[0]
	h.results = h.results[1:]
	return permission.ControlReply{}, next
}

func (h *mobileTestApprovalHost) readsCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.inspected
}

func (h *mobileTestApprovalHost) opened() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.opens
}

func (h *mobileTestApprovalHost) generations() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.watched...)
}

func (h *mobileTestApprovalHost) recorded() []permission.ControlRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]permission.ControlRequest(nil), h.requests...)
}

// mobileTestApprovalView は偽の Host で 5.2 を動かす表示。
func mobileTestApprovalView(t *testing.T, fake *mobileTestApprovalHost) *mobileView {
	t.Helper()
	view := mobileNewView(t.Context(), "r-0123456789abcdef.default", session.ID("default"), nil, time.Hour)
	t.Cleanup(view.stop)
	view.permissions = fake
	return view
}

// mobileTestApprovalStale は 古い版での承認を拒否するエラー。
func mobileTestApprovalStale() error {
	return &gateway.Error{Code: "stale_permission_control"}
}

// mobileTestApprovalStage は 13.1 の本物の Host と、ブリッジの承認カードに
// 出ている Bash の承認待ち。
type mobileTestApprovalStage struct {
	target    mobileTarget
	server    *mobileTestServer
	client    *gateway.Client
	pc        permission.ControlConnection
	id        string
	operation string
	part      string
	collected *mobileTestCollected
}

// mobileTestApprovalStageStart は 13.1 の Host を立て、ブリッジで開き、
// ストリームを読み、承認カードが出るまで待つ。最初のターンは Bash を呼ぶ。
func mobileTestApprovalStageStart(t *testing.T) *mobileTestApprovalStage {
	t.Helper()
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var outputs []any
		if calls.Add(1) == 1 {
			// The tool of the approval; the mode asks, so it waits.
			arguments := `{"command":"printf approved > mobile-approved.txt"}`
			outputs = []any{map[string]any{"type": "function_call", "id": "mobile-call", "call_id": "mobile-call", "name": "Bash", "arguments": arguments}}
		} else {
			outputs = []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "the approval ran"}}}}
		}
		event, err := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"id": "mobile-response", "status": "completed", "output": outputs}})
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", event)
	}))
	t.Cleanup(endpoint.Close)
	mobileTestRuntimeConfig(t, target, humanModeConfiguration(codexServeConfiguration(target.workspace, endpoint.URL)))
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}

	server := mobileTestServe(t, home)
	id := mobileSessionID(target.state, target.name)
	mobileTestOpenOK(t, server, id)

	// The PC's TUI takes the key and asks before every tool (13.1).
	client := gateway.NewClient(target.socket)
	t.Cleanup(func() { client.Close() })
	opened := inspectInteractive(t, client, session.ID(target.name), func(view host.View) bool { return view.Running })
	pc, err := client.WatchPermissions(t.Context(), session.ID(target.name), opened.Generation)
	if err != nil {
		t.Fatalf("the PC did not get the permission control: %v", err)
	}
	t.Cleanup(pc.Cancel)
	setGatewayHumanMode(t, pc, permission.Ask)
	mobileTestInputWaitGeneration(t, server.bridge, id, opened.Generation)

	reader, closeStream := mobileTestStreamConnect(t, server.server, id, "")
	t.Cleanup(closeStream)
	collected := mobileTestCollect(reader)
	collected.wait(t, "the first display", func(events []mobileEvent) bool {
		display := mobileTestDisplayApply(t, events)
		status, ok := display.part(mobileStatusID)
		return ok && mobileTestWireData(t, status.Data).Connected
	})

	submitInteractive(t, client, opened, "approval-input", "Approval input")
	events := collected.wait(t, "the approval card", func(events []mobileEvent) bool {
		return len(mobileTestAdds(t, events, mobileKindApproval, "")) > 0
	})
	pending := mobileTestAdds(t, events, mobileKindApproval, "")[0]
	if pending.ID == "" || pending.Operation == "" {
		t.Fatalf("the approval part = %+v, want an id and an operation", pending)
	}
	if pending.Tool != "Bash" {
		t.Fatalf("the approval tool = %q, want %q", pending.Tool, "Bash")
	}
	effect := filepath.Join(target.workspace, "mobile-approved.txt")
	if _, err := os.Stat(effect); !os.IsNotExist(err) {
		t.Fatalf("the tool ran before the approval: %v", err)
	}
	return &mobileTestApprovalStage{target: target, server: server, client: client, pc: pc, id: id, operation: pending.Operation, part: pending.ID, collected: collected}
}

// mobileTestApprovalDone は、カードの Bash の操作が終わるまで待って返す。
func mobileTestApprovalDone(t *testing.T, client *gateway.Client, name session.ID) operation.Operation {
	t.Helper()
	view := inspectInteractive(t, client, name, func(view host.View) bool {
		if view.Failure != "" {
			t.Fatal(view.Failure)
		}
		for _, op := range view.Operations {
			if op.ToolName == "Bash" && (op.Status == operation.StatusCompleted || op.Status == operation.StatusFailed) {
				return true
			}
		}
		return false
	})
	for _, op := range view.Operations {
		if op.ToolName == "Bash" {
			return op
		}
	}
	t.Fatalf("operations = %+v, want the Bash operation", view.Operations)
	return operation.Operation{}
}

// mobileTestApprovalStop は Host を止めて、残っていないことを確かめる。
func mobileTestApprovalStop(t *testing.T, stage *mobileTestApprovalStage) {
	t.Helper()
	mobileTestStopHosts(t, stage.target)
	mobileTestNoHosts(t, stage.target)
}

// K1（13.2）: 許可すると、ツールが実際に走り、通知は「許可しました」。カードは
// ストリームの remove で消える。
func TestMobileApprovalsK1Allow(t *testing.T) {
	stage := mobileTestApprovalStageStart(t)
	status, body := mobileTestApprovalPost(t, stage.server.server, stage.id, stage.operation, `{"allow":true}`)
	mobileTestApprovalNotice(t, status, body, mobileLevelInfo, mobileTestApprovalAllowed)

	op := mobileTestApprovalDone(t, stage.client, session.ID(stage.target.name))
	if op.Status != operation.StatusCompleted || op.Permission == nil || op.Denial != nil {
		t.Errorf("the Bash operation = %+v, want completed with its permission", op)
	}
	effect := filepath.Join(stage.target.workspace, "mobile-approved.txt")
	if content, err := os.ReadFile(effect); err != nil || string(content) != "approved" {
		t.Errorf("the approved tool wrote %q (%v), want %q", content, err, "approved")
	}
	stage.collected.wait(t, "the decided approval", func(events []mobileEvent) bool {
		for _, event := range events {
			if event.Event == "remove" && mobileTestWireData(t, event.Data).ID == stage.part {
				return true
			}
		}
		return false
	})
	mobileTestApprovalStop(t, stage)
}

// K2（13.2）: 拒否すると、ツールは走らず、操作は拒否として記録され、通知は
// 「拒否しました」。
func TestMobileApprovalsK2Deny(t *testing.T) {
	stage := mobileTestApprovalStageStart(t)
	status, body := mobileTestApprovalPost(t, stage.server.server, stage.id, stage.operation, `{"allow":false}`)
	mobileTestApprovalNotice(t, status, body, mobileLevelInfo, mobileTestApprovalDenied)

	op := mobileTestApprovalDone(t, stage.client, session.ID(stage.target.name))
	if op.Status != operation.StatusFailed || op.Denial == nil {
		t.Errorf("the Bash operation = %+v, want failed with a denial", op)
	}
	effect := filepath.Join(stage.target.workspace, "mobile-approved.txt")
	if _, err := os.Stat(effect); !os.IsNotExist(err) {
		t.Errorf("the denied tool ran: %v", err)
	}
	mobileTestApprovalStop(t, stage)
}

// K3: 他の端末の操作で版が進んでも、新しい版に古い判断を再送しない。
func TestMobileApprovalsK3NoResend(t *testing.T) {
	fake := mobileTestApprovalFake(t,
		mobileTestApprovalRead("generation-1", mobileTestApprovalState(41, "op-1")),
		mobileTestApprovalRead("generation-1", mobileTestApprovalState(43, "op-1", "op-2")),
	)
	fake.initial = mobileTestApprovalState(41, "op-1")
	fake.results = []error{mobileTestApprovalStale(), nil}
	view := mobileTestApprovalView(t, fake)

	mobileTestApprovalNoticed(t, mobileDecide(t.Context(), view, "op-1", mobileApprovalRequest{Allow: new(true), Generation: "generation-1", Revision: 41}), mobileLevelWarning, mobileTestApprovalFailed)
	if got := fake.readsCount(); got != 2 {
		t.Errorf("Inspect ran %d times, want 2", got)
	}
	if got := fake.generations(); !slices.Equal(got, []string{"generation-1"}) {
		t.Errorf("the watch generations = %q, want [generation-1]", got)
	}
	requests := fake.recorded()
	want := []permission.ControlRequest{
		{Action: "decide", Expected: 41, Operation: "op-1", Allow: true},
	}
	if !slices.Equal(requests, want) {
		t.Errorf("the decides = %+v, want %+v", requests, want)
	}
}

// K4（13.2）: ほかの watch が先に決めた操作を押しても、エラーにならず
// 「すでに決まっています」。ブリッジは watch を開かず、ほかの watch の鍵は
// そのまま有効（5.2 の 0）。
func TestMobileApprovalsK4AlreadyDecided(t *testing.T) {
	fake := mobileTestApprovalFake(t, mobileTestApprovalRead("generation-1", mobileTestApprovalState(41)))
	other := fake.other()
	view := mobileTestApprovalView(t, fake)

	mobileTestApprovalNoticed(t, mobileDecide(t.Context(), view, "op-1", mobileApprovalRequest{Allow: new(true), Generation: "generation-1", Revision: 41}), mobileLevelInfo, mobileTestApprovalDecided)
	if got := fake.opened(); got != 0 {
		t.Errorf("the bridge opened %d watches, want none", got)
	}
	if got := fake.recorded(); len(got) != 0 {
		t.Errorf("the bridge sent %+v, want nothing", got)
	}
	if _, err := other.Request(t.Context(), permission.ControlRequest{Action: "decide", Expected: 41, Operation: "op-1", Allow: true}); err != nil {
		t.Errorf("the other watch's key is gone: %v", err)
	}
}

// K5（13.2）: ブリッジが決めた後、先に開いていた watch の鍵での決定は
// stale_permission_control で断られる。
func TestMobileApprovalsK5OtherWatch(t *testing.T) {
	stage := mobileTestApprovalStageStart(t)
	waiting := inspectInteractive(t, stage.client, session.ID(stage.target.name), func(view host.View) bool {
		if view.Failure != "" {
			t.Fatal(view.Failure)
		}
		return len(view.Permissions.Pending) == 1
	})
	if got := waiting.Permissions.Pending[0].ID; got != stage.operation {
		t.Errorf("the pending operation = %s, the card's = %s", got, stage.operation)
	}
	old := waiting.Permissions.Revision

	pc, err := stage.client.ObservePermissions(t.Context(), session.ID(stage.target.name), waiting.Generation)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Cancel()
	// Even with the correct operation ID, a stale generation must not run it.
	staleBody := fmt.Sprintf(`{"allow":true,"generation":"previous","revision":%d}`, old)
	status, body := mobileTestApprovalPost(t, stage.server.server, stage.id, stage.operation, staleBody)
	mobileTestApprovalNotice(t, status, body, mobileLevelWarning, mobileTestApprovalFailed)
	validBody := fmt.Sprintf(`{"allow":true,"generation":%q,"revision":%d}`, waiting.Generation, old)
	status, body = mobileTestApprovalPost(t, stage.server.server, stage.id, stage.operation, validBody)
	mobileTestApprovalNotice(t, status, body, mobileLevelInfo, mobileTestApprovalAllowed)

	_, err = stage.pc.Request(t.Context(), permission.ControlRequest{Action: "decide", Expected: old, Operation: stage.operation, Allow: true})
	var failure *gateway.Error
	if !errors.As(err, &failure) || failure.Code != "stale_permission_control" {
		t.Errorf("the earlier watch's decide = %v, want stale_permission_control", err)
	}
	mobileTestApprovalDone(t, stage.client, session.ID(stage.target.name))
	select {
	case state := <-pc.Updates:
		if state.Revision <= old || len(state.Pending) != 0 {
			t.Fatalf("PC did not receive the phone decision: %+v", state)
		}
		if _, err := pc.Request(t.Context(), permission.ControlRequest{Action: "set_mode", Expected: state.Revision, Mode: permission.ReadOnly}); err != nil {
			t.Fatal("PC could not take control again", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PC did not receive the phone decision")
	}
	mobileTestApprovalStop(t, stage)
}

// K8: 確認の後、接続時に版が進んでいれば何も送らない。
func TestMobileApprovalsK8ChangedBeforeSend(t *testing.T) {
	fake := mobileTestApprovalFake(t,
		mobileTestApprovalRead("generation-1", mobileTestApprovalState(41, "op-1")),
		mobileTestApprovalRead("generation-1", mobileTestApprovalState(43, "op-1")),
	)
	fake.initial = mobileTestApprovalState(42, "op-1")
	fake.results = []error{mobileTestApprovalStale(), mobileTestApprovalStale()}
	view := mobileTestApprovalView(t, fake)

	mobileTestApprovalNoticed(t, mobileDecide(t.Context(), view, "op-1", mobileApprovalRequest{Allow: new(false), Generation: "generation-1", Revision: 41}), mobileLevelWarning, mobileTestApprovalFailed)
	if requests := fake.recorded(); len(requests) != 0 {
		t.Fatalf("sent stale decision: %+v", requests)
	}
}

// K16（13.2）: open していない id は 409 not_open。本文が読めない、allow が
// ない、operation が空は 400 invalid_input。POST 以外は 405。
func TestMobileApprovalsK16HTTP(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	server := mobileTestServe(t, home)
	id := mobileSessionID(target.state, target.name)

	// Anything but POST is 405, whatever the session.
	status, body := mobileTestInputCall(t, server.server, http.MethodGet, mobileTestApprovalPath("op-1"), id, "")
	mobileTestApprovalFailure(t, status, body, http.StatusMethodNotAllowed, "method_not_allowed")

	// A session that is not open is 409, not an error of the input.
	status, body = mobileTestApprovalPost(t, server.server, id, "op-1", `{"allow":true}`)
	mobileTestApprovalFailure(t, status, body, http.StatusConflict, "not_open")

	mobileTestOpenOK(t, server, id)
	for _, test := range []struct {
		what      string
		operation string
		body      string
	}{
		{what: "a body that is not JSON", operation: "op-1", body: "not json"},
		{what: "a body without allow", operation: "op-1", body: `{}`},
		{what: "revision without generation", operation: "op-1", body: `{"allow":true,"revision":42}`},
		{what: "generation without revision", operation: "op-1", body: `{"allow":true,"generation":"gen"}`},
		{what: "an empty operation", operation: "", body: `{"allow":true}`},
	} {
		status, body = mobileTestApprovalPost(t, server.server, id, test.operation, test.body)
		if status != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400 invalid_input", test.what, status, body)
			continue
		}
		mobileTestApprovalFailure(t, status, body, http.StatusBadRequest, "invalid_input")
	}
	mobileTestStopHosts(t, target)
	mobileTestNoHosts(t, target)
}

func TestMobileApprovalBindsDisplayedOperationToSessionAndRevision(t *testing.T) {
	for _, change := range []string{"session", "revision", "legacy", "legacy-updated", "legacy-missing", "legacy-other", "current"} {
		t.Run(change, func(t *testing.T) {
			current := mobileTestApprovalRead("session", mobileTestApprovalState(41, "op"))
			fake := mobileTestApprovalFake(t, current)
			fake.initial = current.Permissions
			view := mobileTestApprovalView(t, fake)
			request := mobileApprovalRequest{Generation: "session", Revision: 41, Allow: new(true)}
			switch change {
			case "session":
				request.Generation = "old"
			case "revision":
				request.Revision--
			case "current":
			default:
				request.Generation, request.Revision = "", 0
				card := mobileApprovalData{ID: "a.op", Kind: mobileKindApproval, Generation: "session", Revision: 41, Operation: "op"}
				if change == "legacy-other" {
					card.Operation = "other"
				}
				data, err := json.Marshal(card)
				if err != nil {
					t.Fatal(err)
				}
				part := mobilePart{ID: card.ID, Kind: card.Kind, Data: data, Created: 1, Changed: 1}
				if change == "legacy-updated" {
					part.Changed++
				}
				if change != "legacy-missing" {
					view.parts = []mobilePart{part}
				}
			}
			notice := mobileDecide(t.Context(), view, "op", request).(mobileNoticeReply)
			if change == "legacy" || change == "current" {
				if notice.Text != mobileTestApprovalAllowed || len(fake.recorded()) != 1 || fake.recorded()[0].Expected != 41 {
					t.Fatalf("valid card rejected: %+v %+v", notice, fake.recorded())
				}
			} else if notice.Level != mobileLevelWarning || fake.opened() != 0 || len(fake.recorded()) != 0 {
				t.Fatalf("invalid card reached control: %+v %+v", notice, fake.recorded())
			}
		})
	}
}
