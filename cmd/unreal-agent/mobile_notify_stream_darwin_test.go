//go:build darwin

package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

// mobileNotifyStreamWatch replaces the bridge's watch with one over fakes,
// polling fast enough for a test (N10).
func mobileNotifyStreamWatch(t *testing.T, b *mobileBridge, fakes ...*mobileNotifyFake) *mobileNotifier {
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
	b.notify = n
	return n
}

// mobileNotifyStreamAuth is the Authorization header of one device (5.2).
func mobileNotifyStreamAuth(token string) string {
	return "Bearer " + token
}

// mobileNotifyStreamEvent is one event as it went over the wire (4章).
type mobileNotifyStreamEvent struct {
	Event string
	Data  string
	ID    string
}

// mobileNotifyStream is one open GET /notifications: a pump reads its lines,
// so a wait can time out without losing one.
type mobileNotifyStream struct {
	lines chan string
	ended chan error

	mu   sync.Mutex
	kept int
	ids  int

	once  sync.Once
	close func()
}

// next is the next line of the connection.
func (s *mobileNotifyStream) next(t *testing.T) string {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case line := <-s.lines:
		return line
	case err := <-s.ended:
		t.Fatalf("the notifications stream ended: %v", err)
	case <-timer.C:
		t.Fatal("no line of the notifications stream within 2s")
	}
	return ""
}

// event reads one event of 4章, skipping the comment lines of 9.6.
func (s *mobileNotifyStream) event(t *testing.T) mobileNotifyStreamEvent {
	t.Helper()
	var event mobileNotifyStreamEvent
	for {
		line := s.next(t)
		if line == "\n" {
			if event.Event == "" && event.Data == "" && event.ID == "" {
				// The blank line before an event, or after a comment line.
				continue
			}
			return event
		}
		switch {
		case strings.HasPrefix(line, "event: "):
			event.Event = strings.TrimSuffix(strings.TrimPrefix(line, "event: "), "\n")
		case strings.HasPrefix(line, "data: "):
			event.Data = strings.TrimSuffix(strings.TrimPrefix(line, "data: "), "\n")
		case strings.HasPrefix(line, "id: "):
			event.ID = strings.TrimSuffix(strings.TrimPrefix(line, "id: "), "\n")
		case strings.HasPrefix(line, ":"):
			// A comment line of 9.6.
		default:
			t.Fatalf("stream line %q is not an event field", line)
		}
	}
}

// keepalives is how many comment lines the connection sent so far (9.6).
func (s *mobileNotifyStream) keepalives() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kept
}

// idLines is how many "id:" lines the connection sent so far (4章 sends none).
func (s *mobileNotifyStream) idLines() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ids
}

// mobileNotifyStreamConnect opens GET /notifications, checks the headers of
// 4章, and returns the connection with a pump reading it.
func mobileNotifyStreamConnect(t *testing.T, server *httptest.Server, token string) *mobileNotifyStream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/notifications", nil)
	if err != nil {
		cancel()
		t.Fatalf("request: %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", mobileNotifyStreamAuth(token))
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		cancel()
		t.Fatalf("GET /notifications: %v", err)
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
	stream := &mobileNotifyStream{lines: make(chan string, 256), ended: make(chan error, 1)}
	stream.close = func() {
		stream.once.Do(func() {
			response.Body.Close()
			cancel()
		})
	}
	t.Cleanup(stream.close)
	go func() {
		reader := bufio.NewReader(response.Body)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				select {
				case stream.ended <- err:
				default:
				}
				return
			}
			stream.mu.Lock()
			if line == ": keepalive\n" {
				stream.kept++
			}
			if strings.HasPrefix(line, "id:") {
				stream.ids++
			}
			stream.mu.Unlock()
			stream.lines <- line
		}
	}()
	return stream
}

// N10: no Inspect runs without a connection; the first connection starts the
// watch and the last one stops it (3.1).
func TestMobileNotifyStreamWatchOnlyWhileConnected(t *testing.T) {
	b := mobileNotifyBridge(t)
	fake := mobileNotifyNewFake(t, b, "chat", mobileNotifyInput(1, inbox.InputExternal))
	notify := mobileNotifyStreamWatch(t, b, fake)

	// Before any connection the watch has no loop to run (3.1).
	time.Sleep(10 * notify.poll)
	if calls := fake.callCount(); calls != 0 {
		t.Fatalf("Inspect before the first connection = %d calls, want none", calls)
	}

	server := httptest.NewServer(b)
	t.Cleanup(server.Close)
	stream := mobileNotifyStreamConnect(t, server, "")
	mobileNotifyWait(t, "an Inspect after the first connection", func() bool { return fake.callCount() > 0 })

	// Closing the last connection stops the watch: server.Close waits for the
	// handler, whose release waits for the round to be over (3.1).
	stream.close()
	server.Close()
	notify.mu.Lock()
	running := notify.run != nil
	notify.mu.Unlock()
	if running {
		t.Fatal("the watch still runs after the last connection")
	}
	stopped := fake.callCount()
	time.Sleep(10 * notify.poll)
	if calls := fake.callCount(); calls != stopped {
		t.Fatalf("Inspect after the last connection = %d calls, want %d", calls, stopped)
	}

	// The next connection starts it again (3.1).
	restarted := httptest.NewServer(b)
	t.Cleanup(restarted.Close)
	mobileNotifyStreamConnect(t, restarted, "")
	mobileNotifyWait(t, "an Inspect after the next connection", func() bool { return fake.callCount() > stopped })
}

// N11: two connections receive the same events in the same order (3.6).
func TestMobileNotifyStreamTwoConnectionsSameOrder(t *testing.T) {
	b := mobileNotifyBridge(t)
	first := mobileNotifyNewFake(t, b, "first", mobileNotifyInput(1, inbox.InputExternal))
	second := mobileNotifyNewFake(t, b, "second", mobileNotifyInput(1, inbox.InputExternal))
	mobileNotifyStreamWatch(t, b, first, second)
	server := httptest.NewServer(b)
	t.Cleanup(server.Close)

	one := mobileNotifyStreamConnect(t, server, "")
	two := mobileNotifyStreamConnect(t, server, "")
	// Both connections are in the watch before it finds anything: the 200
	// arrives after the acquire.
	mobileNotifyWaitAfter(t, first, 1)
	mobileNotifyWaitAfter(t, second, 1)
	first.add(mobileNotifyMessage(2, "done"))
	second.add(mobileNotifyMessage(2, "done"))

	want := []mobileNotifyStreamEvent{
		{Event: "notify", Data: `{"kind":"turn","session":"` + mobileSessionID(first.state, first.name) + `"}`},
		{Event: "notify", Data: `{"kind":"turn","session":"` + mobileSessionID(second.state, second.name) + `"}`},
	}
	for index, stream := range []*mobileNotifyStream{one, two} {
		got := []mobileNotifyStreamEvent{stream.event(t), stream.event(t)}
		if !slices.Equal(got, want) {
			t.Fatalf("connection %d events = %#v, want %#v", index, got, want)
		}
	}
}

// N12: the route sends "event: notify" with its JSON and no "id:" line, keeps
// the connection alive, and needs a device token (4章).
func TestMobileNotifyStreamShape(t *testing.T) {
	home := mobileTestHome(t)
	mobileTestFolderHome(t, home)
	token, _ := mobileTestDevice(t, home)
	bridge := newMobileBridge(home, io.Discard)
	t.Cleanup(bridge.close)
	bridge.keepalive = 20 * time.Millisecond
	fake := mobileNotifyNewFake(t, bridge, "chat", mobileNotifyInput(1, inbox.InputExternal))
	mobileNotifyStreamWatch(t, bridge, fake)
	guard := mobileGuard{auth: mobileAuthFor(home), bridge: bridge, output: io.Discard}
	server := httptest.NewServer(guard)
	t.Cleanup(server.Close)

	// 8.1: no device token, no stream.
	refused, err := http.Get(server.URL + "/notifications")
	if err != nil {
		t.Fatalf("GET /notifications without a token: %v", err)
	}
	refusedBody, err := io.ReadAll(refused.Body)
	refused.Body.Close()
	if err != nil {
		t.Fatalf("reading the refused body: %v", err)
	}
	if refused.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without a token = %d, want %d", refused.StatusCode, http.StatusUnauthorized)
	}
	if got := mobileTestErrorBody(t, refusedBody)["error"]; got != "unauthorized" {
		t.Errorf("error = %q, want %q", got, "unauthorized")
	}

	// The route takes GET only (4章).
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/notifications", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	request.Header.Set("Authorization", mobileNotifyStreamAuth(token))
	posted, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("POST /notifications: %v", err)
	}
	postedBody, err := io.ReadAll(posted.Body)
	posted.Body.Close()
	if err != nil {
		t.Fatalf("reading the POST body: %v", err)
	}
	if posted.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /notifications status = %d, want %d", posted.StatusCode, http.StatusMethodNotAllowed)
	}
	if got := mobileTestErrorBody(t, postedBody)["error"]; got != "method_not_allowed" {
		t.Errorf("error = %q, want %q", got, "method_not_allowed")
	}

	stream := mobileNotifyStreamConnect(t, server, token)
	mobileNotifyWaitAfter(t, fake, 1)
	fake.add(mobileNotifyMessage(2, "done"))

	event := stream.event(t)
	want := `{"kind":"turn","session":"` + mobileSessionID(fake.state, fake.name) + `"}`
	if event.Event != "notify" || event.Data != want || event.ID != "" {
		t.Errorf("event = %#v, want event notify, data %s, and no ID", event, want)
	}
	var data map[string]string
	if err := json.Unmarshal([]byte(event.Data), &data); err != nil {
		t.Fatalf("event data %q: %v", event.Data, err)
	}
	if len(data) != 2 || data["kind"] != mobileNotifyTurn || data["session"] != mobileSessionID(fake.state, fake.name) {
		t.Errorf("event data = %#v, want kind %q and session %q", data, mobileNotifyTurn, mobileSessionID(fake.state, fake.name))
	}

	// 9.6: a connection that sends nothing gets a comment line.
	mobileNotifyWait(t, "a keepalive", func() bool { return stream.keepalives() > 0 })
	if lines := stream.idLines(); lines != 0 {
		t.Errorf("the stream sent %d \"id:\" lines, want none", lines)
	}
}
