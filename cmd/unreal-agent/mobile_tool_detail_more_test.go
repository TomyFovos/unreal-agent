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
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/mutation"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// The real Host of J17: one Bash whose output is known, one read of a file, and
// one edit whose diff is known. The three act on different files, so the order
// the Host runs them in does not change their blocks (5.4).
const (
	mobileTestToolDetailMoreCommand = "printf tool-detail-more"
	mobileTestToolDetailMoreOutput  = "tool-detail-more"

	mobileTestToolDetailMoreReadFile = "mobile-tool-detail-more-read.txt"
	mobileTestToolDetailMoreReadText = "read before\n"

	mobileTestToolDetailMoreEditFile   = "mobile-tool-detail-more-edit.txt"
	mobileTestToolDetailMoreEditBefore = "edit before\n"
	mobileTestToolDetailMoreEditOld    = "edit before"
	mobileTestToolDetailMoreEditNew    = "edit after"
	mobileTestToolDetailMoreEditDiff   = "-edit before\n+edit after"
)

// mobileTestToolDetailMoreStage is the real Host of J17: one model turn whose
// response holds a Bash, a read and an edit. The operator ceiling grants the
// tools, so no call waits for an approval.
type mobileTestToolDetailMoreStage struct {
	target    mobileTarget
	server    *mobileTestServer
	client    *gateway.Client
	id        string
	opened    host.View
	collected *mobileTestCollected
}

func mobileTestToolDetailMoreStart(t *testing.T) *mobileTestToolDetailMoreStage {
	t.Helper()
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	for path, content := range map[string]string{
		mobileTestToolDetailMoreReadFile: mobileTestToolDetailMoreReadText,
		mobileTestToolDetailMoreEditFile: mobileTestToolDetailMoreEditBefore,
	} {
		if err := os.WriteFile(filepath.Join(target.workspace, path), []byte(content), 0o600); err != nil {
			t.Fatalf("writing %s: %v", path, err)
		}
	}
	editArguments, err := json.Marshal(map[string]any{
		"path":     mobileTestToolDetailMoreEditFile,
		"expected": mutation.RevisionOf([]byte(mobileTestToolDetailMoreEditBefore)),
		"old_text": mobileTestToolDetailMoreEditOld,
		"new_text": mobileTestToolDetailMoreEditNew,
	})
	if err != nil {
		t.Fatalf("the edit arguments: %v", err)
	}
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var outputs []any
		if calls.Add(1) == 1 {
			outputs = []any{
				map[string]any{"type": "function_call", "id": "mobile-detail-more-bash", "call_id": "mobile-detail-more-bash", "name": "Bash", "arguments": fmt.Sprintf(`{"command":%q}`, mobileTestToolDetailMoreCommand)},
				map[string]any{"type": "function_call", "id": "mobile-detail-more-read", "call_id": "mobile-detail-more-read", "name": "read", "arguments": fmt.Sprintf(`{"path":%q}`, mobileTestToolDetailMoreReadFile)},
				map[string]any{"type": "function_call", "id": "mobile-detail-more-edit", "call_id": "mobile-detail-more-edit", "name": "edit", "arguments": string(editArguments)},
			}
		} else {
			outputs = []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "the tool detail more ran"}}}}
		}
		event, err := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"id": "mobile-detail-more-response", "status": "completed", "output": outputs}})
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", event)
	}))
	t.Cleanup(endpoint.Close)
	configuration := codexServeConfiguration(target.workspace, endpoint.URL)
	configuration.Permissions = permission.Config{Tools: []string{"read", "grep", "glob", "Bash", "edit"}, FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted}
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
	return &mobileTestToolDetailMoreStage{target: target, server: server, client: client, id: id, opened: opened, collected: collected}
}

// turn submits the input of J17 and waits for the turn's last response and for
// all three calls to settle, so the detail reads completed calls (5.2).
func (s *mobileTestToolDetailMoreStage) turn(t *testing.T) []mobileEvent {
	t.Helper()
	submitInteractive(t, s.client, s.opened, "mobile-detail-more-input", "Tool detail more input")
	s.collected.wait(t, "the end of the turn", func(events []mobileEvent) bool {
		for _, part := range mobileTestAdds(t, events, mobileKindMessage, "agent") {
			if strings.Contains(part.Text, "the tool detail more ran") {
				return true
			}
		}
		return false
	})
	// The display's snapshot lags the history: wait until the three calls
	// settled.
	return s.collected.wait(t, "the settled calls", func(events []mobileEvent) bool {
		for _, part := range mobileTestToolDetailParts(t, events) {
			if len(part.Calls) != 3 {
				continue
			}
			settled := true
			for _, call := range part.Calls {
				if call.Status != string(operation.StatusCompleted) {
					settled = false
				}
			}
			if settled {
				return true
			}
		}
		return false
	})
}

// mobileTestToolDetailMoreWant is the 5.3 body of one completed call of J17.
func mobileTestToolDetailMoreWant(name, target string, blocks ...mobileToolBlock) mobileTestToolDetailWire {
	return mobileTestToolDetailWire{Name: name, Target: target, Status: string(operation.StatusCompleted), Blocks: blocks}
}

// mobileTestToolDetailMoreCheck asserts one 200 body of J17 against 5.3.
func mobileTestToolDetailMoreCheck(t *testing.T, status int, body []byte, want mobileTestToolDetailWire) mobileTestToolDetailWire {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d (body %s)", status, http.StatusOK, body)
	}
	reply := mobileTestToolDetailRead(t, body)
	if reply.Name != want.Name {
		t.Errorf("name = %q, want %q", reply.Name, want.Name)
	}
	if reply.Target != want.Target {
		t.Errorf("target = %q, want %q", reply.Target, want.Target)
	}
	if reply.Status != want.Status {
		t.Errorf("status = %q, want %q", reply.Status, want.Status)
	}
	if _, ok := mobileTestToolDetailKeys(t, body)["reason"]; ok {
		t.Errorf("the completed call has a reason, want none (5.3): %s", body)
	}
	if !slices.Equal(reply.Blocks, want.Blocks) {
		t.Errorf("blocks = %+v, want %+v", reply.Blocks, want.Blocks)
	}
	return reply
}

// J17（8.1、5.2、5.3、5.4）: 本物の Host で Bash と read と edit を実行した後、
// GET tools が 5.3 の形で返る。Host を起動し直して再開した後も、同じ本文が
// 返る。再開後の状態は操作のスナップショットではなく記録から来る（5.2 の3）。
func TestMobileToolDetailJ17BashReadEditRestart(t *testing.T) {
	stage := mobileTestToolDetailMoreStart(t)
	events := stage.turn(t)
	part := mobileTestToolDetailPart(t, events, 3)
	for index, want := range []string{"Bash", "read", "edit"} {
		if got := part.Calls[index].Name; got != want {
			t.Fatalf("calls[%d].name = %q, want %q (5.2 の1)", index, got, want)
		}
	}

	want := []mobileTestToolDetailWire{
		mobileTestToolDetailMoreWant("Bash", mobileTestToolDetailMoreCommand,
			mobileToolBlock{Title: "コマンド", Kind: mobileToolBlockText, Text: mobileTestToolDetailMoreCommand},
			mobileToolBlock{Title: "出力", Kind: mobileToolBlockText, Text: mobileTestToolDetailMoreOutput},
		),
		mobileTestToolDetailMoreWant("read", mobileTestToolDetailMoreReadFile,
			mobileToolBlock{Title: "内容", Kind: mobileToolBlockText, Text: mobileTestToolDetailMoreReadText},
		),
		mobileTestToolDetailMoreWant("edit", mobileTestToolDetailMoreEditFile,
			mobileToolBlock{Title: "変更: " + mobileTestToolDetailMoreEditFile, Kind: mobileToolBlockDiff, Text: mobileTestToolDetailMoreEditDiff},
		),
	}
	before := make([]mobileTestToolDetailWire, len(want))
	for index := range want {
		status, body := mobileTestToolDetailGet(t, stage.server.server, stage.id, part.ID, fmt.Sprint(index))
		before[index] = mobileTestToolDetailMoreCheck(t, status, body, want[index])
	}

	// The Host is started again and the session resumes from its store.
	mobileTestStopHosts(t, stage.target)
	mobileTestOpenOK(t, stage.server, stage.id)

	for index := range want {
		status, body := mobileTestToolDetailGet(t, stage.server.server, stage.id, part.ID, fmt.Sprint(index))
		if status != http.StatusOK {
			t.Fatalf("after the restart: status = %d, want %d (body %s)", status, http.StatusOK, body)
		}
		reply := mobileTestToolDetailRead(t, body)
		if got, want := reply.Status, string(operation.StatusCompleted); got != want {
			t.Fatalf("after the restart: calls[%d].status = %q, want %q", index, got, want)
		}
		if _, ok := mobileTestToolDetailKeys(t, body)["reason"]; ok {
			t.Errorf("after the restart: calls[%d] has a reason, want none (5.3): %s", index, body)
		}
		if reply.Name != before[index].Name || reply.Target != before[index].Target {
			t.Errorf("after the restart: calls[%d] = %q/%q, want %q/%q", index, reply.Name, reply.Target, before[index].Name, before[index].Target)
		}
		if !slices.Equal(reply.Blocks, before[index].Blocks) {
			t.Errorf("after the restart: calls[%d].blocks = %+v, want %+v", index, reply.Blocks, before[index].Blocks)
		}
	}
}

// J18（8.1、5.4）: 承認した後、走っている Bash の詳細は、コマンドのブロックだけ
// で、出力のブロックがなく、状態は awaiting（Host では、走っている操作が awaiting）。
func TestMobileToolDetailJ18RunningBash(t *testing.T) {
	stage := mobileTestToolPartsStart(t)
	status, body := mobileTestApprovalPost(t, stage.server.server, stage.id, stage.operation, `{"allow":true}`)
	mobileTestApprovalNotice(t, status, body, mobileLevelInfo, mobileTestApprovalAllowed)
	events := mobileTestToolPartsWait(t, stage.collected, string(operation.StatusAwaiting))
	part := mobileTestToolDetailPart(t, events, 1)
	if got, want := part.Calls[0].Status, string(operation.StatusAwaiting); got != want {
		t.Fatalf("the display's call status = %q, want %q", got, want)
	}

	status, body = mobileTestToolDetailGet(t, stage.server.server, stage.id, part.ID, "0")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d (body %s)", status, http.StatusOK, body)
	}
	reply := mobileTestToolDetailRead(t, body)
	if got, want := reply.Name, "Bash"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	if got, want := reply.Target, mobileTestToolPartsCommand; got != want {
		t.Errorf("target = %q, want %q", got, want)
	}
	if got, want := reply.Status, string(operation.StatusAwaiting); got != want {
		t.Errorf("status = %q, want %q", got, want)
	}
	if _, ok := mobileTestToolDetailKeys(t, body)["reason"]; ok {
		t.Errorf("the running call has a reason, want none (5.3): %s", body)
	}
	want := []mobileToolBlock{{Title: "コマンド", Kind: mobileToolBlockText, Text: mobileTestToolPartsCommand}}
	if !slices.Equal(reply.Blocks, want) {
		t.Errorf("blocks = %+v, want only the command block %+v", reply.Blocks, want)
	}
}

// mobileTestToolDetailHistoryReader is the reader of the 5.2 tests: it answers
// InspectBefore with one view.
type mobileTestToolDetailHistoryReader struct {
	view host.View
}

func (r *mobileTestToolDetailHistoryReader) Inspect(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error) {
	return host.View{}, nil
}

func (r *mobileTestToolDetailHistoryReader) Subscribe(context.Context, session.ID, sessionstore.Sequence, int, int) (host.Subscription, error) {
	return host.Subscription{}, nil
}

func (r *mobileTestToolDetailHistoryReader) InspectBefore(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error) {
	return r.view, nil
}

// 5.2 の5と6: 操作と承認待ちは、InspectBefore が返した View から取る。記録は、
// 返った View にない操作を埋める。表示のスナップショットは使わない。
func TestMobileToolDetailInspectBeforeOperations(t *testing.T) {
	const arguments = `{"command":"sleep 60"}`
	shellOp := func(t *testing.T, result *operation.ShellResult, status operation.Status) operation.Operation {
		t.Helper()
		op := mobileTestToolsShell(t, result, false, false, "")
		op.ID = "op-a"
		op.Status = status
		return op
	}
	start := func(t *testing.T, record []operation.Operation, view host.View) *mobileTestInputFake {
		t.Helper()
		fake := mobileTestInputFakeSetup(t)
		view.History = host.HistoryPage{Items: []host.HistoryItem{{
			Sequence: 3,
			Kind:     sessionstore.ItemModelResponse,
			Data: sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{{
				Type: llm.ItemToolCall,
				Data: llm.ToolCall{CallID: "call-a", Name: "Bash", Arguments: arguments},
			}}}},
		}}}
		if record != nil {
			view.HistoryReceipts = []host.HistoryReceipt{{Status: sessionstore.ToolCallStatus{
				CallID:     "call-a",
				Operations: record,
			}}}
		}
		fake.view.reader = &mobileTestToolDetailHistoryReader{view: view}
		// The display's own snapshot holds other values; the detail follows the
		// view InspectBefore returned.
		fake.view.take = func() tui.Snapshot {
			return tui.Snapshot{
				Operations:  []operation.Operation{{ID: "op-a", Status: operation.StatusFailed}},
				Permissions: permission.ModeSnapshot{Pending: []permission.Pending{{ID: "op-other", Tool: "Bash"}}},
			}
		}
		return fake
	}
	command := mobileToolBlock{Title: "コマンド", Kind: mobileToolBlockText, Text: "sleep 60"}

	t.Run("the view's operation replaces the record's", func(t *testing.T) {
		fake := start(t,
			[]operation.Operation{shellOp(t, nil, operation.StatusReady)},
			host.View{Operations: []operation.Operation{shellOp(t, &operation.ShellResult{Out: "the view's output\n"}, operation.StatusCompleted)}},
		)
		status, body := mobileTestToolDetailGet(t, fake.server, fake.id, "t3.0", "0")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d (body %s)", status, http.StatusOK, body)
		}
		reply := mobileTestToolDetailRead(t, body)
		if got, want := reply.Status, string(operation.StatusCompleted); got != want {
			t.Errorf("status = %q, want %q", got, want)
		}
		want := []mobileToolBlock{command, {Title: "出力", Kind: mobileToolBlockText, Text: "the view's output\n"}}
		if !slices.Equal(reply.Blocks, want) {
			t.Errorf("blocks = %+v, want %+v", reply.Blocks, want)
		}
	})

	t.Run("the record's operation stays without the view's", func(t *testing.T) {
		fake := start(t,
			[]operation.Operation{shellOp(t, &operation.ShellResult{Out: "the record's output\n"}, operation.StatusCompleted)},
			host.View{},
		)
		status, body := mobileTestToolDetailGet(t, fake.server, fake.id, "t3.0", "0")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d (body %s)", status, http.StatusOK, body)
		}
		reply := mobileTestToolDetailRead(t, body)
		if got, want := reply.Status, string(operation.StatusCompleted); got != want {
			t.Errorf("status = %q, want %q", got, want)
		}
		want := []mobileToolBlock{command, {Title: "出力", Kind: mobileToolBlockText, Text: "the record's output\n"}}
		if !slices.Equal(reply.Blocks, want) {
			t.Errorf("blocks = %+v, want %+v", reply.Blocks, want)
		}
	})

	t.Run("the view's pending approval is approval", func(t *testing.T) {
		fake := start(t,
			[]operation.Operation{shellOp(t, nil, operation.StatusReady)},
			host.View{
				Operations:  []operation.Operation{shellOp(t, nil, operation.StatusReady)},
				Permissions: permission.ModeSnapshot{Pending: []permission.Pending{{ID: "op-a", Tool: "Bash"}}},
			},
		)
		status, body := mobileTestToolDetailGet(t, fake.server, fake.id, "t3.0", "0")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d (body %s)", status, http.StatusOK, body)
		}
		reply := mobileTestToolDetailRead(t, body)
		if got, want := reply.Status, string(mobileStatusApproval); got != want {
			t.Errorf("status = %q, want %q", got, want)
		}
		want := []mobileToolBlock{command}
		if !slices.Equal(reply.Blocks, want) {
			t.Errorf("blocks = %+v, want %+v", reply.Blocks, want)
		}
	})
}

// mobileTestToolDetailMoreFailReader is the reader of J20 whose history read
// fails, so the bridge answers 502 tool_failed.
type mobileTestToolDetailMoreFailReader struct {
	err       error
	inspected atomic.Int32
}

func (r *mobileTestToolDetailMoreFailReader) Inspect(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error) {
	return host.View{}, r.err
}

func (r *mobileTestToolDetailMoreFailReader) Subscribe(context.Context, session.ID, sessionstore.Sequence, int, int) (host.Subscription, error) {
	return host.Subscription{}, r.err
}

func (r *mobileTestToolDetailMoreFailReader) InspectBefore(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error) {
	r.inspected.Add(1)
	return host.View{}, r.err
}

// J20（8.1、5.6）: Host の失敗は 502 tool_failed。ほかの 400、404、409、405 は
// mobile_tool_detail_test.go が確かめている。
func TestMobileToolDetailJ20ToolFailed(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	reader := &mobileTestToolDetailMoreFailReader{err: errors.New("the history read failed")}
	fake.view.reader = reader

	status, body := mobileTestToolDetailGet(t, fake.server, fake.id, "t1.0", "0")
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d (body %s)", status, http.StatusBadGateway, body)
	}
	reply := mobileTestErrorBody(t, body)
	if reply["error"] != "tool_failed" {
		t.Errorf("error = %q, want %q", reply["error"], "tool_failed")
	}
	if got, want := reply["message"], "ツール実行の詳細を読み込めませんでした"; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
	if got, want := reader.inspected.Load(), int32(1); got != want {
		t.Errorf("the reader was asked %d times, want %d", got, want)
	}
}
