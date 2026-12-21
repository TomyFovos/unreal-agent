//go:build linux || darwin

package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// mobileOrchestrationTestEpoch is the fixed record time of the stand-in Host
// (5.2: times are canonically formatted, never elapsed values).
var mobileOrchestrationTestEpoch = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

// mobileOrchestrationTestRound is one update of 5.2 as the app decodes it.
type mobileOrchestrationTestRound struct {
	Agents []mobileOrchestrationTestAgent `json:"agents"`
	Order  []string                       `json:"order"`
	Loaded bool                           `json:"loaded"`
	Hidden int                            `json:"hidden"`
}

// mobileOrchestrationTestAgent is one agent of 5.2.
type mobileOrchestrationTestAgent struct {
	ID             string                             `json:"id"`
	Depth          int                                `json:"depth"`
	Status         string                             `json:"status"`
	Label          string                             `json:"label"`
	StartedAt      string                             `json:"startedAt"`
	EndedAt        string                             `json:"endedAt"`
	LastActivityAt string                             `json:"lastActivityAt"`
	Activity       string                             `json:"activity"`
	Operations     []mobileOrchestrationTestOperation `json:"operations"`
	Finish         *mobileOrchestrationFinish         `json:"finish"`
}

// mobileOrchestrationTestOperation is one operation of 5.2.
type mobileOrchestrationTestOperation struct {
	Name   string `json:"name"`
	Target string `json:"target"`
	Status string `json:"status"`
}

// ids is the agents of a round in the order it sent them.
func (r mobileOrchestrationTestRound) ids() []string {
	ids := make([]string, 0, len(r.Agents))
	for _, agent := range r.Agents {
		ids = append(ids, agent.ID)
	}
	return ids
}

// agent returns one agent of the round.
func (r mobileOrchestrationTestRound) agent(id string) (mobileOrchestrationTestAgent, bool) {
	for _, agent := range r.Agents {
		if agent.ID == id {
			return agent, true
		}
	}
	return mobileOrchestrationTestAgent{}, false
}

// is is whether the round carries the agent.
func (r mobileOrchestrationTestRound) is(id string) bool {
	_, ok := r.agent(id)
	return ok
}

// mobileOrchestrationTestSessionView is one Host view of the stand-in reader.
func mobileOrchestrationTestSessionView(id session.ID, generation string, revision uint64, running bool, operations []operation.Operation, items ...host.HistoryItem) host.View {
	var after sessionstore.Sequence
	if len(items) > 0 {
		after = items[len(items)-1].Sequence
	}
	return host.View{
		Session:    sessionstore.Snapshot{Session: session.Session{ID: id, CreatedAt: mobileOrchestrationTestEpoch}},
		Generation: generation,
		Revision:   revision,
		Running:    running,
		Operations: operations,
		History:    host.HistoryPage{Items: items, NextAfter: after},
	}
}

// mobileOrchestrationTestInput is one received input of a child.
func mobileOrchestrationTestInput(sequence sessionstore.Sequence, text string) host.HistoryItem {
	return host.HistoryItem{
		Sequence:   sequence,
		RecordedAt: mobileOrchestrationTestEpoch.Add(time.Duration(sequence) * time.Second),
		Kind:       sessionstore.ItemInput,
		Data:       inbox.Input{ID: inbox.ID(text), Kind: inbox.InputExternal, Payload: jsontext.Value(`"` + text + `"`)},
	}
}

// mobileOrchestrationTestStartSpec is the SubagentStart intent of one child.
func mobileOrchestrationTestStartSpec(t *testing.T, parent session.ID, dir, id string) operation.Spec {
	t.Helper()
	spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "start", ParentID: parent, Template: "default", Text: "inspect " + id, Configuration: &subagent.Template{Workspace: dir, Runtime: jsontext.Value("{}")}})
	if err != nil {
		t.Fatalf("subagent plan %s: %v", id, err)
	}
	return spec
}

// mobileOrchestrationTestStart is the SubagentStart operation of one child as
// a Host view carries it. The manager published the launch (Started), so the
// child is running rather than merely "starting".
func mobileOrchestrationTestStart(t *testing.T, parent session.ID, dir, id string) operation.Operation {
	t.Helper()
	spec := mobileOrchestrationTestStartSpec(t, parent, dir, id)
	op := operation.Operation{ID: operation.ID(id), Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusAwaiting, ToolName: "SubagentStart"}
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		t.Fatal(err)
	}
	state.Handle, err = json.Marshal(subagent.Handle{Version: 1, ParentID: parent, ChildID: subagent.ChildID(parent, op.ID), OperationID: op.ID, Started: true})
	if err != nil {
		t.Fatal(err)
	}
	step, err := operation.UpdateRemoteJob(op, state, operation.StatusAwaiting)
	if err != nil {
		t.Fatal(err)
	}
	return *step.Operation
}

// mobileOrchestrationTestReader is the Host stand-in of N8, N10 and N11 (7.1):
// it serves one view per session and remembers the position every read
// started from.
type mobileOrchestrationTestReader struct {
	mu    sync.Mutex
	views map[session.ID]host.View
	after map[session.ID][]sessionstore.Sequence
}

func newMobileOrchestrationTestReader() *mobileOrchestrationTestReader {
	return &mobileOrchestrationTestReader{views: map[session.ID]host.View{}, after: map[session.ID][]sessionstore.Sequence{}}
}

// set replaces the view of a session.
func (r *mobileOrchestrationTestReader) set(view host.View) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.views[view.Session.Session.ID] = view
}

// current is the view of a session as last set.
func (r *mobileOrchestrationTestReader) current(t *testing.T, id session.ID) host.View {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	view, ok := r.views[id]
	if !ok {
		t.Fatalf("no view of %s", id)
	}
	return view
}

// add appends one item to a session, the way the Host commits it.
func (r *mobileOrchestrationTestReader) add(t *testing.T, id session.ID, item host.HistoryItem) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	view, ok := r.views[id]
	if !ok {
		t.Fatalf("no view of %s", id)
	}
	view.History.Items = append(view.History.Items, item)
	view.History.NextAfter = item.Sequence
	view.Revision++
	r.views[id] = view
}

// reads is the positions the reads of a session started from, oldest first.
func (r *mobileOrchestrationTestReader) reads(id session.ID) []sessionstore.Sequence {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sessionstore.Sequence(nil), r.after[id]...)
}

// Inspect serves the page after a position and records the position.
func (r *mobileOrchestrationTestReader) Inspect(_ context.Context, id session.ID, after sessionstore.Sequence, _ int) (host.View, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	view, ok := r.views[id]
	if !ok {
		return host.View{}, fs.ErrNotExist
	}
	r.after[id] = append(r.after[id], after)
	page := host.HistoryPage{NextAfter: after}
	for _, item := range view.History.Items {
		if item.Sequence > after {
			page.Items = append(page.Items, item)
			page.NextAfter = item.Sequence
		}
	}
	view.History = page
	return view, nil
}

// InspectBefore serves a page before a position; the orchestration stream
// reads forward only.
func (r *mobileOrchestrationTestReader) InspectBefore(ctx context.Context, id session.ID, before sessionstore.Sequence, limit int) (host.View, error) {
	view, err := r.Inspect(ctx, id, sessionstore.BeforeFirst, limit)
	if err != nil {
		return host.View{}, err
	}
	items := make([]host.HistoryItem, 0, len(view.History.Items))
	for _, item := range view.History.Items {
		if item.Sequence < before {
			items = append(items, item)
		}
	}
	view.History.Items = items
	if len(items) > 0 {
		view.History.NextAfter = items[len(items)-1].Sequence
	}
	return view, nil
}

// Subscribe opens a parent subscription: the page after the position, then no
// further events (the stream tests change the stand-in Host by hand).
func (r *mobileOrchestrationTestReader) Subscribe(ctx context.Context, id session.ID, after sessionstore.Sequence, limit, _ int) (host.Subscription, error) {
	view, err := r.Inspect(ctx, id, after, limit)
	if err != nil {
		return host.Subscription{}, err
	}
	return host.Subscription{Initial: view, Cancel: func() {}}, nil
}

// mobileOrchestrationTestHost serves the scoped child reads of 5.4 through the
// extension action, like the Host's extension boundary (7.1).
type mobileOrchestrationTestHost struct {
	reader *mobileOrchestrationTestReader
}

func (h mobileOrchestrationTestHost) Extension(ctx context.Context, value jsontext.Value) (jsontext.Value, error) {
	var request struct {
		Action   string
		ParentID session.ID
		ID       session.ID
		After    sessionstore.Sequence
		Limit    int
	}
	if err := json.Unmarshal(value, &request); err != nil {
		return nil, err
	}
	if request.Action != "inspect" {
		return json.Marshal(struct{ Error string }{Error: "unsupported_action"})
	}
	view, err := h.reader.Inspect(ctx, request.ID, request.After, request.Limit)
	if err != nil {
		return json.Marshal(struct{ Error string }{Error: "not_found"})
	}
	return json.Marshal(struct{ View host.View }{View: view})
}

func (h mobileOrchestrationTestHost) Submit(context.Context, session.ID, string, inbox.Input) (host.Receipt, error) {
	return host.Receipt{}, errors.New("the orchestration stream test submits nothing")
}

func (h mobileOrchestrationTestHost) Open(context.Context, host.Mode, session.ID) (host.View, error) {
	return host.View{}, errors.New("the orchestration stream test opens nothing")
}

// mobileOrchestrationTestDisplay opens one display of a test bridge with its
// viewer client and serves it.
func mobileOrchestrationTestDisplay(t *testing.T, name session.ID, reader mobileReader, hostClient mobileHost, take func() tui.Snapshot) (*mobileBridge, *mobileView, *httptest.Server) {
	t.Helper()
	bridge := newMobileBridge(mobileTestHome(t), io.Discard)
	bridge.keepalive = time.Hour
	bridge.orchestration = 50 * time.Millisecond
	view := &mobileView{id: "test." + string(name), name: name, take: take, ctx: t.Context(), stopFunc: func() {}}
	view.reader = reader
	view.host = hostClient
	view.mobileNewViewer()
	bridge.mu.Lock()
	bridge.views[view.id] = view
	bridge.mu.Unlock()
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	t.Cleanup(bridge.close)
	return bridge, view, server
}

// mobileOrchestrationTestStream is one open connection: a pump reads its
// lines, so a wait can time out without losing one.
type mobileOrchestrationTestStream struct {
	lines chan string
	ended chan error
	close func()
}

// next is the next line of the connection. A line is ok; otherwise ended is
// the error that ended it, or nil when nothing arrived within the wait.
func (s *mobileOrchestrationTestStream) next(within time.Duration) (string, error, bool) {
	if within < 0 {
		within = 0
	}
	timer := time.NewTimer(within)
	defer timer.Stop()
	select {
	case line := <-s.lines:
		return line, nil, true
	case err := <-s.ended:
		return "", err, false
	case <-timer.C:
		return "", nil, false
	}
}

// mobileOrchestrationTestConnect opens the orchestration path of a session.
func mobileOrchestrationTestConnect(t *testing.T, server *httptest.Server, id string) *mobileOrchestrationTestStream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/sessions/"+id+"/orchestration", nil)
	if err != nil {
		cancel()
		t.Fatalf("request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		cancel()
		t.Fatalf("GET the orchestration: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		cancel()
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if contentType := response.Header.Get("Content-Type"); contentType != "text/event-stream" {
		t.Errorf("Content-Type = %q, want %q", contentType, "text/event-stream")
	}
	if cache := response.Header.Get("Cache-Control"); cache != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cache, "no-store")
	}
	stream := &mobileOrchestrationTestStream{lines: make(chan string, 256), ended: make(chan error, 1), close: func() {
		response.Body.Close()
		cancel()
	}}
	t.Cleanup(stream.close)
	go func() {
		reader := bufio.NewReader(response.Body)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				stream.ended <- err
				return
			}
			stream.lines <- line
		}
	}()
	return stream
}

// mobileOrchestrationTestEvent reads one event of 5.1, comment lines skipped.
func mobileOrchestrationTestEvent(t *testing.T, stream *mobileOrchestrationTestStream, within time.Duration) mobileEvent {
	t.Helper()
	deadline := time.Now().Add(within)
	var event mobileEvent
	for {
		line, ended, ok := stream.next(time.Until(deadline))
		if !ok {
			if ended != nil {
				t.Fatalf("the orchestration stream ended: %v", ended)
			}
			t.Fatalf("no orchestration event within %s", within)
		}
		if line == "\n" {
			if event.Event == "" && len(event.Data) == 0 {
				continue
			}
			return event
		}
		switch {
		case strings.HasPrefix(line, "event: "):
			event.Event = strings.TrimSuffix(strings.TrimPrefix(line, "event: "), "\n")
		case strings.HasPrefix(line, "data: "):
			event.Data = append(event.Data, strings.TrimSuffix(strings.TrimPrefix(line, "data: "), "\n")...)
		case strings.HasPrefix(line, "id: "):
			t.Errorf("orchestration update carries an id line %q, want none (5.1)", line)
		case strings.HasPrefix(line, ":"):
			// A comment line of 5.1.
		default:
			t.Fatalf("orchestration line %q is not an event field", line)
		}
	}
}

// mobileOrchestrationTestDecode is one update of 5.1 decoded and checked.
func mobileOrchestrationTestDecode(t *testing.T, event mobileEvent) mobileOrchestrationTestRound {
	t.Helper()
	if event.Event != "update" {
		t.Fatalf("event = %q, want %q", event.Event, "update")
	}
	if event.ID != "" {
		t.Fatalf("update carries id %q, want none", event.ID)
	}
	var body map[string]jsontext.Value
	if err := json.Unmarshal(event.Data, &body); err != nil {
		t.Fatalf("decode update %s: %v", event.Data, err)
	}
	for _, key := range []string{"agents", "order", "loaded", "hidden"} {
		if _, ok := body[key]; !ok {
			t.Errorf("update %s has no %q, want it always", event.Data, key)
		}
	}
	if len(body) != 4 {
		t.Errorf("update %s has %d keys, want 4", event.Data, len(body))
	}
	if agents := strings.TrimSpace(string(body["agents"])); !strings.HasPrefix(agents, "[") {
		t.Errorf("update agents = %s, want an array", agents)
	}
	var round mobileOrchestrationTestRound
	if err := json.Unmarshal(event.Data, &round); err != nil {
		t.Fatalf("decode update %s: %v", event.Data, err)
	}
	return round
}

// mobileOrchestrationTestUntil reads updates until one matches.
func mobileOrchestrationTestUntil(t *testing.T, stream *mobileOrchestrationTestStream, within time.Duration, match func(mobileOrchestrationTestRound) bool) mobileOrchestrationTestRound {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		round := mobileOrchestrationTestDecode(t, mobileOrchestrationTestEvent(t, stream, time.Until(deadline)))
		if match(round) {
			return round
		}
	}
}

// mobileOrchestrationTestQuiet requires no update for the wait.
func mobileOrchestrationTestQuiet(t *testing.T, stream *mobileOrchestrationTestStream, within time.Duration) {
	t.Helper()
	if line, ended, ok := stream.next(within); ok {
		t.Fatalf("line %q arrived while nothing changed, want no update (5.1)", line)
	} else if ended != nil {
		t.Fatalf("the orchestration stream ended while nothing changed: %v", ended)
	}
}

// mobileOrchestrationTestWait waits for a condition of the stand-in Host.
func mobileOrchestrationTestWait(within time.Duration, done func() bool) bool {
	deadline := time.Now().Add(within)
	for !done() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// N8: the opening update carries every agent, an unchanged round sends nothing,
// a changed child goes alone, and a new child comes with the new order (5.1,
// 5.2).
func TestMobileOrchestrationStreamSendsChangedAgents(t *testing.T) {
	const name = session.ID("parent-n8")
	dir := t.TempDir()
	reader := newMobileOrchestrationTestReader()
	start := mobileOrchestrationTestStart(t, name, dir, "start-a")
	first := subagent.ChildID(name, "start-a")
	reader.set(mobileOrchestrationTestSessionView(name, "parent-generation", 1, true, []operation.Operation{start}))
	reader.set(mobileOrchestrationTestSessionView(first, "child-a-generation", 1, true, nil))
	take := func() tui.Snapshot { return tui.Snapshot{ID: name, Connected: true, Running: true} }
	_, view, server := mobileOrchestrationTestDisplay(t, name, reader, mobileOrchestrationTestHost{reader: reader}, take)
	for _, id := range []session.ID{name, first} {
		if err := view.viewer.Refresh(t.Context(), id); err != nil {
			t.Fatalf("read %s before connecting: %v", id, err)
		}
	}

	stream := mobileOrchestrationTestConnect(t, server, view.id)
	opening := mobileOrchestrationTestDecode(t, mobileOrchestrationTestEvent(t, stream, 5*time.Second))
	if got, want := opening.ids(), []string{mobileOrchestrationMainID, string(first)}; !slices.Equal(got, want) {
		t.Errorf("opening agents = %v, want %v", got, want)
	}
	if want := []string{mobileOrchestrationMainID, string(first)}; !slices.Equal(opening.Order, want) {
		t.Errorf("opening order = %v, want %v", opening.Order, want)
	}
	if !opening.Loaded || opening.Hidden != 0 {
		t.Errorf("opening loaded = %v hidden = %d, want true and 0", opening.Loaded, opening.Hidden)
	}

	// Nothing changes: nothing is sent, though rounds keep being assembled.
	mobileOrchestrationTestQuiet(t, stream, 1500*time.Millisecond)

	// One child changes: that child alone goes, with the whole order and the
	// three parts that always go.
	reader.add(t, first, mobileOrchestrationTestInput(1, "three"))
	changed := mobileOrchestrationTestUntil(t, stream, 5*time.Second, func(round mobileOrchestrationTestRound) bool {
		agent, ok := round.agent(string(first))
		return ok && agent.Activity == "受信: three"
	})
	if got, want := changed.ids(), []string{string(first)}; !slices.Equal(got, want) {
		t.Errorf("changed agents = %v, want %v", got, want)
	}
	if want := []string{mobileOrchestrationMainID, string(first)}; !slices.Equal(changed.Order, want) {
		t.Errorf("changed order = %v, want %v", changed.Order, want)
	}
	if !changed.Loaded || changed.Hidden != 0 {
		t.Errorf("changed loaded = %v hidden = %d, want true and 0", changed.Loaded, changed.Hidden)
	}

	// A second child appears: it goes with the new order, and the unchanged
	// child stays unsent.
	startB := mobileOrchestrationTestStart(t, name, dir, "start-b")
	second := subagent.ChildID(name, "start-b")
	reader.set(mobileOrchestrationTestSessionView(second, "child-b-generation", 1, true, nil))
	reader.set(mobileOrchestrationTestSessionView(name, "parent-generation", 2, true, []operation.Operation{start, startB}))
	if err := view.viewer.Model.AppendPage(name, 0, reader.current(t, name)); err != nil {
		t.Fatalf("apply the parent's new child: %v", err)
	}
	added := mobileOrchestrationTestUntil(t, stream, 5*time.Second, func(round mobileOrchestrationTestRound) bool {
		return round.is(string(second))
	})
	if added.is(string(first)) {
		t.Errorf("new child update agents = %v, want no %s", added.ids(), first)
	}
	if want := []string{mobileOrchestrationMainID, string(first), string(second)}; !slices.Equal(added.Order, want) {
		t.Errorf("new child order = %v, want %v", added.Order, want)
	}
	if agent, _ := added.agent(string(second)); agent.Status != "running" {
		t.Errorf("new child status = %q, want %q", agent.Status, "running")
	}
}

// N9: a comment line every keepalive, and the refusals of 5.1: other methods
// are 405, an unopened display is 409 not_open, and a missing token is 401.
func TestMobileOrchestrationStreamKeepsAliveAndRefuses(t *testing.T) {
	const name = session.ID("parent-n9")
	reader := newMobileOrchestrationTestReader()
	reader.set(mobileOrchestrationTestSessionView(name, "parent-generation", 1, true, nil))
	take := func() tui.Snapshot { return tui.Snapshot{ID: name, Connected: true, Running: true} }
	bridge, view, server := mobileOrchestrationTestDisplay(t, name, reader, mobileOrchestrationTestHost{reader: reader}, take)
	bridge.keepalive = 30 * time.Millisecond

	stream := mobileOrchestrationTestConnect(t, server, view.id)
	mobileOrchestrationTestDecode(t, mobileOrchestrationTestEvent(t, stream, 5*time.Second))
	comments := 0
	deadline := time.Now().Add(5 * time.Second)
	for comments < 2 {
		line, ended, ok := stream.next(time.Until(deadline))
		if !ok {
			if ended != nil {
				t.Fatalf("the orchestration stream ended: %v", ended)
			}
			t.Fatalf("comment lines after %d, want 2 within %s", comments, 5*time.Second)
		}
		if line == ": keepalive\n" {
			comments++
		}
	}

	home := mobileTestHome(t)
	token, _ := mobileTestDevice(t, home)
	handler := newMobileHandler(home, io.Discard)
	const id = "r-0123456789abcdef.default"

	t.Run("wrong method", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, handler, http.MethodPost, "/sessions/"+id+"/orchestration", token)
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Errorf("status = %d, want %d", recorder.Code, http.StatusMethodNotAllowed)
		}
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if body["error"] != "method_not_allowed" || body["message"] != "この経路では GET だけを使えます" {
			t.Errorf("body = %#v, want method_not_allowed", body)
		}
	})

	t.Run("not opened", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, handler, http.MethodGet, "/sessions/"+id+"/orchestration", token)
		if recorder.Code != http.StatusConflict {
			t.Errorf("status = %d, want %d", recorder.Code, http.StatusConflict)
		}
		if cache := recorder.Header().Get("Cache-Control"); cache != "no-store" {
			t.Errorf("Cache-Control = %q, want %q", cache, "no-store")
		}
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if body["error"] != "not_open" || body["message"] != "先にセッションを開いてください" {
			t.Errorf("body = %#v, want not_open", body)
		}
	})

	t.Run("no token", func(t *testing.T) {
		recorder := mobileTestGuardRequest(t, handler, http.MethodGet, "/sessions/"+id+"/orchestration", "")
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
		}
		body := mobileTestErrorBody(t, recorder.Body.Bytes())
		if body["error"] != "unauthorized" {
			t.Errorf("error = %q, want %q", body["error"], "unauthorized")
		}
	})
}

// N10: children are read only while a connection is open, and reconnecting
// continues from the position the display reached (5.4).
func TestMobileOrchestrationStreamReadsChildrenWhileConnected(t *testing.T) {
	const name = session.ID("parent-n10")
	dir := t.TempDir()
	reader := newMobileOrchestrationTestReader()
	start := mobileOrchestrationTestStart(t, name, dir, "start")
	child := subagent.ChildID(name, "start")
	reader.set(mobileOrchestrationTestSessionView(name, "parent-generation", 1, true, []operation.Operation{start}))
	reader.set(mobileOrchestrationTestSessionView(child, "child-generation", 1, true, nil,
		mobileOrchestrationTestInput(1, "one"), mobileOrchestrationTestInput(2, "two")))
	take := func() tui.Snapshot { return tui.Snapshot{ID: name, Connected: true, Running: true} }
	_, view, server := mobileOrchestrationTestDisplay(t, name, reader, mobileOrchestrationTestHost{reader: reader}, take)
	for _, id := range []session.ID{name, child} {
		if err := view.viewer.Refresh(t.Context(), id); err != nil {
			t.Fatalf("read %s before connecting: %v", id, err)
		}
	}

	stream := mobileOrchestrationTestConnect(t, server, view.id)
	mobileOrchestrationTestDecode(t, mobileOrchestrationTestEvent(t, stream, 5*time.Second))
	reader.add(t, child, mobileOrchestrationTestInput(3, "three"))
	if !mobileOrchestrationTestWait(5*time.Second, func() bool { return slices.Contains(reader.reads(child), 3) }) {
		t.Fatalf("child reads = %v, want the connection to read on from 3", reader.reads(child))
	}

	// Closing the connection stops the child reads.
	stream.close()
	time.Sleep(time.Second)
	stopped := len(reader.reads(child))
	time.Sleep(1200 * time.Millisecond)
	if reads := reader.reads(child); len(reads) != stopped {
		t.Errorf("child reads = %v, want no read after the connection closed", reads[stopped:])
	}

	// Reconnecting continues where the display stopped.
	again := mobileOrchestrationTestConnect(t, server, view.id)
	mobileOrchestrationTestDecode(t, mobileOrchestrationTestEvent(t, again, 5*time.Second))
	if !mobileOrchestrationTestWait(5*time.Second, func() bool { return len(reader.reads(child)) > stopped }) {
		t.Fatalf("child reads = %v, want a read after reconnecting", reader.reads(child))
	}
	if reads := reader.reads(child)[stopped:]; reads[0] != 3 {
		t.Errorf("first child read after reconnecting = %v, want 3", reads)
	}
}

// N11: two connections both receive the updates, and one of them closing
// leaves the other running (5.1, 5.4).
func TestMobileOrchestrationStreamServesTwoConnections(t *testing.T) {
	const name = session.ID("parent-n11")
	dir := t.TempDir()
	reader := newMobileOrchestrationTestReader()
	start := mobileOrchestrationTestStart(t, name, dir, "start")
	child := subagent.ChildID(name, "start")
	reader.set(mobileOrchestrationTestSessionView(name, "parent-generation", 1, true, []operation.Operation{start}))
	reader.set(mobileOrchestrationTestSessionView(child, "child-generation", 1, true, nil))
	take := func() tui.Snapshot { return tui.Snapshot{ID: name, Connected: true, Running: true} }
	_, view, server := mobileOrchestrationTestDisplay(t, name, reader, mobileOrchestrationTestHost{reader: reader}, take)
	for _, id := range []session.ID{name, child} {
		if err := view.viewer.Refresh(t.Context(), id); err != nil {
			t.Fatalf("read %s before connecting: %v", id, err)
		}
	}

	first := mobileOrchestrationTestConnect(t, server, view.id)
	second := mobileOrchestrationTestConnect(t, server, view.id)
	for _, stream := range []*mobileOrchestrationTestStream{first, second} {
		opening := mobileOrchestrationTestDecode(t, mobileOrchestrationTestEvent(t, stream, 5*time.Second))
		if !opening.is(string(child)) {
			t.Errorf("opening agents = %v, want %s", opening.ids(), child)
		}
	}

	reader.add(t, child, mobileOrchestrationTestInput(1, "three"))
	for _, stream := range []*mobileOrchestrationTestStream{first, second} {
		round := mobileOrchestrationTestUntil(t, stream, 5*time.Second, func(round mobileOrchestrationTestRound) bool {
			agent, ok := round.agent(string(child))
			return ok && agent.Activity == "受信: three"
		})
		if want := []string{mobileOrchestrationMainID, string(child)}; !slices.Equal(round.Order, want) {
			t.Errorf("changed order = %v, want %v", round.Order, want)
		}
	}

	// One connection ends; the other keeps receiving.
	second.close()
	reader.add(t, child, mobileOrchestrationTestInput(2, "four"))
	round := mobileOrchestrationTestUntil(t, first, 5*time.Second, func(round mobileOrchestrationTestRound) bool {
		agent, ok := round.agent(string(child))
		return ok && agent.Activity == "受信: four"
	})
	if !round.is(string(child)) {
		t.Errorf("last agents = %v, want %s", round.ids(), child)
	}
}

// N12: the connections end when the bridge ends (5.1).
func TestMobileOrchestrationStreamEndsWithBridge(t *testing.T) {
	const name = session.ID("parent-n12")
	reader := newMobileOrchestrationTestReader()
	reader.set(mobileOrchestrationTestSessionView(name, "parent-generation", 1, true, nil))
	take := func() tui.Snapshot { return tui.Snapshot{ID: name, Connected: true, Running: true} }
	bridge, view, server := mobileOrchestrationTestDisplay(t, name, reader, mobileOrchestrationTestHost{reader: reader}, take)
	stream := mobileOrchestrationTestConnect(t, server, view.id)
	mobileOrchestrationTestDecode(t, mobileOrchestrationTestEvent(t, stream, 5*time.Second))

	bridge.close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		line, ended, ok := stream.next(time.Until(deadline))
		if !ok {
			if ended == nil {
				t.Fatal("the orchestration stream did not end with the bridge")
			}
			return
		}
		_ = line
	}
}

// N13: a real Host delivers a running child, then the child's finish report
// (8.3). No child process and no model run.
func TestMobileOrchestrationStreamRealHost(t *testing.T) {
	// Keep the socket path under macOS's 104-byte Unix socket limit.
	dir, err := os.MkdirTemp("/tmp", "ua-mob-")
	if err != nil {
		t.Fatalf("temporary directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("private directory: %v", err)
	}
	owner := mobileOrchestrationTestOwner(t, dir)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	parent, err := owner.Create(ctx, host.Options{ID: "parent", Lifecycle: "interactive", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatalf("create the parent: %v", err)
	}
	start := mobileOrchestrationTestStartSpec(t, parent.ID, dir, "start")
	if _, err = parent.SubmitOperation(ctx, parent.Generation, "start-request", "start", "SubagentStart", start); err != nil {
		t.Fatalf("submit SubagentStart: %v", err)
	}
	childID := subagent.ChildID(parent.ID, "start")
	config := subagent.ChildConfig{Version: 1, ParentID: parent.ID, ChildID: childID, OperationID: "start", SessionDirectory: dir, Workspace: dir, Runtime: jsontext.Value("{}"), ReadyID: "ready:start", Task: "inspect task", Policy: permission.Config{Tools: []string{"Finish"}}}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("encode the child configuration: %v", err)
	}
	child, err := owner.Create(ctx, host.Options{ID: childID, Lifecycle: "child", Configuration: encoded, Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatalf("create the child: %v", err)
	}

	socket := filepath.Join(dir, "host.sock")
	serverCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- gateway.ListenAndServe(serverCtx, socket, gateway.Config{Host: owner, Extension: viewer.NewExtensionHandler(owner, dir)})
	}()
	defer func() {
		stop()
		<-done
	}()
	local := gateway.NewClient(socket)
	defer local.Close()
	ready := false
	deadline := time.Now().Add(10 * time.Second)
	for !ready && time.Now().Before(deadline) {
		if _, err = local.Inspect(ctx, parent.ID, 0, 1); err == nil {
			ready = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("the gateway never became ready: %v", err)
	}

	take := func() tui.Snapshot { return tui.Snapshot{ID: parent.ID, Connected: true, Running: true} }
	_, view, server := mobileOrchestrationTestDisplay(t, parent.ID, local, local, take)
	stream := mobileOrchestrationTestConnect(t, server, view.id)
	running := mobileOrchestrationTestUntil(t, stream, 20*time.Second, func(round mobileOrchestrationTestRound) bool {
		agent, ok := round.agent(string(childID))
		return ok && agent.Status == "running"
	})
	if want := []string{mobileOrchestrationMainID, string(childID)}; !slices.Equal(running.Order, want) {
		t.Errorf("running order = %v, want %v", running.Order, want)
	}

	finish := operation.Spec{Type: "finish", Version: 1, State: jsontext.Value("{}")}
	if _, err = child.SubmitOperation(ctx, child.Generation, "finish-request", "finish", "Finish", finish); err != nil {
		t.Fatalf("submit Finish: %v", err)
	}
	mobileOrchestrationTestUntil(t, stream, 20*time.Second, func(round mobileOrchestrationTestRound) bool {
		agent, ok := round.agent(string(childID))
		return ok && slices.ContainsFunc(agent.Operations, func(op mobileOrchestrationTestOperation) bool { return op.Name == "Finish" })
	})
	result := sessionstore.FinishResult{Status: "completed", Summary: "inspection done", ChangedFiles: []string{"notes/a.md"}, Tests: []string{"go test ./..."}, Blockers: []string{}}
	deadline = time.Now().Add(10 * time.Second)
	for {
		err = child.CommitFinish(ctx, "finish", result)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("commit the finish report: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	finished := mobileOrchestrationTestUntil(t, stream, 20*time.Second, func(round mobileOrchestrationTestRound) bool {
		agent, ok := round.agent(string(childID))
		return ok && agent.Status == "done" && agent.Finish != nil
	})
	agent, _ := finished.agent(string(childID))
	if agent.Finish.Summary != "inspection done" {
		t.Errorf("finish summary = %q, want %q", agent.Finish.Summary, "inspection done")
	}
	if !slices.Equal(agent.Finish.ChangedFiles, []string{"notes/a.md"}) {
		t.Errorf("finish changedFiles = %v, want %v", agent.Finish.ChangedFiles, []string{"notes/a.md"})
	}
	if !slices.Equal(agent.Finish.Tests, []string{"go test ./..."}) {
		t.Errorf("finish tests = %v, want %v", agent.Finish.Tests, []string{"go test ./..."})
	}
	if agent.EndedAt == "" {
		t.Error("finished agent has no endedAt, want the report time")
	}
}

// mobileOrchestrationTestOwner is the Host of N13: its sessions build no child
// process and no model.
func mobileOrchestrationTestOwner(t *testing.T, dir string) *host.Host {
	t.Helper()
	owner, err := host.New(t.Context(), host.Config{Directory: dir, Build: func(context.Context, session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: mobileOrchestrationTestLLM{}, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: newMobileOrchestrationTestOperations()}, nil
	}})
	if err != nil {
		t.Fatalf("new Host: %v", err)
	}
	t.Cleanup(func() { owner.Close() })
	return owner
}

// mobileOrchestrationTestLLM fails the session if a model is ever called.
type mobileOrchestrationTestLLM struct{}

func (mobileOrchestrationTestLLM) Respond(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
	return llm.Response{}, errors.New("the orchestration stream test runs no model")
}

// mobileOrchestrationTestOperations holds every operation of N13 as awaiting.
type mobileOrchestrationTestOperations struct {
	updates chan operation.Operation
}

func newMobileOrchestrationTestOperations() *mobileOrchestrationTestOperations {
	return &mobileOrchestrationTestOperations{updates: make(chan operation.Operation, 16)}
}

func (m *mobileOrchestrationTestOperations) Add(operation.Operation) error { return nil }

func (m *mobileOrchestrationTestOperations) Cancel(operation.ID, string) error { return nil }

func (m *mobileOrchestrationTestOperations) Updates() <-chan operation.Operation {
	return m.updates
}
