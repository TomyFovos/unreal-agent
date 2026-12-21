//go:build darwin

package main

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// mobileNotifyFake is the fake reader of 7.1: one session's view, its history
// served page by page as Inspect serves it.
type mobileNotifyFake struct {
	mu         sync.Mutex
	state      string
	name       string
	items      []host.HistoryItem
	generation string
	pending    []permission.Pending
	running    bool
	failure    error
	page       int
	progress   *host.Progress
	calls      []sessionstore.Sequence
}

func mobileNotifyNewFake(t *testing.T, b *mobileBridge, name string, items ...host.HistoryItem) *mobileNotifyFake {
	t.Helper()
	known := mobileTestKnownFolder(t, b.home, name, name, time.Now())
	return mobileNotifyFakeAt(folderID(known.Folder), name, items...)
}

// mobileNotifyFakeAt is a fake whose session is already in the ledger.
func mobileNotifyFakeAt(state, name string, items ...host.HistoryItem) *mobileNotifyFake {
	return &mobileNotifyFake{state: state, name: name, items: items, generation: "generation-1", running: true}
}

// Inspect serves the page after the cursor, up to limit items or the fake's
// own page size, whichever is smaller.
func (f *mobileNotifyFake) Inspect(_ context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, after)
	if f.failure != nil {
		return host.View{}, f.failure
	}
	if id != session.ID(f.name) {
		return host.View{}, fmt.Errorf("fake: inspected %q, want %q", id, f.name)
	}
	view := host.View{
		Generation:  f.generation,
		Running:     f.running,
		Progress:    f.progress,
		Permissions: permission.ModeSnapshot{Pending: append([]permission.Pending(nil), f.pending...)},
	}
	if !f.running {
		return view, nil
	}
	if int(after) > len(f.items) {
		return host.View{}, fmt.Errorf("fake: history cursor %d is beyond %d items", after, len(f.items))
	}
	size := limit
	if f.page > 0 && f.page < size {
		size = f.page
	}
	end := int(after) + size
	if end > len(f.items) {
		end = len(f.items)
	}
	view.History = host.HistoryPage{
		Items:     append([]host.HistoryItem(nil), f.items[after:end]...),
		NextAfter: sessionstore.Sequence(end),
		More:      end < len(f.items),
	}
	return view, nil
}

func (f *mobileNotifyFake) session() mobileSession {
	return mobileSession{state: f.state, name: f.name, workspace: "/work", instance: "default"}
}

func (f *mobileNotifyFake) add(items ...host.HistoryItem) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = append(f.items, items...)
}

func (f *mobileNotifyFake) setPending(ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending = make([]permission.Pending, 0, len(ids))
	for _, id := range ids {
		f.pending = append(f.pending, permission.Pending{ID: id})
	}
}

func (f *mobileNotifyFake) setGeneration(generation string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.generation = generation
}

func (f *mobileNotifyFake) setRunning(running bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = running
}

func (f *mobileNotifyFake) setFailure(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failure = err
}

func (f *mobileNotifyFake) setProgress(progress *host.Progress) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.progress = progress
}

func (f *mobileNotifyFake) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *mobileNotifyFake) sawAfter(after sessionstore.Sequence) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if call == after {
			return true
		}
	}
	return false
}

// mobileNotifyFailReader fails every read; it backs a socket no fake owns.
type mobileNotifyFailReader struct{ err error }

func (r mobileNotifyFailReader) Inspect(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error) {
	return host.View{}, r.err
}

// mobileNotifyBridge is a bridge whose home is a temporary directory (7.1).
func mobileNotifyBridge(t *testing.T) *mobileBridge {
	t.Helper()
	home := mobileTestHome(t)
	mobileTestFolderHome(t, home)
	b := newMobileBridge(home, io.Discard)
	b.getenv = mobileTestEnvironment(home)
	t.Cleanup(b.close)
	return b
}

// mobileNotifyStart starts one watch over fakes with a poll short enough for
// a test.
func mobileNotifyStart(t *testing.T, b *mobileBridge, fakes ...*mobileNotifyFake) <-chan mobileNotifyEvent {
	t.Helper()
	readers := make(map[string]mobileNotifyReader, len(fakes))
	sessions := make([]mobileSession, 0, len(fakes))
	for _, fake := range fakes {
		target, err := mobileFindTarget(t.Context(), b.getenv, fake.state, fake.name)
		if err != nil {
			t.Fatalf("mobileFindTarget(%s, %s): %v", fake.state, fake.name, err)
		}
		readers[target.socket] = fake
		sessions = append(sessions, fake.session())
	}
	n := newMobileNotifier(b)
	n.poll = 5 * time.Millisecond
	n.list = func(context.Context) ([]mobileSession, error) { return sessions, nil }
	n.reader = func(socket string) mobileNotifyReader {
		reader, ok := readers[socket]
		if !ok {
			return mobileNotifyFailReader{fmt.Errorf("no fake reads %q", socket)}
		}
		return reader
	}
	events, release := n.acquire()
	t.Cleanup(release)
	return events
}

// mobileNotifyWait waits for a condition the watch reaches on its own.
func mobileNotifyWait(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if done() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// mobileNotifyWaitAfter waits until the watch has read from a position, which
// is after it learned the history that ends there.
func mobileNotifyWaitAfter(t *testing.T, fake *mobileNotifyFake, after sessionstore.Sequence) {
	t.Helper()
	mobileNotifyWait(t, fmt.Sprintf("an Inspect after %d", after), func() bool { return fake.sawAfter(after) })
}

// mobileNotifyNext takes the next event.
func mobileNotifyNext(t *testing.T, events <-chan mobileNotifyEvent) mobileNotifyEvent {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("no event within 2s")
		return mobileNotifyEvent{}
	}
}

// mobileNotifyWant checks the next events, in order.
func mobileNotifyWant(t *testing.T, events <-chan mobileNotifyEvent, want ...mobileNotifyEvent) {
	t.Helper()
	for _, expected := range want {
		if event := mobileNotifyNext(t, events); event != expected {
			t.Fatalf("event = %+v, want %+v", event, expected)
		}
	}
}

// mobileNotifyNone checks that no event waits now.
func mobileNotifyNone(t *testing.T, events <-chan mobileNotifyEvent) {
	t.Helper()
	select {
	case event := <-events:
		t.Fatalf("event = %+v, want none", event)
	default:
	}
}

// mobileNotifySettle waits for polls later than a change to finish, so every
// event the change causes would already wait in the channel.
func mobileNotifySettle(t *testing.T, fake *mobileNotifyFake) {
	t.Helper()
	start := fake.callCount()
	mobileNotifyWait(t, "the polls after a change", func() bool { return fake.callCount() >= start+3 })
}

// mobileNotifyQuiet checks that the change caused no event.
func mobileNotifyQuiet(t *testing.T, fake *mobileNotifyFake, events <-chan mobileNotifyEvent) {
	t.Helper()
	mobileNotifySettle(t, fake)
	mobileNotifyNone(t, events)
}

func mobileNotifyItem(sequence int, kind sessionstore.ItemKind, data any) host.HistoryItem {
	return host.HistoryItem{Sequence: sessionstore.Sequence(sequence), Kind: kind, Data: data}
}

// mobileNotifyMessage is one model response with an assistant's words and no
// tool call.
func mobileNotifyMessage(sequence int, text string) host.HistoryItem {
	return mobileNotifyItem(sequence, sessionstore.ItemModelResponse, sessionstore.ModelResponse{
		TurnID: session.TurnID(fmt.Sprintf("turn-%d", sequence)),
		Response: llm.Response{Output: []llm.Item{{
			Type: llm.ItemMessage,
			Data: llm.Message{Role: llm.RoleAssistant, Text: text},
		}}},
	})
}

// mobileNotifyToolMessage is one model response that calls a tool.
func mobileNotifyToolMessage(sequence int, text string) host.HistoryItem {
	return mobileNotifyItem(sequence, sessionstore.ItemModelResponse, sessionstore.ModelResponse{
		TurnID: session.TurnID(fmt.Sprintf("turn-%d", sequence)),
		Response: llm.Response{Output: []llm.Item{
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: text}},
			{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "call-1", Name: "shell", Arguments: "{}"}},
		}},
	})
}

// mobileNotifyFailure is one failed model response with no tool call.
func mobileNotifyFailure(sequence int) host.HistoryItem {
	return mobileNotifyItem(sequence, sessionstore.ItemModelResponse, sessionstore.ModelResponse{
		TurnID:   session.TurnID(fmt.Sprintf("turn-%d", sequence)),
		Response: llm.Response{Failure: &llm.Failure{Code: "provider", Message: "failed"}},
	})
}

// mobileNotifyInput is one input item; a peer input starts background work and
// the user's input ends it.
func mobileNotifyInput(sequence int, kind inbox.InputKind) host.HistoryItem {
	id := fmt.Sprintf("input-%d", sequence)
	payload := jsontext.Value(`"利用者の入力"`)
	if kind == inbox.InputPeer {
		id = fmt.Sprintf("peer-%d", sequence)
		payload = jsontext.Value(`{"Version":1,"Sender":"child","Target":"parent","Handle":"child","Kind":"message","Text":"working"}`)
	}
	return mobileNotifyItem(sequence, sessionstore.ItemInput, inbox.Input{ID: inbox.ID(id), Kind: kind, Payload: payload})
}

// N1: a session seen for the first time says nothing, though its history has
// a response and an approval waits.
func TestMobileNotifyFirstSightIsSilent(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputExternal), mobileNotifyMessage(2, "done"))
	fake.setPending("operation-1")
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 2)
	mobileNotifyQuiet(t, fake, events)
}

// N2: one more model response without a tool call is one turn.
func TestMobileNotifyTurnAfterNewResponse(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputExternal))
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 1)
	fake.add(mobileNotifyMessage(2, "done"))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(fake.state, fake.name)})
	mobileNotifyQuiet(t, fake, events)
}

// N3: tool calls, other kinds of items and progress say nothing.
func TestMobileNotifyIgnoresToolCallsAndOtherItems(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputExternal))
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 1)
	fake.add(
		mobileNotifyToolMessage(2, "working"),
		mobileNotifyItem(3, sessionstore.ItemTurn, session.Turn{ID: "turn-2"}),
		mobileNotifyItem(4, sessionstore.ItemToolCallStatus, sessionstore.ToolCallStatus{TurnID: "turn-2", CallID: "call-1"}),
	)
	fake.setProgress(&host.Progress{Text: "まだ書いている途中"})
	mobileNotifyQuiet(t, fake, events)
	fake.add(mobileNotifyMessage(5, "done"))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(fake.state, fake.name)})
	mobileNotifyQuiet(t, fake, events)
}

// N4: a failed response with no tool call is one turn.
func TestMobileNotifyFailureResponse(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputExternal))
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 1)
	fake.add(mobileNotifyFailure(2))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(fake.state, fake.name)})
	mobileNotifyQuiet(t, fake, events)
}

// N5: an approval says something the first time only; two new ones say two.
func TestMobileNotifyApprovalsAppearOnce(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputExternal))
	fake.setPending("operation-1")
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 1)
	fake.setPending("operation-1")
	mobileNotifyQuiet(t, fake, events)
	want := mobileNotifyEvent{Kind: mobileNotifyApproval, Session: mobileSessionID(fake.state, fake.name)}
	fake.setPending("operation-1", "operation-2")
	mobileNotifyWant(t, events, want)
	mobileNotifyQuiet(t, fake, events)
	fake.setPending("operation-1", "operation-2", "operation-3", "operation-4")
	mobileNotifyWant(t, events, want, want)
	mobileNotifyQuiet(t, fake, events)
}

// N6: a session the Host cannot be read from, or let go, is forgotten; when
// it runs again it is a first sight and says nothing.
func TestMobileNotifyForgetsUnreadableAndStoppedSessions(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputExternal))
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 1)
	fake.setFailure(errors.New("no Host at this socket"))
	mobileNotifySettle(t, fake)
	fake.setFailure(nil)
	fake.add(mobileNotifyMessage(2, "seen again"))
	mobileNotifyWaitAfter(t, fake, 2)
	mobileNotifyNone(t, events)
	fake.add(mobileNotifyMessage(3, "after the first sight"))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(fake.state, fake.name)})
	mobileNotifyQuiet(t, fake, events)
	fake.setRunning(false)
	mobileNotifySettle(t, fake)
	fake.setRunning(true)
	fake.add(mobileNotifyMessage(4, "seen once more"))
	mobileNotifyWaitAfter(t, fake, 4)
	mobileNotifyNone(t, events)
	fake.add(mobileNotifyMessage(5, "after that"))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(fake.state, fake.name)})
	mobileNotifyQuiet(t, fake, events)
}

// N7: a changed Generation is a Host that started again: nothing rings and
// the watch learns the new history from the start.
func TestMobileNotifyGenerationRestartsSilently(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputExternal))
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 1)
	fake.setGeneration("generation-2")
	fake.add(mobileNotifyMessage(2, "while the Host started"))
	fake.setPending("operation-1")
	mobileNotifyWaitAfter(t, fake, 2)
	mobileNotifyNone(t, events)
	fake.add(mobileNotifyMessage(3, "after the new first sight"))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(fake.state, fake.name)})
	mobileNotifyQuiet(t, fake, events)
}

// N8: one round reads the pages it has left and catches every response.
func TestMobileNotifyReadsRemainingPages(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat",
		mobileNotifyInput(1, inbox.InputExternal),
		mobileNotifyItem(2, sessionstore.ItemTurn, session.Turn{ID: "turn-1"}),
		mobileNotifyMessage(3, "the first"),
	)
	fake.page = 2
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 3)
	fake.add(mobileNotifyMessage(4, "a"), mobileNotifyMessage(5, "b"), mobileNotifyMessage(6, "c"))
	want := mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(fake.state, fake.name)}
	mobileNotifyWant(t, events, want, want, want)
	if !fake.sawAfter(5) {
		t.Fatal("the watch did not continue with the page after 5")
	}
	mobileNotifyQuiet(t, fake, events)
}

// N9: one session's failed Inspect does not stop the others.
func TestMobileNotifyOneFailureKeepsOthers(t *testing.T) {
	b := mobileNotifyBridge(t)
	bad := mobileNotifyNewFake(t, b, "bad", mobileNotifyInput(1, inbox.InputExternal))
	bad.setFailure(errors.New("no Host at this socket"))
	good := mobileNotifyNewFake(t, b, "good", mobileNotifyInput(1, inbox.InputExternal))
	events := mobileNotifyStart(t, b, bad, good)
	mobileNotifyWaitAfter(t, good, 1)
	if bad.callCount() == 0 {
		t.Fatal("the failing session was not read")
	}
	good.add(mobileNotifyMessage(2, "done"))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(good.state, good.name)})
	mobileNotifyQuiet(t, good, events)
	if bad.callCount() == 0 {
		t.Fatal("the failing session stopped being read")
	}
}

// N13: the watch reads with Inspect only: it never starts a Host and never
// resumes a session.
func TestMobileNotifyNeverStartsHostOrResumes(t *testing.T) {
	b := mobileNotifyBridge(t)
	var started atomic.Int64
	b.binary = func(string) (string, []string, error) {
		started.Add(1)
		return "", nil, errors.New("the watch must not start a Host")
	}
	fake := mobileNotifyNewFake(t, b, "chat")
	n := newMobileNotifier(b)
	n.poll = 5 * time.Millisecond
	n.list = func(context.Context) ([]mobileSession, error) {
		return []mobileSession{fake.session()}, nil
	}
	events, release := n.acquire()
	t.Cleanup(release)
	target, err := mobileFindTarget(t.Context(), b.getenv, fake.state, fake.name)
	if err != nil {
		t.Fatalf("mobileFindTarget(%s, %s): %v", fake.state, fake.name, err)
	}
	socket := target.socket
	if _, err := os.Stat(socket); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the fake socket exists: %v", err)
	}
	mobileNotifyWait(t, "the read of the session", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.clients[socket] != nil
	})
	// More than one round with the real reader on a socket nobody listens on.
	time.Sleep(50 * time.Millisecond)
	mobileNotifyNone(t, events)
	if started.Load() != 0 {
		t.Fatalf("the watch started a Host %d times", started.Load())
	}
	if _, err := os.Stat(socket); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the watch made a socket: %v", err)
	}
}

// N14: inside background work only a report to a human or a failure is a turn;
// the user's input brings the ordinary turns back.
func TestMobileNotifyBackgroundReportsOnlyForHumans(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputPeer), mobileNotifyMessage(2, "working"))
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 2)
	want := mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(fake.state, fake.name)}
	fake.add(mobileNotifyMessage(3, "still working"))
	mobileNotifyQuiet(t, fake, events)
	fake.add(mobileNotifyFailure(4))
	mobileNotifyWant(t, events, want)
	fake.add(mobileNotifyMessage(5, "【報告】終わりました"))
	mobileNotifyWant(t, events, want)
	fake.add(mobileNotifyInput(6, inbox.InputExternal), mobileNotifyMessage(7, "foreground"))
	mobileNotifyWant(t, events, want)
	fake.add(mobileNotifyInput(8, inbox.InputPeer), mobileNotifyMessage(9, "background again"))
	mobileNotifyQuiet(t, fake, events)
	fake.add(mobileNotifyMessage(10, "【要確認】このままでよいですか"))
	mobileNotifyWant(t, events, want)
	mobileNotifyQuiet(t, fake, events)
}

// N14: a session first seen inside background work is treated the same.
func TestMobileNotifyFirstSightInsideBackground(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputPeer), mobileNotifyMessage(2, "working"))
	events := mobileNotifyStart(t, b, fake)
	mobileNotifyWaitAfter(t, fake, 2)
	fake.add(mobileNotifyMessage(3, "still working"))
	mobileNotifyQuiet(t, fake, events)
	fake.add(mobileNotifyMessage(4, "【報告】終わりました"))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(fake.state, fake.name)})
}

// The watch reads the socket mobileFindTarget gives it, for a session of the
// default folder and for one of folders/<ID>.
func TestMobileNotifyReadsMobileFindTargetSocket(t *testing.T) {
	home := mobileTestHome(t)
	workspace, state := mobileTestFolderHome(t, home)
	when := time.Date(2026, 11, 15, 3, 0, 0, 0, time.UTC)
	known := mobileTestKnownFolder(t, home, "second", "folder-chat", when.Add(time.Minute))
	mobileTestSession(t, state, "default-chat", when)
	b := newMobileBridge(home, io.Discard)
	b.getenv = mobileTestEnvironment(home)
	t.Cleanup(b.close)

	defaultFake := mobileNotifyFakeAt(folderID(workspace), "default-chat", mobileNotifyInput(1, inbox.InputExternal))
	folderFake := mobileNotifyFakeAt(folderID(known.Folder), "folder-chat", mobileNotifyInput(1, inbox.InputExternal))
	defaultTarget, err := mobileFindTarget(t.Context(), b.getenv, defaultFake.state, defaultFake.name)
	if err != nil {
		t.Fatalf("mobileFindTarget default folder: %v", err)
	}
	folderTarget, err := mobileFindTarget(t.Context(), b.getenv, folderFake.state, folderFake.name)
	if err != nil {
		t.Fatalf("mobileFindTarget folders/<ID>: %v", err)
	}
	if defaultTarget.socket == folderTarget.socket {
		t.Fatalf("both sessions resolve to socket %q", defaultTarget.socket)
	}
	readers := map[string]mobileNotifyReader{
		defaultTarget.socket: defaultFake,
		folderTarget.socket:  folderFake,
	}
	var mu sync.Mutex
	seen := map[string]int{}
	n := newMobileNotifier(b)
	n.poll = 5 * time.Millisecond
	n.reader = func(socket string) mobileNotifyReader {
		mu.Lock()
		seen[socket]++
		mu.Unlock()
		if reader, ok := readers[socket]; ok {
			return reader
		}
		return mobileNotifyFailReader{fmt.Errorf("no fake reads %q", socket)}
	}
	events, release := n.acquire()
	t.Cleanup(release)
	mobileNotifyWaitAfter(t, defaultFake, 1)
	mobileNotifyWaitAfter(t, folderFake, 1)
	mu.Lock()
	for socket := range seen {
		if socket != defaultTarget.socket && socket != folderTarget.socket {
			t.Errorf("the watch read %q, want the sockets of mobileFindTarget", socket)
		}
	}
	mu.Unlock()
	folderFake.add(mobileNotifyMessage(2, "done"))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(folderFake.state, folderFake.name)})
	defaultFake.add(mobileNotifyMessage(2, "done"))
	mobileNotifyWant(t, events, mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(defaultFake.state, defaultFake.name)})
}
