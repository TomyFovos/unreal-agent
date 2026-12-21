//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// mobileTestExportReply is one part of a 4.5 reply as this file reads it.
type mobileTestExportReply struct {
	Kind      string   `json:"kind"`
	Level     string   `json:"level"`
	Text      string   `json:"text"`
	Title     string   `json:"title"`
	Retry     bool     `json:"retry"`
	Picker    string   `json:"picker"`
	Hint      string   `json:"hint"`
	Options   []string `json:"options"`
	Selection int      `json:"selection"`
	Back      bool     `json:"back"`
	Error     string   `json:"error"`
	Message   string   `json:"message"`
}

// mobileTestExportMessage is one message part of the display, decoded (8.1).
type mobileTestExportMessage struct {
	id, role, text string
}

// mobileTestExportSecret is a response the export must not hand out (8.1).
const mobileTestExportSecret = "-----BEGIN PRIVATE KEY-----\nsynthetic-export-value\n-----END PRIVATE KEY-----"

// mobileTestExportEndpoint answers one Codex Responses turn per call with the
// next text and keeps answering the last one (13.1).
func mobileTestExportEndpoint(t *testing.T, texts ...string) *httptest.Server {
	t.Helper()
	if len(texts) == 0 {
		t.Fatal("the endpoint needs one response")
	}
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text := texts[min(int(calls.Add(1))-1, len(texts)-1)]
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":%s}]}]}}\n\n", mobileTestExportString(t, text))
	}))
	t.Cleanup(endpoint.Close)
	return endpoint
}

// mobileTestExportString encodes one string as a JSON value.
func mobileTestExportString(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding %q: %v", value, err)
	}
	return string(encoded)
}

// mobileTestExportHost prepares a real Host with this test's model texts and a
// bridge with the session open and its display caught up (13.1). With no text
// the endpoint of mobileTestHostSetup answers.
func mobileTestExportHost(t *testing.T, texts ...string) (mobileTarget, *mobileTestServer, string) {
	t.Helper()
	home, target := mobileTestShortTarget(t, "default")
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	if len(texts) > 0 {
		endpoint := mobileTestExportEndpoint(t, texts...)
		mobileTestRuntimeConfig(t, target, codexServeConfiguration(target.workspace, endpoint.URL))
	}
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}
	server := mobileTestServe(t, home)
	id := mobileSessionID(target.state, target.name)
	mobileTestOpenOK(t, server, id)
	// 7.1: the commands use the display's generation, so wait until it caught up.
	mobileTestInputWaitGeneration(t, server.bridge, id, mobileTestInspect(t, target, target.name).Generation)
	return target, server, id
}

// mobileTestExportReader reads the history the bridge reads, as the TUI does.
func mobileTestExportReader(t *testing.T, target mobileTarget) *gateway.Client {
	t.Helper()
	client := gateway.NewClient(target.socket)
	t.Cleanup(func() { client.Close() })
	return client
}

// mobileTestExportChat sends one chat and waits until the display holds the
// response of its turn (7.3).
func mobileTestExportChat(t *testing.T, server *mobileTestServer, id, inputID, text string, responses int) string {
	t.Helper()
	status, body := mobileTestInputSend(t, server.server, id, mobileTestInputBody(t, inputID, text))
	part := mobileTestExportPartOf(t, status, body)
	if part.Kind != mobilePartSent {
		t.Fatalf("chat %q = %+v, want a sent part", text, part)
	}
	_, reply := mobileTestExportAwait(t, server, id, "agent", responses)
	return reply
}

// mobileTestExportAwait waits until the display holds count messages of the
// role and returns the last one's part ID and text (7.3, 8.1).
func mobileTestExportAwait(t *testing.T, server *mobileTestServer, id, role string, count int) (string, string) {
	t.Helper()
	view := server.bridge.view(id)
	if view == nil {
		t.Fatalf("session %s is not open", id)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		seen := 0
		partID, text := "", ""
		for _, message := range mobileTestExportMessages(t, view) {
			if message.role != role {
				continue
			}
			seen, partID, text = seen+1, message.id, message.text
		}
		if seen >= count {
			return partID, text
		}
		if time.Now().After(deadline) {
			t.Fatalf("the display of %s shows %d messages of %q, want %d", id, seen, role, count)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// mobileTestExportMessages decodes the message parts of the display (8.1).
func mobileTestExportMessages(t *testing.T, view *mobileView) []mobileTestExportMessage {
	t.Helper()
	parts, _, _ := view.state()
	messages := make([]mobileTestExportMessage, 0, len(parts))
	for _, part := range parts {
		if part.Kind != mobileKindMessage {
			continue
		}
		var data mobileMessageData
		if err := json.Unmarshal(part.Data, &data); err != nil {
			t.Fatalf("message part %s data %s: %v", part.ID, part.Data, err)
		}
		messages = append(messages, mobileTestExportMessage{id: part.ID, role: data.Role, text: data.Text})
	}
	return messages
}

// mobileTestExportOne returns the display's only message of a role.
func mobileTestExportOne(t *testing.T, view *mobileView, role string) mobileTestExportMessage {
	t.Helper()
	var found []mobileTestExportMessage
	for _, message := range mobileTestExportMessages(t, view) {
		if message.role == role {
			found = append(found, message)
		}
	}
	if len(found) != 1 {
		t.Fatalf("the display shows %d messages of %q, want 1: %+v", len(found), role, found)
	}
	return found[0]
}

// mobileTestExportPartOf decodes one 4.5 part of a 200 reply.
func mobileTestExportPartOf(t *testing.T, status int, body []byte) mobileTestExportReply {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("reply = %d %s, want 200", status, body)
	}
	var part mobileTestExportReply
	if err := json.Unmarshal(body, &part); err != nil {
		t.Fatalf("reply body %q: %v", body, err)
	}
	return part
}

// mobileTestExportCommand sends one command line through POST /input (4.1).
func mobileTestExportCommand(t *testing.T, server *httptest.Server, id, inputID, line string) mobileTestExportReply {
	t.Helper()
	status, body := mobileTestInputSend(t, server, id, mobileTestInputBody(t, inputID, line))
	return mobileTestExportPartOf(t, status, body)
}

// mobileTestExportShare asserts one share part of 4.5.
func mobileTestExportShare(t *testing.T, part mobileTestExportReply, title string) string {
	t.Helper()
	if part.Kind != mobilePartShare || part.Title != title || part.Text == "" {
		t.Fatalf("part = %+v, want a share titled %q with a text", part, title)
	}
	return part.Text
}

// mobileTestExportClipboard asserts one clipboard part of 4.5.
func mobileTestExportClipboard(t *testing.T, part mobileTestExportReply) string {
	t.Helper()
	if part.Kind != mobilePartClipboard || part.Text == "" {
		t.Fatalf("part = %+v, want a clipboard with a text", part)
	}
	return part.Text
}

// mobileTestExportSame asserts a built text equals what the TUI's own function
// builds from the same history. The live display may still be catching up, so
// it retries until the two agree. Only the export time is dropped: each side
// stamps its own second (8.1).
func mobileTestExportSame(t *testing.T, view *mobileView, got string, build func(context.Context, sessionstore.Sequence) (string, error)) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		want, err := build(t.Context(), view.take().After)
		if err == nil && mobileTestExportStable(got) == mobileTestExportStable(want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("export text = %q, want %q (build error %v)", got, want, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// mobileTestExportStable drops the export time line, the only line two builds
// of one conversation disagree on (8.1).
func mobileTestExportStable(text string) string {
	lines := make([]string, 0, strings.Count(text, "\n")+1)
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "Exported: ") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// mobileTestExportGet sends GET /sessions/{id}/export without a part (8.1).
func mobileTestExportGet(t *testing.T, server *httptest.Server, id string) (int, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/sessions/"+id+"/export", nil)
	if err != nil {
		t.Fatalf("GET export: %v", err)
	}
	return mobileTestExportDo(t, request)
}

// mobileTestExportPart sends GET /sessions/{id}/export?part= (8.1).
func mobileTestExportPart(t *testing.T, server *httptest.Server, id, partID string) (int, []byte) {
	t.Helper()
	address := server.URL + "/sessions/" + id + "/export?part=" + partID
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
	if err != nil {
		t.Fatalf("GET export?part=%s: %v", partID, err)
	}
	return mobileTestExportDo(t, request)
}

// mobileTestExportDo sends one request to the bridge and reads its reply.
func mobileTestExportDo(t *testing.T, request *http.Request) (int, []byte) {
	t.Helper()
	client := &http.Client{Timeout: 60 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", request.Method, request.URL, err)
	}
	defer response.Body.Close()
	body := make([]byte, 0, 512)
	buffer := make([]byte, 512)
	for {
		n, readErr := response.Body.Read(buffer)
		body = append(body, buffer[:n]...)
		if readErr != nil {
			break
		}
	}
	return response.StatusCode, body
}

// mobileTestExportTextOf decodes the body of 8.1.
func mobileTestExportTextOf(t *testing.T, status int, body []byte) string {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("export = %d %s, want 200", status, body)
	}
	var reply mobileExportReply
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("export body %q: %v", body, err)
	}
	return reply.Text
}

// mobileTestExportFailure asserts one failure of 3章 and returns its body.
func mobileTestExportFailure(t *testing.T, status int, body []byte, want int, code string) mobileTestExportReply {
	t.Helper()
	if status != want {
		t.Fatalf("export = %d %s, want %d %s", status, body, want, code)
	}
	var part mobileTestExportReply
	if err := json.Unmarshal(body, &part); err != nil {
		t.Fatalf("export body %q: %v", body, err)
	}
	if part.Error != code || part.Message == "" {
		t.Errorf("export failure = %q (%s), want %q with a message", part.Error, part.Message, code)
	}
	return part
}

// mobileTestExportIDs lists the part IDs of a display (8.1).
func mobileTestExportIDs(view *mobileView) []string {
	parts, _, _ := view.state()
	ids := make([]string, 0, len(parts))
	for _, part := range parts {
		ids = append(ids, part.ID)
	}
	return ids
}

// I19（14.3）: /export last と /export all の本文は、TUI の同じ関数が同じ履歴から
// 作る本文と同じ（7.3、8.2）。
func TestMobileExportI19LastAndAll(t *testing.T) {
	target, server, id := mobileTestExportHost(t)
	mobileTestExportChat(t, server, id, "export-i19", "こんにちは", 1)
	view := server.bridge.view(id)
	if view == nil {
		t.Fatalf("session %s is not open", id)
	}
	reader := mobileTestExportReader(t, target)
	last := mobileTestExportCommand(t, server.server, id, "export-i19-last", "/export last")
	lastText := mobileTestExportShare(t, last, "最新の応答")
	if !strings.Contains(lastText, "mobile host response") {
		t.Errorf("/export last text = %q, want the model's response", lastText)
	}
	mobileTestExportSame(t, view, lastText, func(ctx context.Context, through sessionstore.Sequence) (string, error) {
		return tui.LastResponseText(ctx, reader, session.ID(target.name), through)
	})
	all := mobileTestExportCommand(t, server.server, id, "export-i19-all", "/export all")
	allText := mobileTestExportShare(t, all, "会話全体")
	if !strings.Contains(allText, "こんにちは") || !strings.Contains(allText, "mobile host response") {
		t.Errorf("/export all text = %q, want the question and the response", allText)
	}
	mobileTestExportSame(t, view, allText, func(ctx context.Context, through sessionstore.Sequence) (string, error) {
		return tui.ConversationText(ctx, reader, session.ID(target.name), through)
	})
}

// I20（14.3）: /export pick の選択肢は新しい順で、選ぶとその応答の本文（7.3、8.2）。
func TestMobileExportI20Pick(t *testing.T) {
	target, server, id := mobileTestExportHost(t, "最初の応答", "二つ目の応答")
	reader := mobileTestExportReader(t, target)
	empty := mobileTestExportCommand(t, server.server, id, "export-i20-a", "/export pick")
	if empty.Kind != mobilePartPicker || empty.Title != "応答を選ぶ" || len(empty.Options) != 0 || empty.Hint != "共有できる応答がありません" {
		t.Fatalf("/export pick without a response = %+v, want an empty picker with the hint of 7.3", empty)
	}
	mobileTestExportChat(t, server, id, "export-i20-1", "一つ目", 1)
	one := mobileTestExportCommand(t, server.server, id, "export-i20-b", "/export pick")
	if want := []string{"ターン 1  最初の応答"}; !slices.Equal(one.Options, want) {
		t.Fatalf("/export pick options = %q, want %q", one.Options, want)
	}
	if one.Kind != mobilePartPicker || one.Title != "応答を選ぶ" || one.Selection != 0 || one.Back {
		t.Fatalf("/export pick = %+v, want a picker of 6.2", one)
	}
	mobileTestExportChat(t, server, id, "export-i20-2", "二つ目", 2)
	both := mobileTestExportCommand(t, server.server, id, "export-i20-c", "/export pick")
	if want := []string{"ターン 2  二つ目の応答", "ターン 1  最初の応答"}; !slices.Equal(both.Options, want) {
		t.Fatalf("/export pick options = %q, want the newest first %q", both.Options, want)
	}
	agentID, _ := mobileTestExportAwait(t, server, id, "agent", 2)
	body := fmt.Sprintf(`{"picker":%s,"choice":0,"back":false}`, mobileTestExportString(t, both.Picker))
	status, encoded := mobileTestInputCall(t, server.server, http.MethodPost, "pick", id, body)
	picked := mobileTestExportPartOf(t, status, encoded)
	pickedText := mobileTestExportShare(t, picked, "ターン 2")
	// 8.2: the end of the history is the picked response itself.
	_, sequence, _, ok := mobileHistoryKey(agentID)
	if !ok {
		t.Fatalf("the picked response has no history position: %q", agentID)
	}
	want, err := tui.LastResponseText(t.Context(), reader, session.ID(target.name), sessionstore.Sequence(sequence))
	if err != nil {
		t.Fatalf("LastResponseText(%s @ %d): %v", target.name, sequence, err)
	}
	if pickedText != want {
		t.Errorf("picked text = %q, want %q", pickedText, want)
	}
}

// I21（14.3）: /copy last と /copy all は clipboard の部品で、本文は 7.3 と同じ（7.4）。
func TestMobileExportI21Copy(t *testing.T) {
	target, server, id := mobileTestExportHost(t)
	mobileTestExportChat(t, server, id, "export-i21", "こんにちは", 1)
	view := server.bridge.view(id)
	if view == nil {
		t.Fatalf("session %s is not open", id)
	}
	reader := mobileTestExportReader(t, target)
	last := mobileTestExportClipboard(t, mobileTestExportCommand(t, server.server, id, "export-i21-last", "/copy last"))
	if !strings.Contains(last, "mobile host response") {
		t.Errorf("/copy last text = %q, want the model's response", last)
	}
	mobileTestExportSame(t, view, last, func(ctx context.Context, through sessionstore.Sequence) (string, error) {
		return tui.LastResponseText(ctx, reader, session.ID(target.name), through)
	})
	all := mobileTestExportClipboard(t, mobileTestExportCommand(t, server.server, id, "export-i21-all", "/copy all"))
	if !strings.Contains(all, "こんにちは") || !strings.Contains(all, "mobile host response") {
		t.Errorf("/copy all text = %q, want the question and the response", all)
	}
	mobileTestExportSame(t, view, all, func(ctx context.Context, through sessionstore.Sequence) (string, error) {
		return tui.ConversationText(ctx, reader, session.ID(target.name), through)
	})
}

// I22（14.3）: export?part= は you に入力の文、agent に応答の本文を返し、ほかの
// 部品は not_exportable の 409 にする（8.1、8.2）。
func TestMobileExportI22Parts(t *testing.T) {
	target, server, id := mobileTestExportHost(t)
	mobileTestExportChat(t, server, id, "export-i22", "テストを流して", 1)
	view := server.bridge.view(id)
	if view == nil {
		t.Fatalf("session %s is not open", id)
	}
	you := mobileTestExportOne(t, view, "you")
	status, body := mobileTestExportPart(t, server.server, id, you.id)
	if got := mobileTestExportTextOf(t, status, body); got != "テストを流して" {
		t.Errorf("export?part=%s = %q, want the text of that input", you.id, got)
	}
	agent := mobileTestExportOne(t, view, "agent")
	status, body = mobileTestExportPart(t, server.server, id, agent.id)
	agentText := mobileTestExportTextOf(t, status, body)
	_, sequence, _, ok := mobileHistoryKey(agent.id)
	if !ok {
		t.Fatalf("the response has no history position: %q", agent.id)
	}
	reader := mobileTestExportReader(t, target)
	// 8.2: every message of the response up to its position.
	want, err := tui.LastResponseText(t.Context(), reader, session.ID(target.name), sessionstore.Sequence(sequence))
	if err != nil {
		t.Fatalf("LastResponseText(%s @ %d): %v", target.name, sequence, err)
	}
	if agentText != want || agentText != agent.text {
		t.Errorf("export?part=%s = %q, want the body of that response %q", agent.id, agentText, want)
	}
	// 8.1: the parts of a host and of tools have no text of their own.
	fakeID := mobileSessionID("r-0123456789abcdef", "default")
	entries := []tui.Entry{
		{Role: "you", Text: "こんにちは", Sequence: 1},
		{Role: "host", Text: "ホストの記録", Sequence: 2},
		{Role: "agent", Text: "道具を使う", Sequence: 3, Calls: []tui.Receipt{{Name: "read", Target: "main.go"}}},
	}
	fakeView, _ := mobileTestStreamView(t, fakeID, "0123456789abcdef", mobileTestSnapshot(entries...))
	fake := mobileTestStreamBridge(t, fakeID, fakeView)
	if ids := mobileTestExportIDs(fakeView); !slices.Contains(ids, "m2.0") || !slices.Contains(ids, "t3.0") {
		t.Fatalf("the display holds %q, want the parts of 8.1", ids)
	}
	for _, partID := range []string{"m2.0", "t3.0", "status"} {
		status, body = mobileTestExportPart(t, fake, fakeID, partID)
		failure := mobileTestExportFailure(t, status, body, http.StatusConflict, "not_exportable")
		if failure.Message != "この発言は共有もコピーもできません" {
			t.Errorf("export?part=%s message = %q, want the wording of 8.1", partID, failure.Message)
		}
	}
	// 8.1: a part the display does not hold is an invalid part.
	for _, partID := range []string{"m9.0", "t9.0", "m1", "m1.x", "9.0", "bogus"} {
		status, body = mobileTestExportPart(t, fake, fakeID, partID)
		mobileTestExportFailure(t, status, body, http.StatusBadRequest, "invalid_part")
	}
	status, body = mobileTestExportGet(t, fake, fakeID)
	mobileTestExportFailure(t, status, body, http.StatusBadRequest, "invalid_part")
	status, body = mobileTestInputCall(t, fake, http.MethodPost, "export", fakeID, "")
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("POST export = %d %s, want 405", status, body)
	}
	var refusal mobileErrorReply
	if err := json.Unmarshal(body, &refusal); err != nil {
		t.Fatalf("POST export body %q: %v", body, err)
	}
	if refusal.Error != "method_not_allowed" || refusal.Message != "この経路では GET だけを使えます" {
		t.Errorf("POST export = %q %q, want the wording of 8.1", refusal.Error, refusal.Message)
	}
}

// I23（14.3）: 秘匿情報を含む応答は export?part= でも通知でも渡さない（8.1、8.3）。
func TestMobileExportI23Secret(t *testing.T) {
	_, server, id := mobileTestExportHost(t, mobileTestExportSecret)
	mobileTestExportChat(t, server, id, "export-i23", "こんにちは", 1)
	view := server.bridge.view(id)
	if view == nil {
		t.Fatalf("session %s is not open", id)
	}
	agent := mobileTestExportOne(t, view, "agent")
	if !strings.Contains(agent.text, "BEGIN PRIVATE KEY") {
		t.Fatalf("the display does not hold the model's response: %q", agent.text)
	}
	status, body := mobileTestExportPart(t, server.server, id, agent.id)
	mobileTestExportFailure(t, status, body, http.StatusConflict, "not_exportable")
	// 8.3: the commands keep the wording of the protection.
	for _, test := range []struct{ inputID, line string }{
		{"export-i23-last", "/export last"},
		{"export-i23-copy", "/copy last"},
	} {
		notice := mobileTestExportCommand(t, server.server, id, test.inputID, test.line)
		if notice.Kind != mobilePartNotice || notice.Level != mobileLevelWarning || notice.Text != "この応答は共有もコピーもできません" {
			t.Errorf("%s = %+v, want the warning of 8.3", test.line, notice)
		}
	}
	// The question itself is not protected, so it stays exportable.
	you := mobileTestExportOne(t, view, "you")
	status, body = mobileTestExportPart(t, server.server, id, you.id)
	if got := mobileTestExportTextOf(t, status, body); got != "こんにちは" {
		t.Errorf("export?part=%s = %q, want the text of that input", you.id, got)
	}
}

// 7.3 と 7.4: 引数のない /export と /copy は、コマンドのピッカーを開く（6.4）。
func TestMobileExportRootPickers(t *testing.T) {
	fake := mobileTestInputFakeSetup(t)
	export := mobileTestExportCommand(t, fake.server, fake.id, "export-root", "/export")
	if export.Kind != mobilePartPicker || export.Title != "Markdown で共有" || export.Selection != 0 || export.Back || export.Hint != "" {
		t.Fatalf("/export = %+v, want the command picker of 6.4", export)
	}
	if want := []string{"最新の応答", "会話全体", "応答を選ぶ…"}; !slices.Equal(export.Options, want) {
		t.Errorf("/export options = %q, want %q", export.Options, want)
	}
	copied := mobileTestExportCommand(t, fake.server, fake.id, "copy-root", "/copy")
	if copied.Kind != mobilePartPicker || copied.Title != "コピー" || copied.Selection != 0 || copied.Back {
		t.Fatalf("/copy = %+v, want the command picker of 6.4", copied)
	}
	if want := []string{"最新の応答", "会話全体"}; !slices.Equal(copied.Options, want) {
		t.Errorf("/copy options = %q, want %q", copied.Options, want)
	}
	if submits, opens := fake.host.calls(); len(submits) != 0 || len(opens) != 0 {
		t.Errorf("the Host got %d submits and %d opens, want none", len(submits), len(opens))
	}
}

// 8.3: 本文を作れなかったときの文言。
func TestMobileExportFailureText(t *testing.T) {
	cases := []struct {
		code, text string
	}{
		{"no_conversation", "共有できる会話がありません"},
		{"no_responses", "共有できる会話がありません"},
		{"response_not_exportable", "この応答は共有もコピーもできません"},
		{"response_unavailable", "この応答は共有もコピーもできません"},
		{"history_unavailable", "履歴を読めませんでした。もう一度試してください"},
		{"something_else", "共有の本文を作れませんでした"},
	}
	for _, test := range cases {
		if got := mobileExportFailureText(&tui.ExportError{Code: test.code}); got != test.text {
			t.Errorf("failure text of %q = %q, want %q", test.code, got, test.text)
		}
	}
	if got := mobileExportFailureText(fmt.Errorf("connection lost")); got != "共有の本文を作れませんでした" {
		t.Errorf("failure text of a plain error = %q, want the last row of 8.3", got)
	}
}
