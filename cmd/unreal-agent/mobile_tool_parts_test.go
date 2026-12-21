//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

// mobileTestToolPartsCommand is the Bash the fake model calls in J1. It keeps
// running long enough for J18 to read the detail while it runs.
const mobileTestToolPartsCommand = "sleep 3; printf advanced > mobile-tool-parts.txt"

// mobileTestToolPartsCall is one call of a tools part (8.4).
type mobileTestToolPartsCall struct {
	Name   string `json:"name"`
	Target string `json:"target"`
	Status string `json:"status"`
}

// mobileTestToolPartsData is one tools part of 8.4, off the stream or out of
// mobileParts.
type mobileTestToolPartsData struct {
	ID    string                    `json:"id"`
	Kind  string                    `json:"kind"`
	Calls []mobileTestToolPartsCall `json:"calls"`
}

// mobileTestToolPartsShown is one add or replace of a tools part.
type mobileTestToolPartsShown struct {
	Event string
	Part  mobileTestToolPartsData
}

// mobileTestToolPartsHistory returns the tools parts the events add or replace,
// in order, so the replacements of one part can be told apart from its add.
func mobileTestToolPartsHistory(t *testing.T, events []mobileEvent) []mobileTestToolPartsShown {
	t.Helper()
	var shown []mobileTestToolPartsShown
	for _, event := range events {
		if event.Event != "add" && event.Event != "replace" {
			continue
		}
		var part mobileTestToolPartsData
		if err := json.Unmarshal(event.Data, &part); err != nil {
			t.Fatalf("event data %s: %v", event.Data, err)
		}
		if part.Kind != mobileKindTools {
			continue
		}
		shown = append(shown, mobileTestToolPartsShown{Event: event.Event, Part: part})
	}
	return shown
}

// mobileTestToolPartsWait waits until the display holds a tools part with the
// status want, and returns every event up to the end of that batch.
func mobileTestToolPartsWait(t *testing.T, collected *mobileTestCollected, want string) []mobileEvent {
	t.Helper()
	return collected.wait(t, "the tools part "+want, func(events []mobileEvent) bool {
		for _, part := range mobileTestDisplayApply(t, events).history() {
			if part.Kind != mobileKindTools {
				continue
			}
			var data mobileTestToolPartsData
			if err := json.Unmarshal(part.Data, &data); err != nil {
				t.Fatalf("part %q: %v", part.ID, err)
			}
			for _, call := range data.Calls {
				if call.Status == want {
					return true
				}
			}
		}
		return false
	})
}

// mobileTestToolPartsOperation reads the Bash operation of the call from the
// Host, the operations Snapshot.Operations carries (4.1, 5.1).
func mobileTestToolPartsOperation(t *testing.T, target mobileTarget) operation.Operation {
	t.Helper()
	for _, op := range mobileTestInspect(t, target, target.name).Operations {
		if op.ToolName == "Bash" {
			return op
		}
	}
	t.Fatal("the Host has no Bash operation")
	return operation.Operation{}
}

// mobileTestToolPartsStage is the real Host of 13.1 with Ask mode, a fake model
// whose first turn calls one Bash, and the bridge's stream open on the session.
type mobileTestToolPartsStage struct {
	target    mobileTarget
	server    *mobileTestServer
	id        string
	operation string
	collected *mobileTestCollected
	events    []mobileEvent
}

// mobileTestToolPartsStart starts the stage and waits for the approval card of
// the call; by then the tools part of the call is on the stream too.
func mobileTestToolPartsStart(t *testing.T) *mobileTestToolPartsStage {
	t.Helper()
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var outputs []any
		if calls.Add(1) == 1 {
			arguments := `{"command":"` + mobileTestToolPartsCommand + `"}`
			outputs = []any{map[string]any{"type": "function_call", "id": "mobile-call", "call_id": "mobile-call", "name": "Bash", "arguments": arguments}}
		} else {
			outputs = []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "the tool part advanced"}}}}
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

	submitInteractive(t, client, opened, "tool-parts-input", "Tool parts input")
	events := collected.wait(t, "the approval card", func(events []mobileEvent) bool {
		return len(mobileTestAdds(t, events, mobileKindApproval, "")) > 0
	})
	pending := mobileTestAdds(t, events, mobileKindApproval, "")[0]
	return &mobileTestToolPartsStage{target: target, server: server, id: id, operation: pending.Operation, collected: collected, events: events}
}

// mobileTestToolPartsSequence reports whether the statuses of J1 follow 5.1:
// awaiting? ready? approval ready? awaiting completed. The first ready is the
// operation before the pending approval has reached the bridge; the second is
// the moment after the approval when the runner has not taken the operation
// yet. Both depend on timing and need not arrive.
func mobileTestToolPartsSequence(statuses []string) bool {
	index := 0
	take := func(want string) bool {
		if index < len(statuses) && statuses[index] == want {
			index++
			return true
		}
		return false
	}
	take(string(operation.StatusAwaiting))
	take(string(operation.StatusReady))
	if index == len(statuses) || statuses[index] != string(mobileStatusApproval) {
		return false
	}
	index++
	take(string(operation.StatusReady))
	for _, want := range []string{string(operation.StatusAwaiting), string(operation.StatusCompleted)} {
		if index == len(statuses) || statuses[index] != want {
			return false
		}
		index++
	}
	return index == len(statuses)
}

// J1（8.1、5.1）: 本物の Host で、tools の部品の状態が Snapshot.Operations の最新の
// 状態になる。履歴に記録されたままの部品が、操作の進みで置き換わり、置き換えの
// イベントが届く。
func TestMobileToolPartsJ1FollowsOperations(t *testing.T) {
	stage := mobileTestToolPartsStart(t)

	// 承認待ちの間、呼び出しの操作は Host では ready だが、部品は approval。
	// 履歴に記録された awaiting ではなく、操作の状態が部品に出る。応答の項目と
	// 操作の記録の間に再構築が入れば、記録された awaiting の部品も届き、approval
	// に置き換わる。
	shown := mobileTestToolPartsHistory(t, stage.events)
	if len(shown) == 0 {
		t.Fatal("the tools part of the call never arrived")
	}
	if shown[0].Event != "add" {
		t.Errorf("the first tools part = %s, want add", shown[0].Event)
	}
	for _, one := range shown[1:] {
		if one.Event != "replace" {
			t.Errorf("the tools part came as %s, want a replace", one.Event)
		}
	}
	for _, one := range shown {
		if len(one.Part.Calls) != 1 {
			t.Fatalf("calls = %+v, want one", one.Part.Calls)
		}
	}
	// 記録された awaiting と、承認待ちがブリッジに届く前の ready（どちらも
	// 時機しだい）のあとに、最初の approval が来る。
	first := 0
	for first < len(shown) && shown[first].Part.Calls[0].Status != string(mobileStatusApproval) {
		first++
	}
	if first == len(shown) {
		t.Fatalf("the tools part never said approval: %+v", shown)
	}
	observation := shown[first].Part.Calls[0].Status
	if got, want := observation, string(mobileStatusApproval); got != want {
		t.Errorf("while the approval waits: status = %q, want %q", got, want)
	}
	// The Host's operation is still ready while the part says approval (5.1).
	latest := mobileTestToolPartsOperation(t, stage.target)
	if got, want := latest.Status, operation.StatusReady; got != want {
		t.Errorf("while the approval waits: the Host's operation = %q, want %q", got, want)
	}
	part := shown[0].Part.ID

	// 許可すると操作が走る。部品は awaiting に置き換わる。
	status, body := mobileTestApprovalPost(t, stage.server.server, stage.id, stage.operation, `{"allow":true}`)
	mobileTestApprovalNotice(t, status, body, mobileLevelInfo, mobileTestApprovalAllowed)
	events := mobileTestToolPartsWait(t, stage.collected, string(operation.StatusAwaiting))
	shown = mobileTestToolPartsHistory(t, events)
	last := shown[len(shown)-1]
	if last.Event != "replace" || last.Part.ID != part {
		t.Fatalf("the awaiting part = %+v, want a replace of %q", last, part)
	}
	if got := last.Part.Calls[0].Status; got != string(operation.StatusAwaiting) {
		t.Errorf("running: status = %q, want awaiting", got)
	}
	// The part is the Host's latest operation at this observation too.
	observation = last.Part.Calls[0].Status
	latest = mobileTestToolPartsOperation(t, stage.target)
	if got, want := observation, string(latest.Status); got != want {
		t.Errorf("while the tool runs: the part says %q, the Host's operation %q", got, want)
	}

	// 終わると completed に置き換わる。
	events = mobileTestToolPartsWait(t, stage.collected, string(operation.StatusCompleted))
	shown = mobileTestToolPartsHistory(t, events)
	// And after the tool the part is the completed operation of the Host.
	observation = shown[len(shown)-1].Part.Calls[0].Status
	latest = mobileTestToolPartsOperation(t, stage.target)
	if got, want := observation, string(latest.Status); got != want {
		t.Errorf("after the tool: the part says %q, the Host's operation %q", got, want)
	}
	if got, want := observation, string(operation.StatusCompleted); got != want {
		t.Errorf("the Host's operation after the tool = %q, want %q", got, want)
	}
	var statuses []string
	for _, one := range shown {
		if one.Part.ID != part {
			t.Errorf("the tools part changed its ID to %q, want %q", one.Part.ID, part)
		}
		if len(one.Part.Calls) != 1 {
			t.Fatalf("calls = %+v, want one", one.Part.Calls)
		}
		if got, want := one.Part.Calls[0].Name, "Bash"; got != want {
			t.Errorf("name = %q, want %q", got, want)
		}
		if got, want := one.Part.Calls[0].Target, mobileTestToolPartsCommand; got != want {
			t.Errorf("target = %q, want %q", got, want)
		}
		statuses = append(statuses, one.Part.Calls[0].Status)
	}
	// 記録の awaiting（届けば） → ready（承認待ちが届く前。時機により出ない）
	// → approval → ready（承認の直後。時機により出ない） → awaiting →
	// completed の順にだけ進む。
	if !mobileTestToolPartsSequence(statuses) {
		t.Errorf("the tools part went %v, want the recorded awaiting (if it arrives), approval, ready after the approval (if the runner has not taken it), awaiting and completed", statuses)
	}

	mobileTestStopHosts(t, stage.target)
	mobileTestNoHosts(t, stage.target)
}

// J5（8.1、5.1）: 接続が切れている間も、状態は unknown にならない。切れている
// ことは status の部品の connected で分かる。
func TestMobileToolPartsJ5Disconnected(t *testing.T) {
	at := time.Date(2026, 11, 16, 3, 21, 45, 0, time.UTC)
	// Connected is false, as in a snapshot of a connection that went away.
	snapshot := tui.Snapshot{
		Connected:  false,
		Operations: []operation.Operation{{ID: "op-a", Status: operation.StatusCompleted}},
		Entries: []tui.Entry{
			{Role: "agent", At: at, Sequence: 12, Calls: []tui.Receipt{
				{CallID: "call-a", Name: "Bash", Target: "go test ./...", Operations: []operation.ID{"op-a"}, Status: operation.StatusAwaiting},
				{CallID: "call-b", Name: "read", Target: "harness/stream.go", Operations: []operation.ID{"op-b"}, Status: operation.StatusAwaiting},
			}},
		},
	}
	parts := mobileParts(snapshot, permission.ModeSnapshot{})
	mobileTestViewCheckIDs(t, parts, []string{"t12.0", "status"})
	calls := mobileTestViewList(t, mobileTestViewPart(t, parts, "t12.0"), "calls")
	if len(calls) != 2 {
		t.Fatalf("calls = %+v, want two", calls)
	}
	// The operation of op-a is in the snapshot: the part is its latest state.
	first, ok := calls[0].(map[string]any)
	if !ok {
		t.Fatalf("the first call = %#v, want an object", calls[0])
	}
	if got, want := mobileTestViewString(t, first, "status"), string(operation.StatusCompleted); got != want {
		t.Errorf("during the lost connection: status = %q, want %q", got, want)
	}
	// op-b is not in the snapshot: the recorded status stays, still not unknown.
	second, ok := calls[1].(map[string]any)
	if !ok {
		t.Fatalf("the second call = %#v, want an object", calls[1])
	}
	if got, want := mobileTestViewString(t, second, "status"), string(operation.StatusAwaiting); got != want {
		t.Errorf("without its operation: status = %q, want %q", got, want)
	}
	// The lost connection is the status part's job.
	if got := mobileTestViewBool(t, mobileTestViewStatus(t, snapshot, permission.ModeSnapshot{}), "connected"); got {
		t.Errorf("the status part says connected, want the lost connection")
	}
}

// J6（8.1、5.1）: 利用者の操作（DispatchOperation）の部品も、同じ規則で状態が
// 変わる。その履歴の項目は、呼び出しの ID のない Receipt を1件持つ（4.1）。
func TestMobileToolPartsJ6UserOperation(t *testing.T) {
	at := time.Date(2026, 11, 16, 3, 21, 45, 0, time.UTC)
	// projection.go turns a DispatchOperation into this receipt: the tool name,
	// the operation ID, the recorded awaiting, and no call ID.
	entry := tui.Entry{Role: "agent", At: at, Sequence: 9, Calls: []tui.Receipt{
		{Name: "SubagentStart", Operations: []operation.ID{"op-child"}, Status: operation.StatusAwaiting},
	}}
	for _, probe := range []struct {
		what       string
		operations []operation.Operation
		pending    []permission.Pending
		want       string
		parts      []string
	}{
		{"while the operation is ready", []operation.Operation{{ID: "op-child", Status: operation.StatusReady}}, nil, string(operation.StatusReady), []string{"t9.0", "status"}},
		{"while it waits for an approval", []operation.Operation{{ID: "op-child", Status: operation.StatusAwaiting}}, []permission.Pending{{ID: "op-child", Tool: "SubagentStart"}}, string(mobileStatusApproval), []string{"t9.0", "status", "a.op-child"}},
		{"while it runs", []operation.Operation{{ID: "op-child", Status: operation.StatusAwaiting}}, nil, string(operation.StatusAwaiting), []string{"t9.0", "status"}},
		{"when it is done", []operation.Operation{{ID: "op-child", Status: operation.StatusCompleted}}, nil, string(operation.StatusCompleted), []string{"t9.0", "status"}},
	} {
		t.Run(probe.what, func(t *testing.T) {
			snapshot := tui.Snapshot{Connected: true, Entries: []tui.Entry{entry}, Operations: probe.operations}
			parts := mobileParts(snapshot, permission.ModeSnapshot{Pending: probe.pending})
			// The part keeps its ID, its place and its shape. The pending
			// approval adds its own card part after them (8.6).
			mobileTestViewCheckIDs(t, parts, probe.parts)
			calls := mobileTestViewList(t, mobileTestViewPart(t, parts, "t9.0"), "calls")
			if len(calls) != 1 {
				t.Fatalf("calls = %+v, want one", calls)
			}
			call, ok := calls[0].(map[string]any)
			if !ok {
				t.Fatalf("the call = %#v, want an object", calls[0])
			}
			if got := mobileTestViewString(t, call, "status"); got != probe.want {
				t.Errorf("status = %q, want %q", got, probe.want)
			}
			if got, want := mobileTestViewString(t, call, "name"), "SubagentStart"; got != want {
				t.Errorf("name = %q, want %q", got, want)
			}
			mobileTestViewAbsent(t, call, "target")
		})
	}
}
