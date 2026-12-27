//go:build linux || darwin

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// mobileAPNsTestGuardServer serves the bridge behind the device guard and
// returns one paired device token for SSE connections.
func mobileAPNsTestGuardServer(t *testing.T, h *mobileAPNsTestHome) (*httptest.Server, string) {
	t.Helper()
	token, _ := mobileTestDevice(t, h.path)
	server := httptest.NewServer(mobileGuard{auth: h.auth, bridge: h.bridge, output: h.output})
	t.Cleanup(server.Close)
	return server, token
}

// mobileAPNsTestRun returns the notifier's current watch run.
func mobileAPNsTestRun(n *mobileNotifier) *mobileNotifyRun {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.run
}

// mobileAPNsTestNoRequestFor fails when a request arrives within wait.
func mobileAPNsTestNoRequestFor(t *testing.T, requests <-chan mobileAPNsTestRequest, wait time.Duration) {
	t.Helper()
	select {
	case request := <-requests:
		t.Fatalf("unexpected APNs request: %+v", request)
	case <-time.After(wait):
	}
}

// mobileAPNsTestPackageGoroutines returns the stack blocks of goroutines
// running methods of the sender or the notifier.
func mobileAPNsTestPackageGoroutines() []string {
	size := 1 << 16
	for {
		buf := make([]byte, size)
		n := runtime.Stack(buf, true)
		if n == len(buf) {
			size *= 2
			continue
		}
		var found []string
		for _, block := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(block, "(*mobileAPNs).") || strings.Contains(block, "(*mobileNotifier).") {
				found = append(found, block)
			}
		}
		return found
	}
}

// mobileAPNsTestWaitNoPackageGoroutines waits for every sender and notifier
// goroutine of the package to end.
func mobileAPNsTestWaitNoPackageGoroutines(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(mobileAPNsTestPatience)
	for {
		found := mobileAPNsTestPackageGoroutines()
		if len(found) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines of this package remain after close:\n%s", strings.Join(found, "\n\n"))
		}
		time.Sleep(time.Millisecond)
	}
}

// mobileAPNsTestClosePromptly closes the bridge and fails when it does not
// return well before the 10 s limit of a request in flight.
func mobileAPNsTestClosePromptly(t *testing.T, b *mobileBridge) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		b.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("bridge.close did not return within 5s")
	}
}

// mobileAPNsTestCloseSender closes a sender and fails when it does not return
// in the same time.
func mobileAPNsTestCloseSender(t *testing.T, a *mobileAPNs) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		a.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sender's close did not return within 5s")
	}
}

// mobileAPNsTestLockReleased checks that apns.lock can be taken again.
func mobileAPNsTestLockReleased(t *testing.T, home string) {
	t.Helper()
	lock, err := mobileLockAPNs(home)
	if err != nil {
		t.Fatalf("apns.lock after close: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("closing the checked apns.lock: %v", err)
	}
}

// mobileAPNsTestInspectBlockReader blocks Inspect until its context ends.
type mobileAPNsTestInspectBlockReader struct {
	mu       sync.Mutex
	calls    int
	deadline bool
	lastErr  error
	started  chan struct{}
}

func mobileAPNsTestNewInspectBlockReader() *mobileAPNsTestInspectBlockReader {
	return &mobileAPNsTestInspectBlockReader{started: make(chan struct{}, 16)}
}

func (r *mobileAPNsTestInspectBlockReader) Inspect(ctx context.Context, _ session.ID, _ sessionstore.Sequence, _ int) (host.View, error) {
	_, hasDeadline := ctx.Deadline()
	r.mu.Lock()
	r.calls++
	if hasDeadline {
		r.deadline = true
	}
	r.mu.Unlock()
	select {
	case r.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	err := ctx.Err()
	r.mu.Lock()
	r.lastErr = err
	r.mu.Unlock()
	return host.View{}, err
}

// mobileAPNsTestBeforeBlockReader blocks InspectBefore until its context ends.
type mobileAPNsTestBeforeBlockReader struct {
	mu           sync.Mutex
	calls        int
	inspectCalls int
	deadline     bool
	lastErr      error
	started      chan struct{}
}

func mobileAPNsTestNewBeforeBlockReader() *mobileAPNsTestBeforeBlockReader {
	return &mobileAPNsTestBeforeBlockReader{started: make(chan struct{}, 16)}
}

func (r *mobileAPNsTestBeforeBlockReader) InspectBefore(ctx context.Context, _ session.ID, _ sessionstore.Sequence, _ int) (host.View, error) {
	_, hasDeadline := ctx.Deadline()
	r.mu.Lock()
	r.calls++
	if hasDeadline {
		r.deadline = true
	}
	r.mu.Unlock()
	select {
	case r.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	err := ctx.Err()
	r.mu.Lock()
	r.lastErr = err
	r.mu.Unlock()
	return host.View{}, err
}

func (r *mobileAPNsTestBeforeBlockReader) Inspect(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error) {
	r.mu.Lock()
	r.inspectCalls++
	r.mu.Unlock()
	return host.View{}, fmt.Errorf("Inspect called on the InspectBefore reader")
}

// mobileAPNsTestLimitedNotifier builds a notifier whose sessions are "bad"
// (the given reader) and "good" (the fake). Readers are handed out in list
// order, so the first socket gets bad and the second good.
func mobileAPNsTestLimitedNotifier(t *testing.T, h *mobileAPNsTestHome, bad mobileNotifyReader, good *mobileNotifyFake, limit time.Duration) *mobileNotifier {
	t.Helper()
	entries := []mobileSession{
		{state: h.states["bad"], name: "bad", workspace: "/work", instance: "default"},
		{state: h.states["good"], name: "good", workspace: "/work", instance: "default"},
	}
	var mu sync.Mutex
	readers := map[string]mobileNotifyReader{}
	n := newMobileNotifier(h.bridge)
	n.poll = 5 * time.Millisecond
	n.limit = limit
	n.list = func(context.Context) ([]mobileSession, error) { return entries, nil }
	n.reader = func(socket string) mobileNotifyReader {
		mu.Lock()
		defer mu.Unlock()
		if reader, ok := readers[socket]; ok {
			return reader
		}
		if len(readers) == 0 {
			readers[socket] = bad
		} else {
			readers[socket] = good
		}
		return readers[socket]
	}
	h.bridge.notify = n
	return n
}

// TestMobileAPNsWatchStartsWithoutSSE checks that a stored token starts the
// watch without an SSE client, old items are silent and a new one rings.
func TestMobileAPNsWatchStartsWithoutSSE(t *testing.T) {
	h := mobileAPNsTestNewHome(t, "chat")
	fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed(), mobileNotifyMessage(2, "before"))
	notify := mobileNotifyStreamWatch(t, h.bridge, fake)
	token := mobileAPNsTestToken(0xa1)
	mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))

	requests := make(chan mobileAPNsTestRequest, 4)
	server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
		requests <- mobileAPNsTestCapture(r)
		w.WriteHeader(http.StatusOK)
	})
	signer, _, _ := mobileAPNsTestSigner(t)
	mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
	mobileAPNsTestWaitSubCounts(t, notify, 0, 1, true)
	mobileNotifyWaitAfter(t, fake, 2)

	// The items that existed before are not sent.
	mobileAPNsTestNoRequestFor(t, requests, 50*time.Millisecond)

	fake.add(mobileNotifyMessage(3, "【要確認】新しい確認"))
	request := mobileAPNsTestNext(t, requests)
	session := mobileSessionID(fake.state, fake.name)
	want := mobileAPNsTestWantPayload(t, "chat", mobilePushConfirm, session)
	if request.Body != want {
		t.Fatalf("payload = %s, want %s", request.Body, want)
	}
	mobileAPNsTestNone(t, requests)
	if output := mobileAPNsTestOutputText(h.output); output != "" {
		t.Fatalf("output = %q, want empty", output)
	}
}

// TestMobileAPNsWatchSyncWatcher checks that syncWatcher follows whether any
// device holds a token, also under concurrent calls.
func TestMobileAPNsWatchSyncWatcher(t *testing.T) {
	t.Run("registration starts and the last token stops", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		notify := mobileNotifyStreamWatch(t, h.bridge, fake)
		token := mobileAPNsTestToken(0xa1)

		requests := make(chan mobileAPNsTestRequest, 4)
		server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			requests <- mobileAPNsTestCapture(r)
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		sender := mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)

		// No token stored: no watch runs.
		if sse, push, running := mobileAPNsTestSubCounts(notify); sse != 0 || push != 0 || running {
			t.Fatalf("notifier without a token: sse=%d push=%d running=%v", sse, push, running)
		}
		if calls := fake.callCount(); calls != 0 {
			t.Fatalf("Inspect without a token = %d calls, want none", calls)
		}

		mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))
		sender.syncWatcher()
		mobileAPNsTestWaitSubCounts(t, notify, 0, 1, true)
		mobileNotifyWaitAfter(t, fake, 1)

		mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, nil)
		sender.syncWatcher()
		mobileAPNsTestWaitSubCounts(t, notify, 0, 0, false)
		if run := mobileAPNsTestRun(notify); run != nil {
			t.Fatal("the watch still runs after the last token was removed")
		}
		mobileAPNsTestNone(t, requests)
	})

	t.Run("concurrent syncWatcher matches devices.json", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		notify := mobileNotifyStreamWatch(t, h.bridge, fake)
		token := mobileAPNsTestToken(0xa1)

		requests := make(chan mobileAPNsTestRequest, 16)
		server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			requests <- mobileAPNsTestCapture(r)
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		sender := mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)

		const workers = 6
		const rounds = 10
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for worker := 0; worker < workers; worker++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				auth := mobileAuthFor(h.path)
				for round := 0; round < rounds; round++ {
					present := (worker+round)%2 == 0
					push := mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000)
					err := auth.mobileUpdateState(func(state *mobileState) error {
						found := false
						for index := range state.Devices {
							if state.Devices[index].ID != mobileAPNsTestDeviceID {
								continue
							}
							found = true
							if present {
								stored := *push
								state.Devices[index].PushToken = &stored
							} else {
								state.Devices[index].PushToken = nil
							}
						}
						if found {
							return nil
						}
						device := mobileDevice{
							ID:        mobileAPNsTestDeviceID,
							Name:      mobileAPNsTestDeviceID,
							TokenHash: mobileTokenHash("device-token-" + mobileAPNsTestDeviceID),
							PairedAt:  time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
						}
						if present {
							stored := *push
							device.PushToken = &stored
						}
						state.Devices = append(state.Devices, device)
						return nil
					})
					if err != nil {
						errs <- err
						return
					}
					sender.syncWatcher()
				}
			}(worker)
		}
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(mobileAPNsTestPatience):
			t.Fatal("concurrent syncWatcher calls did not finish")
		}
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent syncWatcher: %v", err)
		}

		state := mobileAPNsTestReadState(t, h.auth)
		wanted := false
		for _, device := range state.Devices {
			if device.ID == mobileAPNsTestDeviceID && device.PushToken != nil {
				wanted = true
			}
		}
		sse, push, running := mobileAPNsTestSubCounts(notify)
		if sse != 0 {
			t.Fatalf("SSE subscriptions = %d, want 0", sse)
		}
		if wanted {
			if push != 1 || !running {
				t.Fatalf("devices.json has a token, notifier push=%d running=%v; want 1, true", push, running)
			}
		} else if push != 0 || running {
			t.Fatalf("devices.json has no token, notifier push=%d running=%v; want 0, false", push, running)
		}
		mobileAPNsTestNone(t, requests)
	})
}

// TestMobileAPNsWatchFollowsRequests checks that the phone's own PUT starts
// the watch and its DELETE stops it, with no restart of the bridge.
func TestMobileAPNsWatchFollowsRequests(t *testing.T) {
	h := mobileAPNsTestNewHome(t, "chat")
	fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
	notify := mobileNotifyStreamWatch(t, h.bridge, fake)
	requests := make(chan mobileAPNsTestRequest, 4)
	server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
		requests <- mobileAPNsTestCapture(r)
		w.WriteHeader(http.StatusOK)
	})
	signer, _, _ := mobileAPNsTestSigner(t)
	mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
	deviceToken, _ := mobileTestDevice(t, h.path)
	send := func(method, body string) {
		t.Helper()
		request := httptest.NewRequest(method, "/notifications/push-token", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+deviceToken)
		recorder := httptest.NewRecorder()
		mobileGuard{auth: h.auth, bridge: h.bridge, output: h.output}.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("%s status = %d, want 204", method, recorder.Code)
		}
	}

	token := mobileAPNsTestToken(0xa1)
	send(http.MethodPut, `{"token":"`+token+`","environment":"sandbox","bundleId":"`+mobileAPNsTestBundle+`"}`)
	if _, push, running := mobileAPNsTestSubCounts(notify); push != 1 || !running {
		t.Fatalf("after PUT: push=%d running=%v, want the watch", push, running)
	}
	mobileNotifyWaitAfter(t, fake, 1)
	fake.add(mobileNotifyMessage(2, "done"))
	if request := mobileAPNsTestNext(t, requests); request.Path != "/3/device/"+token {
		t.Fatalf("path = %q, want the registered token", request.Path)
	}

	send(http.MethodDelete, "")
	if _, push, running := mobileAPNsTestSubCounts(notify); push != 0 || running {
		t.Fatalf("after DELETE: push=%d running=%v, want no watch", push, running)
	}
	mobileAPNsTestNone(t, requests)
}

// TestMobileAPNsWatchStopsAfterRevoke checks the revoke command, which runs in
// another process: the next event reaches nobody and ends the watch.
func TestMobileAPNsWatchStopsAfterRevoke(t *testing.T) {
	h := mobileAPNsTestNewHome(t, "chat")
	fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
	notify := mobileNotifyStreamWatch(t, h.bridge, fake)
	mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, mobileAPNsTestToken(0xa1), 1000))
	requests := make(chan mobileAPNsTestRequest, 4)
	server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
		requests <- mobileAPNsTestCapture(r)
		w.WriteHeader(http.StatusOK)
	})
	signer, _, _ := mobileAPNsTestSigner(t)
	mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
	mobileNotifyWaitAfter(t, fake, 1)

	if err := mobileRunRevoke(mobileAuthFor(h.path), mobileAPNsTestDeviceID, io.Discard); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	fake.add(mobileNotifyMessage(2, "done"))
	mobileAPNsTestWaitSubCounts(t, notify, 0, 0, false)
	mobileAPNsTestNone(t, requests)
}

// TestMobileAPNsWatchSharedSSEAndPush checks SSE and push sharing one watch
// while the APNs server is blocked and when either side is released.
func TestMobileAPNsWatchSharedSSEAndPush(t *testing.T) {
	h := mobileAPNsTestNewHome(t, "chat")
	fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
	notify := mobileNotifyStreamWatch(t, h.bridge, fake)
	token := mobileAPNsTestToken(0xa1)
	mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))

	requests := make(chan mobileAPNsTestRequest, 16)
	var serverCount atomic.Int32
	blocked := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
		requests <- mobileAPNsTestCapture(r)
		if serverCount.Add(1) == 1 {
			blocked <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	// Registered after the server's cleanup so it runs before server.Close.
	t.Cleanup(releaseServer)

	signer, _, _ := mobileAPNsTestSigner(t)
	sender := mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
	mobileNotifyWaitAfter(t, fake, 1)
	mobileAPNsTestWaitSubCounts(t, notify, 0, 1, true)

	httpServer, deviceToken := mobileAPNsTestGuardServer(t, h)
	stream := mobileNotifyStreamConnect(t, httpServer, deviceToken)
	mobileAPNsTestWaitSubCounts(t, notify, 1, 1, true)
	run := mobileAPNsTestRun(notify)
	if run == nil {
		t.Fatal("no watch run after the SSE connection")
	}

	session := mobileSessionID(fake.state, fake.name)
	wantTurn := `{"kind":"turn","session":"` + session + `"}`
	wantApproval := `{"kind":"approval","session":"` + session + `"}`
	fake.add(mobileNotifyMessage(2, "done"))
	fake.setPending("operation-1")
	select {
	case <-blocked:
	case <-time.After(mobileAPNsTestPatience):
		t.Fatal("no blocked APNs request")
	}

	// The SSE client receives both events in order while the APNs server is blocked.
	firstEvent := stream.event(t)
	if firstEvent.Event != "notify" || firstEvent.ID != "" || firstEvent.Data != wantTurn {
		t.Fatalf("first SSE event = %+v, want notify with %s", firstEvent, wantTurn)
	}
	secondEvent := stream.event(t)
	if secondEvent.Event != "notify" || secondEvent.ID != "" || secondEvent.Data != wantApproval {
		t.Fatalf("second SSE event = %+v, want notify with %s", secondEvent, wantApproval)
	}

	releaseServer()
	first := mobileAPNsTestNext(t, requests)
	if want := mobileAPNsTestWantPayload(t, "chat", mobilePushDone, session); first.Body != want {
		t.Fatalf("first APNs payload = %s, want %s", first.Body, want)
	}
	second := mobileAPNsTestNext(t, requests)
	if want := mobileAPNsTestWantPayload(t, "chat", mobilePushApproval, session); second.Body != want {
		t.Fatalf("second APNs payload = %s, want %s", second.Body, want)
	}
	mobileAPNsTestWait(t, "two handled APNs requests", func() bool { return serverCount.Load() == 2 })

	// Closing the SSE client leaves the push watch running.
	stream.close()
	mobileAPNsTestWaitSubCounts(t, notify, 0, 1, true)
	if got := mobileAPNsTestRun(notify); got != run {
		t.Fatal("closing the SSE client replaced the push watch run")
	}
	fake.add(mobileNotifyMessage(3, "【要確認】続けますか"))
	third := mobileAPNsTestNext(t, requests)
	if want := mobileAPNsTestWantPayload(t, "chat", mobilePushConfirm, session); third.Body != want {
		t.Fatalf("third APNs payload = %s, want %s", third.Body, want)
	}

	// Removing the token leaves the SSE watch running.
	stream2 := mobileNotifyStreamConnect(t, httpServer, deviceToken)
	mobileAPNsTestWaitSubCounts(t, notify, 1, 1, true)
	mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, nil)
	sender.syncWatcher()
	mobileAPNsTestWaitSubCounts(t, notify, 1, 0, true)
	if got := mobileAPNsTestRun(notify); got != run {
		t.Fatal("removing the token replaced the SSE watch run")
	}
	fake.add(mobileNotifyMessage(4, "【報告】終わりました"))
	event := stream2.event(t)
	if event.Event != "notify" || event.ID != "" || event.Data != wantTurn {
		t.Fatalf("SSE event after removing the token = %+v, want notify with %s", event, wantTurn)
	}
	mobileAPNsTestNone(t, requests)
}

// TestMobileAPNsWatchPushQueueFull checks that a full push queue drops with
// one log line carrying no token while SSE delivery goes on.
func TestMobileAPNsWatchPushQueueFull(t *testing.T) {
	h := mobileAPNsTestNewHome(t)
	token := mobileAPNsTestToken(0xa1)
	mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))

	n := newMobileNotifier(h.bridge)
	n.poll = 5 * time.Millisecond
	n.list = func(context.Context) ([]mobileSession, error) { return nil, nil }
	h.bridge.notify = n
	sse, releaseSSE := n.acquire()
	t.Cleanup(releaseSSE)
	push, releasePush := n.acquirePush()
	t.Cleanup(releasePush)
	run := mobileAPNsTestRun(n)
	if run == nil {
		t.Fatal("the notifier has no run after acquiring")
	}

	const queue = 64
	for index := 0; index < queue; index++ {
		n.publish(run, mobilePushEvent{Kind: mobileNotifyTurn, Session: fmt.Sprintf("s-%d", index), SessionName: "chat", Body: mobilePushDone})
	}
	if got := len(push); got != queue {
		t.Fatalf("push queue = %d, want %d", got, queue)
	}
	if got := len(sse); got != queue {
		t.Fatalf("SSE queue = %d, want %d", got, queue)
	}
	if output := mobileAPNsTestOutputText(h.output); output != "" {
		t.Fatalf("output before the drop = %q, want empty", output)
	}
	for index := 0; index < queue; index++ {
		select {
		case event := <-sse:
			if event != (mobileNotifyEvent{Kind: mobileNotifyTurn, Session: fmt.Sprintf("s-%d", index)}) {
				t.Fatalf("SSE event %d = %+v", index, event)
			}
		default:
			t.Fatalf("SSE event %d is missing", index)
		}
	}

	extra := mobilePushEvent{Kind: mobileNotifyApproval, Session: "extra", SessionName: "chat", Body: mobilePushApproval}
	n.publish(run, extra)
	select {
	case event := <-sse:
		if event != (mobileNotifyEvent{Kind: mobileNotifyApproval, Session: "extra"}) {
			t.Fatalf("SSE event after the drop = %+v", event)
		}
	default:
		t.Fatal("SSE received nothing after the push queue was full")
	}
	select {
	case event := <-push:
		if event.Session != "s-0" || event.Kind != mobileNotifyTurn {
			t.Fatalf("first queue event = %+v, want s-0", event)
		}
	default:
		t.Fatal("the push queue has no first event")
	}
	lines := mobileAPNsTestOutputLineCount(t, h.output, 1)
	const wantLine = "mobile: the push notification queue is full; one notification was dropped"
	if lines[0] != wantLine {
		t.Fatalf("output line = %q, want %q", lines[0], wantLine)
	}
	if output := mobileAPNsTestOutputText(h.output); strings.Contains(output, token) {
		t.Fatalf("output %q holds the device token", output)
	}
}

// TestMobileAPNsWatchReadLimit checks the default read limit and that one
// blocked read does not stop the other sessions.
func TestMobileAPNsWatchReadLimit(t *testing.T) {
	t.Run("default is 5s", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t)
		n := newMobileNotifier(h.bridge)
		if n.limit != 5*time.Second {
			t.Fatalf("newMobileNotifier limit = %v, want 5s", n.limit)
		}
		if got := n.readLimit(); got != 5*time.Second {
			t.Fatalf("readLimit() = %v, want 5s", got)
		}
		if got := (&mobileNotifier{}).readLimit(); got != 5*time.Second {
			t.Fatalf("readLimit() of a zero limit = %v, want 5s", got)
		}
	})

	t.Run("blocked Inspect keeps others ringing", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "bad", "good")
		bad := mobileAPNsTestNewInspectBlockReader()
		good := mobileAPNsTestFake(h, "good", mobileAPNsTestSeed())
		const limit = 20 * time.Millisecond
		n := mobileAPNsTestLimitedNotifier(t, h, bad, good, limit)
		events, release := n.acquire()
		t.Cleanup(release)

		select {
		case <-bad.started:
		case <-time.After(mobileAPNsTestPatience):
			t.Fatal("the blocked Inspect did not start")
		}
		// Wait until good has been seen once so its seed is fixed before
		// the new item.
		mobileNotifyWaitAfter(t, good, 1)
		good.add(mobileNotifyMessage(2, "done"))
		want := mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(good.state, good.name)}
		select {
		case event := <-events:
			if event != want {
				t.Fatalf("event = %+v, want %+v", event, want)
			}
		case <-time.After(mobileAPNsTestPatience):
			t.Fatal("no event from the other session while Inspect was blocked")
		}

		bad.mu.Lock()
		calls, deadline, lastErr := bad.calls, bad.deadline, bad.lastErr
		bad.mu.Unlock()
		if calls == 0 {
			t.Fatal("the blocked Inspect was never called")
		}
		if !deadline {
			t.Fatal("Inspect received a context without a deadline")
		}
		if lastErr != context.DeadlineExceeded {
			t.Fatalf("Inspect ended with %v, want context.DeadlineExceeded", lastErr)
		}
	})

	t.Run("blocked InspectBefore keeps others ringing", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "bad", "good")
		bad := mobileAPNsTestNewBeforeBlockReader()
		good := mobileAPNsTestFake(h, "good", mobileAPNsTestSeed())
		const limit = 20 * time.Millisecond
		n := mobileAPNsTestLimitedNotifier(t, h, bad, good, limit)
		events, release := n.acquire()
		t.Cleanup(release)

		select {
		case <-bad.started:
		case <-time.After(mobileAPNsTestPatience):
			t.Fatal("the blocked InspectBefore did not start")
		}
		mobileNotifyWaitAfter(t, good, 1)
		good.add(mobileNotifyMessage(2, "done"))
		want := mobileNotifyEvent{Kind: mobileNotifyTurn, Session: mobileSessionID(good.state, good.name)}
		select {
		case event := <-events:
			if event != want {
				t.Fatalf("event = %+v, want %+v", event, want)
			}
		case <-time.After(mobileAPNsTestPatience):
			t.Fatal("no event from the other session while InspectBefore was blocked")
		}

		bad.mu.Lock()
		calls, inspectCalls, deadline, lastErr := bad.calls, bad.inspectCalls, bad.deadline, bad.lastErr
		bad.mu.Unlock()
		if calls == 0 {
			t.Fatal("the blocked InspectBefore was never called")
		}
		if inspectCalls != 0 {
			t.Fatalf("Inspect was called %d times on the InspectBefore reader", inspectCalls)
		}
		if !deadline {
			t.Fatal("InspectBefore received a context without a deadline")
		}
		if lastErr != context.DeadlineExceeded {
			t.Fatalf("InspectBefore ended with %v, want context.DeadlineExceeded", lastErr)
		}
	})
}

// TestMobileAPNsWatchClose checks that closing the bridge while a request is
// in flight or the watch is running returns promptly and leaves nothing behind.
func TestMobileAPNsWatchClose(t *testing.T) {
	t.Run("while a request is in flight", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		notify := mobileNotifyStreamWatch(t, h.bridge, fake)
		token := mobileAPNsTestToken(0xa1)
		mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))

		requests := make(chan mobileAPNsTestRequest, 16)
		arrived := make(chan struct{}, 1)
		var count atomic.Int32
		server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			requests <- mobileAPNsTestCapture(r)
			if count.Add(1) == 1 {
				arrived <- struct{}{}
				<-r.Context().Done()
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		sender := mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
		mobileNotifyWaitAfter(t, fake, 1)
		fake.add(mobileNotifyMessage(2, "done"))
		select {
		case <-arrived:
		case <-time.After(mobileAPNsTestPatience):
			t.Fatal("no APNs request in flight")
		}
		first := mobileAPNsTestNext(t, requests)
		if want := "/3/device/" + token; first.Path != want {
			t.Fatalf("in-flight path = %q, want %q", first.Path, want)
		}

		mobileAPNsTestClosePromptly(t, h.bridge)
		if sse, push, running := mobileAPNsTestSubCounts(notify); sse != 0 || push != 0 || running {
			t.Fatalf("notifier after close: sse=%d push=%d running=%v, want stopped", sse, push, running)
		}
		sender.mu.Lock()
		closed := sender.closed
		sender.mu.Unlock()
		if !closed {
			t.Fatal("the sender is not closed after bridge.close")
		}
		// A second close on the sender is safe.
		mobileAPNsTestCloseSender(t, sender)
		mobileAPNsTestLockReleased(t, h.path)

		fake.add(mobileNotifyMessage(3, "again"))
		mobileAPNsTestNoRequestFor(t, requests, 50*time.Millisecond)
		if got := count.Load(); got != 1 {
			t.Fatalf("APNs requests = %d, want 1", got)
		}
		mobileAPNsTestWaitNoPackageGoroutines(t)
	})

	t.Run("while the watch is running", func(t *testing.T) {
		h := mobileAPNsTestNewHome(t, "chat")
		fake := mobileAPNsTestFake(h, "chat", mobileAPNsTestSeed())
		notify := mobileNotifyStreamWatch(t, h.bridge, fake)
		token := mobileAPNsTestToken(0xa1)
		mobileAPNsTestSetPush(t, h.auth, mobileAPNsTestDeviceID, mobileAPNsTestPush("sandbox", mobileAPNsTestBundle, token, 1000))

		requests := make(chan mobileAPNsTestRequest, 4)
		server := mobileAPNsTestTLS(t, func(w http.ResponseWriter, r *http.Request) {
			requests <- mobileAPNsTestCapture(r)
			w.WriteHeader(http.StatusOK)
		})
		signer, _, _ := mobileAPNsTestSigner(t)
		sender := mobileAPNsTestStartSender(t, h, signer, mobileAPNsTestClient(t, server), server.URL, server.URL, 0)
		mobileAPNsTestWaitSubCounts(t, notify, 0, 1, true)
		mobileNotifyWaitAfter(t, fake, 1)
		calls := fake.callCount()
		mobileAPNsTestWait(t, "a later watch round", func() bool { return fake.callCount() > calls })

		mobileAPNsTestClosePromptly(t, h.bridge)
		if sse, push, running := mobileAPNsTestSubCounts(notify); sse != 0 || push != 0 || running {
			t.Fatalf("notifier after close: sse=%d push=%d running=%v, want stopped", sse, push, running)
		}
		// Closing the sender twice is safe.
		mobileAPNsTestCloseSender(t, sender)
		mobileAPNsTestCloseSender(t, sender)
		mobileAPNsTestLockReleased(t, h.path)

		fake.add(mobileNotifyMessage(2, "done"))
		mobileAPNsTestNoRequestFor(t, requests, 50*time.Millisecond)
		mobileAPNsTestWaitNoPackageGoroutines(t)
	})
}
