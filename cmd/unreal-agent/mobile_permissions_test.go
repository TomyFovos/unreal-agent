//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// K6（13.2）: 承認が2回続けて通る。1回目に開いた watch を閉じても、2回目の鍵は
// 有効なまま（3章、4.2）。決定の効果はワークスペースのファイルで確かめる。
func TestMobilePermissionsK6TwoApprovals(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	id := target.state + "." + target.name
	name := session.ID(target.name)
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	first := filepath.Join(target.workspace, "mobile-approved-1.txt")
	second := filepath.Join(target.workspace, "mobile-approved-2.txt")
	endpoint, calls := mobileTestWatchModel(t, "printf first > mobile-approved-1.txt", "printf second > mobile-approved-2.txt")
	mobileTestRuntimeConfig(t, target, humanModeConfiguration(codexServeConfiguration(target.workspace, endpoint.URL)))
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, id)
	view := server.bridge.view(id)
	if view == nil {
		t.Fatalf("the bridge has no view of %s", id)
	}
	generation := mobileTestInspect(t, target, target.name).Generation
	mobileTestInputWaitGeneration(t, server.bridge, id, generation)
	client := gateway.NewClient(target.socket)
	defer client.Close()

	// 1回目: ブリッジが watch を開き、Ask にして、承認待ちを決める（4.2、5.2）。
	one, err := mobileOpenWatch(view, generation)
	if err != nil {
		t.Fatalf("the first watch did not open: %v", err)
	}
	if held := mobileTestWatchHeld(view); held != one {
		t.Fatalf("the display holds %p, want the first watch %p", held, one)
	}
	setGatewayHumanMode(t, one.connection, permission.Ask)
	opened := inspectInteractive(t, client, name, func(v host.View) bool { return v.Running })
	submitInteractive(t, client, opened, "k6-input-1", "run the first approval")
	decision := mobileTestWatchPending(t, client, name, 1)
	tool := decision.Permissions.Pending[0]
	if tool.Tool != "Bash" {
		t.Fatalf("the pending tool = %q, want %q", tool.Tool, "Bash")
	}
	if _, err = os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("the tool ran before the approval: %v", err)
	}
	if _, err = one.connection.Request(t.Context(), permission.ControlRequest{Action: "decide", Expected: decision.Permissions.Revision, Operation: tool.ID, Allow: true}); err != nil {
		t.Fatalf("the first approval did not go through: %v", err)
	}
	mobileTestWatchApproved(t, client, name, operation.ID(tool.ID), first, "first")
	mobileTestWatchCalls(t, calls, 2)

	// 2回目: 新しい watch を開くと、前の watch は置き換わって閉じる（4.2）。
	submitInteractive(t, client, opened, "k6-input-2", "run the second approval")
	next := mobileTestWatchPending(t, client, name, 1)
	tool = next.Permissions.Pending[0]
	two, err := mobileOpenWatch(view, generation)
	if err != nil {
		t.Fatalf("the second watch did not open: %v", err)
	}
	// 1回目の watch を閉じても、2回目の鍵は有効なまま（K6）。
	one.connection.Cancel()
	if held := mobileTestWatchHeld(view); held != two {
		t.Fatalf("the display holds %p, want the second watch %p", held, two)
	}
	current := mobileTestWatchPending(t, client, name, 1)
	if got, want := two.connection.Initial.Revision, current.Permissions.Revision; got != want {
		t.Errorf("the second watch's first revision = %d, the Host's = %d", got, want)
	}
	if _, err = two.connection.Request(t.Context(), permission.ControlRequest{Action: "decide", Expected: current.Permissions.Revision, Operation: tool.ID, Allow: true}); err != nil {
		t.Fatalf("the second approval did not go through: %v", err)
	}
	mobileTestWatchApproved(t, client, name, operation.ID(tool.ID), second, "second")
	mobileTestWatchCalls(t, calls, 4)
}

// K7（13.2）: セッションを止めると、ブリッジが持つ watch は捨てられる。再開しても、
// ブリッジは自分から開き直さない。ほかの watch は開けて、その承認を決められる（4.3）。
func TestMobilePermissionsK7StopResume(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	id := target.state + "." + target.name
	name := session.ID(target.name)
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	effect := filepath.Join(target.workspace, "mobile-approved-k7.txt")
	endpoint, calls := mobileTestWatchModel(t, "printf approved > mobile-approved-k7.txt")
	mobileTestRuntimeConfig(t, target, humanModeConfiguration(codexServeConfiguration(target.workspace, endpoint.URL)))
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, id)
	view := server.bridge.view(id)
	if view == nil {
		t.Fatalf("the bridge has no view of %s", id)
	}
	generation := mobileTestInspect(t, target, target.name).Generation
	mobileTestInputWaitGeneration(t, server.bridge, id, generation)
	watch, err := mobileOpenWatch(view, generation)
	if err != nil {
		t.Fatalf("the watch did not open: %v", err)
	}
	if held := mobileTestWatchHeld(view); held != watch {
		t.Fatalf("the display holds %p, want the opened watch %p", held, watch)
	}

	// セッションを止めると、接続が終わり、ブリッジはその watch を捨てる（4.3）。
	if stopped := mobileTestInputStopHost(t, target); stopped != generation {
		t.Fatalf("the watch was opened for %q, the Host stopped %q", generation, stopped)
	}
	mobileTestWatchGone(t, view, "after the session stopped")

	// 再開しても、ブリッジは自分から開き直さない（4.3）。
	mobileTestOpenOK(t, server, id)
	resumed := mobileTestInspect(t, target, target.name).Generation
	if resumed == generation {
		t.Fatalf("the generation did not change after the resume: %q", generation)
	}
	mobileTestInputWaitGeneration(t, server.bridge, id, resumed)
	reader, closeStream := mobileTestStreamConnect(t, server.server, id, "")
	defer closeStream()
	collected := mobileTestCollect(reader)
	collected.wait(t, "the resumed display", func(events []mobileEvent) bool {
		status, ok := mobileTestDisplayApply(t, events).part(mobileStatusID)
		return ok && mobileTestWireData(t, status.Data).Connected
	})
	// 7.4 の問い合わせは、この間も何度も回っている。
	quiet := time.Now().Add(2 * time.Second)
	for time.Now().Before(quiet) {
		if held := mobileTestWatchHeld(view); held != nil {
			t.Fatalf("the bridge opened a watch by itself after the resume")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// ほかの watch は開けて、その承認を決められる（4.2、4.3）。
	client := gateway.NewClient(target.socket)
	defer client.Close()
	opened := inspectInteractive(t, client, name, func(v host.View) bool { return v.Running })
	other, err := client.WatchPermissions(t.Context(), name, opened.Generation)
	if err != nil {
		t.Fatalf("another client did not get the permission control: %v", err)
	}
	defer other.Cancel()
	setGatewayHumanMode(t, other, permission.Ask)
	submitInteractive(t, client, opened, "k7-input", "run the approval")
	decision := mobileTestWatchPending(t, client, name, 1)
	tool := decision.Permissions.Pending[0]
	if _, err = other.Request(t.Context(), permission.ControlRequest{Action: "decide", Expected: decision.Permissions.Revision, Operation: tool.ID, Allow: true}); err != nil {
		t.Fatalf("another client's approval did not go through: %v", err)
	}
	mobileTestWatchApproved(t, client, name, operation.ID(tool.ID), effect, "approved")
	mobileTestWatchCalls(t, calls, 2)
	if held := mobileTestWatchHeld(view); held != nil {
		t.Errorf("the bridge holds a watch after another client's approval")
	}
}

// K14（13.2）: watch を持っている間、新しい承認待ちは、7.4 の問い合わせを1時間に
// しても、ストリームに早く届く（4.4）。本体は、watch が届けた状態を採り、stream が
// 承認カードを送ること。
func TestMobilePermissionsK14WatchUpdates(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	id := target.state + "." + target.name
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	endpoint, _ := mobileTestWatchModel(t)
	mobileTestRuntimeConfig(t, target, humanModeConfiguration(codexServeConfiguration(target.workspace, endpoint.URL)))
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}

	server := mobileTestServe(t, home)
	// 7.4 の問い合わせは、承認カードの出どころになれない長さにする（4.4）。
	server.bridge.approval = time.Hour
	mobileTestOpenOK(t, server, id)
	view := server.bridge.view(id)
	if view == nil {
		t.Fatalf("the bridge has no view of %s", id)
	}
	generation := mobileTestInspect(t, target, target.name).Generation
	mobileTestInputWaitGeneration(t, server.bridge, id, generation)
	reader, closeStream := mobileTestStreamConnect(t, server.server, id, "")
	defer closeStream()
	collected := mobileTestCollect(reader)
	collected.wait(t, "the first display", func(events []mobileEvent) bool {
		status, ok := mobileTestDisplayApply(t, events).part(mobileStatusID)
		return ok && mobileTestWireData(t, status.Data).Connected
	})

	// 偽の Host: Initial と Updates は、テストが作る（4.4）。
	fake := &mobileTestWatchHost{}
	base := view.take().Permissions.Revision
	fake.setInitial(permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, SelectedMode: permission.Ask, Revision: base})
	view.permissions = fake
	watch, err := mobileOpenWatch(view, generation)
	if err != nil {
		t.Fatalf("the watch did not open: %v", err)
	}
	if held := mobileTestWatchHeld(view); held != watch {
		t.Fatalf("the display holds %p, want the opened watch %p", held, watch)
	}
	updates := fake.last(t)

	// 承認待ちが増えると、問い合わせを待たずに承認カードが届く（K14）。
	updates.push(t, permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, SelectedMode: permission.Ask, Revision: base + 1,
		Pending: []permission.Pending{{ID: "k14-operation-1", Tool: "Bash", Scope: "printf approved"}}})
	events := collected.wait(t, "the approval card", func(events []mobileEvent) bool {
		return len(mobileTestAdds(t, events, mobileKindApproval, "")) > 0
	})
	card := mobileTestAdds(t, events, mobileKindApproval, "")[0]
	if card.ID != "a.k14-operation-1" || card.Operation != "k14-operation-1" || card.Tool != "Bash" || card.Scope != "printf approved" {
		t.Errorf("the approval card = %+v, want the operation k14-operation-1", card)
	}

	// 届いた状態が増えれば、承認カードも増える（4.4）。
	two := permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, SelectedMode: permission.Ask, Revision: base + 2,
		Pending: []permission.Pending{{ID: "k14-operation-1", Tool: "Bash", Scope: "printf approved"}, {ID: "k14-operation-2", Tool: "Bash", Scope: "printf approved twice"}}}
	updates.push(t, two)
	events = collected.wait(t, "the second approval card", func(events []mobileEvent) bool {
		return len(mobileTestAdds(t, events, mobileKindApproval, "")) >= 2
	})
	display := mobileTestDisplayApply(t, events)
	for _, part := range []string{"a.k14-operation-1", "a.k14-operation-2"} {
		if _, ok := display.part(part); !ok {
			t.Errorf("the display misses %s: %v", part, display.ids())
		}
	}

	// 同じ世代でも、古い版は採らない（4.4）。採ると、承認カードが消える。
	// 接続を閉じると、届けた状態はすべて読まれてから watch が捨てられる（4.3）。
	updates.push(t, permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, SelectedMode: permission.Ask, Revision: base + 2})
	updates.close()
	mobileTestWatchGone(t, view, "the delivered states")
	mobileTestWatchTaken(t, view, base+2, "k14-operation-1", "k14-operation-2")
	view.refresh()
	mobileTestWatchShown(t, view, "a.k14-operation-1", "a.k14-operation-2")

	// 世代が違えば採らず、その watch は捨てて閉じる（4.3、4.4）。
	fake.setInitial(permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, SelectedMode: permission.Ask, Revision: base + 3,
		Pending: []permission.Pending{{ID: "k14-operation-3", Tool: "Bash", Scope: "printf approved later"}}})
	if _, err = mobileOpenWatch(view, generation+"-elsewhere"); err != nil {
		t.Fatalf("the watch of another generation did not open: %v", err)
	}
	mobileTestWatchGone(t, view, "the display is in another generation")
	mobileTestWatchTaken(t, view, base+2, "k14-operation-1", "k14-operation-2")
	view.refresh()
	mobileTestWatchShown(t, view, "a.k14-operation-1", "a.k14-operation-2")

	// 表示が止まるときも、持っている watch を閉じる（4.3）。
	fake.setInitial(permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, SelectedMode: permission.Ask, Revision: base})
	if _, err = mobileOpenWatch(view, generation); err != nil {
		t.Fatalf("the last watch did not open: %v", err)
	}
	last := fake.last(t)
	if held := mobileTestWatchHeld(view); held == nil {
		t.Fatalf("the display holds no watch after the last open")
	}
	view.stop()
	mobileTestWatchGone(t, view, "the display stopped")
	if !last.isClosed() {
		t.Errorf("stopping the display left its watch open")
	}
}

// mobileTestWatchModel is the model of these tests: the calls 1, 3, 5… answer
// with the Bash call the test names, so one approval takes two calls, and the
// other calls answer with a message that ends the turn.
func mobileTestWatchModel(t *testing.T, commands ...string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var outputs []any
		n := int(calls.Add(1))
		if step := (n - 1) / 2; n%2 == 1 && step < len(commands) {
			outputs = []any{mobileTestWatchBashCall(fmt.Sprintf("k-watch-call-%d", n), commands[step])}
		} else {
			outputs = []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "the approval ran"}}}}
		}
		event, err := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"id": "k-watch-response", "status": "completed", "output": outputs}})
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", event)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

// mobileTestWatchBashCall is one function_call output that asks for a shell
// command, which the Ask mode of 5章 waits on.
func mobileTestWatchBashCall(call, command string) map[string]any {
	return map[string]any{"type": "function_call", "id": call, "call_id": call, "name": "Bash", "arguments": fmt.Sprintf(`{"command":%q}`, command)}
}

// mobileTestWatchHeld is the watch the display holds now (4.1). The lock keeps
// it the same read as the one the display makes.
func mobileTestWatchHeld(view *mobileView) *mobilePermissionWatch {
	view.mu.Lock()
	defer view.mu.Unlock()
	return view.watch
}

// mobileTestWatchGone waits until the display holds no watch (4.3).
func mobileTestWatchGone(t *testing.T, view *mobileView, what string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for mobileTestWatchHeld(view) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("%s: the display still holds a watch", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// mobileTestWatchTaken checks the permission state the display took (7.4, 4.4):
// its revision and the approvals pending in it.
func mobileTestWatchTaken(t *testing.T, view *mobileView, revision uint64, pending ...string) {
	t.Helper()
	view.mu.Lock()
	adopted := view.adopted
	view.mu.Unlock()
	if adopted.state.Revision != revision {
		t.Errorf("the taken state = revision %d, want %d", adopted.state.Revision, revision)
	}
	var ids []string
	for _, one := range adopted.state.Pending {
		ids = append(ids, one.ID)
	}
	if strings.Join(ids, ",") != strings.Join(pending, ",") {
		t.Errorf("the taken approvals = %v, want %v", ids, pending)
	}
}

// mobileTestWatchShown checks the parts of the display the test names.
func mobileTestWatchShown(t *testing.T, view *mobileView, parts ...string) {
	t.Helper()
	shown := map[string]bool{}
	kept, _, _ := view.state()
	for _, part := range kept {
		shown[part.ID] = true
	}
	for _, part := range parts {
		if !shown[part] {
			t.Errorf("the display misses %s", part)
		}
	}
}

// mobileTestWatchPending waits until the Host holds n pending approvals (8.6).
func mobileTestWatchPending(t *testing.T, client *gateway.Client, name session.ID, n int) host.View {
	t.Helper()
	return inspectInteractive(t, client, name, func(v host.View) bool {
		if v.Failure != "" {
			t.Fatal(v.Failure)
		}
		return len(v.Permissions.Pending) == n
	})
}

// mobileTestWatchApproved waits until the operation an approval decided ended,
// and checks the canonical decision and the file the tool wrote (13.2).
func mobileTestWatchApproved(t *testing.T, client *gateway.Client, name session.ID, id operation.ID, path, want string) host.View {
	t.Helper()
	end := inspectInteractive(t, client, name, func(v host.View) bool {
		if v.Failure != "" {
			t.Fatal(v.Failure)
		}
		for _, op := range v.Operations {
			if op.ID == id {
				return op.Status == operation.StatusCompleted || op.Status == operation.StatusFailed
			}
		}
		return false
	})
	for _, op := range end.Operations {
		if op.ID == id && (op.Status != operation.StatusCompleted || op.Permission == nil || op.Denial != nil) {
			t.Errorf("the approved operation = %+v, want completed with its permission", op)
		}
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != want {
		t.Errorf("the approved tool wrote %q (%v), want %q", content, err, want)
	}
	return end
}

// mobileTestWatchCalls waits until the model was asked n times, so the turn of
// the approval is over before the next one starts.
func mobileTestWatchCalls(t *testing.T, calls *atomic.Int32, n int32) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for calls.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the model was asked %d times, want %d", calls.Load(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// mobileTestWatchHost is the Host side of 4章 without a Host: the test writes
// the state each watch starts with and the states it delivers (4.4).
type mobileTestWatchHost struct {
	mu      sync.Mutex
	initial permission.ModeSnapshot
	opened  []*mobileTestWatchConnection
}

// mobileTestWatchConnection is one watch the bridge opened and the states the
// test sends down it (4.4).
type mobileTestWatchConnection struct {
	generation string
	updates    chan permission.ModeSnapshot
	mu         sync.Mutex
	closed     bool
	once       sync.Once
}

// setInitial sets the first state of the next watch.
func (h *mobileTestWatchHost) setInitial(state permission.ModeSnapshot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.initial = state
}

// last is the watch the bridge opened last.
func (h *mobileTestWatchHost) last(t *testing.T) *mobileTestWatchConnection {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.opened) == 0 {
		t.Fatal("the bridge opened no watch")
	}
	return h.opened[len(h.opened)-1]
}

// push delivers one state to the bridge's watch (4.4).
func (c *mobileTestWatchConnection) push(t *testing.T, state permission.ModeSnapshot) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		t.Fatal("the state was sent to a closed watch")
	}
	select {
	case c.updates <- state:
	case <-time.After(30 * time.Second):
		t.Fatal("the watch took no state within 30s")
	}
}

// isClosed reports whether the display closed the watch (4.3).
func (c *mobileTestWatchConnection) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// close ends the states, as a Host that stopped the session does (3章).
func (c *mobileTestWatchConnection) close() {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		close(c.updates)
		c.mu.Unlock()
	})
}

// Inspect is not part of 4章: the display reads the Host through its own reader.
func (h *mobileTestWatchHost) Inspect(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error) {
	return host.View{}, errors.New("the test drives the watch by hand")
}

// ObservePermissions gives the bridge a watch whose states the test writes.
func (h *mobileTestWatchHost) ObservePermissions(_ context.Context, _ session.ID, generation string) (permission.ControlConnection, error) {
	connection := &mobileTestWatchConnection{generation: generation, updates: make(chan permission.ModeSnapshot, 8)}
	h.mu.Lock()
	h.opened = append(h.opened, connection)
	initial := h.initial
	h.mu.Unlock()
	return permission.ControlConnection{
		Initial: initial,
		Updates: connection.updates,
		Cancel:  connection.close,
		Request: func(context.Context, permission.ControlRequest) (permission.ControlReply, error) {
			return permission.ControlReply{}, errors.New("the test decides without a Host")
		},
	}, nil
}
