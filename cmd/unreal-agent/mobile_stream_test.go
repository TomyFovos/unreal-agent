//go:build linux || darwin

package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// mobileTestPart builds one part with the Data of 8章 for a batch test. The
// change numbers are the ones 9.3 keeps for every part.
func mobileTestPart(id, kind string, created, changed uint64) mobilePart {
	return mobilePart{
		ID:      id,
		Kind:    kind,
		Data:    []byte(fmt.Sprintf(`{"id":%q,"kind":%q}`, id, kind)),
		Created: created,
		Changed: changed,
	}
}

// mobileTestCheckBatch checks one batch: the events in order, the change
// number it carries, the ID on the last event only, and what the connection
// remembers afterwards (9.3, 9.4).
func mobileTestCheckBatch(t *testing.T, stream *mobileStream, wantEvents []mobileEvent, wantSerial, wantLast uint64, wantLive []string) {
	t.Helper()
	events, serial := stream.batch()
	if serial != wantSerial {
		t.Errorf("serial = %d, want %d", serial, wantSerial)
	}
	if len(events) != len(wantEvents) {
		t.Fatalf("events = %#v, want %#v", events, wantEvents)
	}
	for index, event := range events {
		want := wantEvents[index]
		if event.Event != want.Event || string(event.Data) != string(want.Data) {
			t.Errorf("event %d = %s %s, want %s %s", index, event.Event, event.Data, want.Event, want.Data)
		}
		if index < len(events)-1 && event.ID != "" {
			t.Errorf("event %d ID = %q, want no ID before the last event", index, event.ID)
		}
	}
	if len(events) > 0 {
		if got, want := events[len(events)-1].ID, mobileEventID(stream.view.epoch, wantSerial); got != want {
			t.Errorf("last event ID = %q, want %q", got, want)
		}
	}
	if stream.last != wantLast {
		t.Errorf("last = %d, want %d", stream.last, wantLast)
	}
	if !slices.Equal(stream.live, wantLive) {
		t.Errorf("live = %v, want %v", stream.live, wantLive)
	}
}

// mobileTestErrorWriter fails every write, as a stream whose peer went away.
type mobileTestErrorWriter struct{}

func (mobileTestErrorWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

// S1-S7 (the wire format): mobileWriteEvents writes the batches of 9.2.
func TestMobileStreamWritesEvents(t *testing.T) {
	events := []mobileEvent{
		{Event: "reset", Data: []byte(`{"scope":"all"}`)},
		{Event: "add", Data: []byte(`{"id":"m12.0","kind":"message"}`)},
		{Event: "replace", Data: []byte(`{"id":"t12.0","kind":"tools"}`), ID: "5f2c9a1e0b7d4c33-42"},
	}
	// An event is "event:", the "id:" line only when there is an ID, "data:",
	// and an empty line; the last event of the batch carries the ID (9.2).
	want := strings.Join([]string{
		`event: reset`,
		`data: {"scope":"all"}`,
		"",
		`event: add`,
		`data: {"id":"m12.0","kind":"message"}`,
		"",
		`event: replace`,
		`id: 5f2c9a1e0b7d4c33-42`,
		`data: {"id":"t12.0","kind":"tools"}`,
		"",
		"",
	}, "\n")

	var written strings.Builder
	if err := mobileWriteEvents(&written, events); err != nil {
		t.Fatalf("mobileWriteEvents: %v", err)
	}
	if written.String() != want {
		t.Errorf("events =\n%q\nwant\n%q", written.String(), want)
	}

	t.Run("nothing to write", func(t *testing.T) {
		var empty strings.Builder
		if err := mobileWriteEvents(&empty, nil); err != nil {
			t.Errorf("mobileWriteEvents(nil) = %v, want nil", err)
		}
		if empty.Len() != 0 {
			t.Errorf("wrote %q, want nothing", empty.String())
		}
	})

	t.Run("write error", func(t *testing.T) {
		// The caller ends the connection on a write error (9.1).
		err := mobileWriteEvents(mobileTestErrorWriter{}, events)
		if err == nil {
			t.Fatal("mobileWriteEvents into a failing writer = nil, want an error")
		}
	})
}

// S5, S6 (the ID format): mobileEventID writes <epoch>-<serial> and the
// parse accepts exactly that shape (9.3, 9.4).
func TestMobileEventIDFormats(t *testing.T) {
	for _, probe := range []struct {
		epoch  string
		serial uint64
		want   string
	}{
		{"5f2c9a1e0b7d4c33", 42, "5f2c9a1e0b7d4c33-42"},
		{"5f2c9a1e0b7d4c33", 0, "5f2c9a1e0b7d4c33-0"},
		{"5f2c9a1e0b7d4c33", 18446744073709551615, "5f2c9a1e0b7d4c33-18446744073709551615"},
	} {
		if got := mobileEventID(probe.epoch, probe.serial); got != probe.want {
			t.Errorf("mobileEventID(%q, %d) = %q, want %q", probe.epoch, probe.serial, got, probe.want)
		}
		// The ID a stream sends is the ID a reconnecting client reports (9.5).
		epoch, serial, ok := mobileLastEventID(mobileEventID(probe.epoch, probe.serial))
		if !ok || epoch != probe.epoch || serial != probe.serial {
			t.Errorf("mobileLastEventID of %q = %q, %d, %t; want %q, %d, true", probe.want, epoch, serial, ok, probe.epoch, probe.serial)
		}
	}
}

// S5, S6 (the ID format): mobileLastEventID takes <16 hex>-<decimal> only.
func TestMobileLastEventIDParses(t *testing.T) {
	for _, probe := range []struct {
		raw    string
		epoch  string
		serial uint64
		ok     bool
	}{
		{raw: "5f2c9a1e0b7d4c33-42", epoch: "5f2c9a1e0b7d4c33", serial: 42, ok: true},
		{raw: "5f2c9a1e0b7d4c33-0", epoch: "5f2c9a1e0b7d4c33", serial: 0, ok: true},
		{raw: "5f2c9a1e0b7d4c33-18446744073709551615", epoch: "5f2c9a1e0b7d4c33", serial: 18446744073709551615, ok: true},
		// 16 hex digits are hex digits in either case; the epoch of a view is
		// lower case, so an upper case one never matches it (9.4).
		{raw: "5F2C9A1E0B7D4C33-42", epoch: "5F2C9A1E0B7D4C33", serial: 42, ok: true},
		{raw: ""},
		{raw: "5f2c9a1e0b7d4c33"},
		{raw: "5f2c9a1e0b7d4c3-42"},                    // 15 digits
		{raw: "5f2c9a1e0b7d4c334-42"},                  // 17 digits
		{raw: "5f2c9a1e0b7d4c3g-42"},                   // not hex
		{raw: "5f2c9a1e0b7d4c3 -42"},                   // space in the epoch
		{raw: "5f2c9a1e0b7d4c33-"},                     // no change number
		{raw: "5f2c9a1e0b7d4c33--1"},                   // negative
		{raw: "5f2c9a1e0b7d4c33-+1"},                   // signed
		{raw: "5f2c9a1e0b7d4c33-4a"},                   // not decimal
		{raw: "5f2c9a1e0b7d4c33-42x"},                  // trailing text
		{raw: "5f2c9a1e0b7d4c33-42-1"},                 // trailing text
		{raw: "5f2c9a1e0b7d4c33-18446744073709551616"}, // overflow
		{raw: "-42"},                                   // no epoch
	} {
		t.Run(probe.raw, func(t *testing.T) {
			epoch, serial, ok := mobileLastEventID(probe.raw)
			if ok != probe.ok {
				t.Fatalf("mobileLastEventID(%q) ok = %t, want %t", probe.raw, ok, probe.ok)
			}
			if epoch != probe.epoch || serial != probe.serial {
				t.Errorf("mobileLastEventID(%q) = %q, %d, want %q, %d", probe.raw, epoch, serial, probe.epoch, probe.serial)
			}
		})
	}
}

// S2, S3, S4 (the batch shape): batch sends the history changes first, then
// the live ones, in the order of 9.3.
func TestMobileStreamBatch(t *testing.T) {
	const epoch = "5f2c9a1e0b7d4c33"

	t.Run("history add and replace", func(t *testing.T) {
		view := &mobileView{epoch: epoch, serial: 7, parts: []mobilePart{
			mobileTestPart("m1.0", mobileKindMessage, 2, 2),
			mobileTestPart("t1.0", mobileKindTools, 2, 6),
			mobileTestPart("m2.0", mobileKindMessage, 7, 7),
			mobileTestPart("status", mobileKindStatus, 1, 1),
		}}
		stream := &mobileStream{view: view, last: 4, live: []string{"status"}}
		mobileTestCheckBatch(t, stream,
			[]mobileEvent{
				// created after the last batch: an add, in history order.
				{Event: "add", Data: view.parts[2].Data},
				// created before it and changed after it: a replace.
				{Event: "replace", Data: view.parts[1].Data},
			},
			7, 7, []string{"status"})
	})

	t.Run("history part created and changed after the last batch", func(t *testing.T) {
		view := &mobileView{epoch: epoch, serial: 3, parts: []mobilePart{
			mobileTestPart("m1.0", mobileKindMessage, 0, 0),
			mobileTestPart("m2.0", mobileKindMessage, 3, 3),
		}}
		stream := &mobileStream{view: view, last: 2}
		mobileTestCheckBatch(t, stream,
			[]mobileEvent{{Event: "add", Data: view.parts[1].Data}},
			3, 3, nil)
	})

	t.Run("live remove before add, in display order", func(t *testing.T) {
		view := &mobileView{epoch: epoch, serial: 5, parts: []mobilePart{
			mobileTestPart("m1.0", mobileKindMessage, 1, 1),
			mobileTestPart("status", mobileKindStatus, 1, 1),
			mobileTestPart("a.1", mobileKindApproval, 3, 3),
			mobileTestPart("draft", mobileKindDraft, 5, 5),
		}}
		stream := &mobileStream{view: view, last: 4, live: []string{"status", "a.0"}}
		mobileTestCheckBatch(t, stream,
			[]mobileEvent{
				// a.0 is no longer shown, so it is removed first.
				{Event: "remove", Data: []byte(`{"id":"a.0"}`)},
				// then the new live parts: status, approval, draft.
				{Event: "add", Data: view.parts[2].Data},
				{Event: "add", Data: view.parts[3].Data},
			},
			5, 5, []string{"status", "a.1", "draft"})
	})

	t.Run("live replace of a part already sent", func(t *testing.T) {
		view := &mobileView{epoch: epoch, serial: 6, parts: []mobilePart{
			mobileTestPart("status", mobileKindStatus, 1, 6),
		}}
		stream := &mobileStream{view: view, last: 5, live: []string{"status"}}
		mobileTestCheckBatch(t, stream,
			[]mobileEvent{{Event: "replace", Data: view.parts[0].Data}},
			6, 6, []string{"status"})
	})

	t.Run("removals keep the order they were sent in", func(t *testing.T) {
		view := &mobileView{epoch: epoch, serial: 4, parts: []mobilePart{
			mobileTestPart("status", mobileKindStatus, 1, 1),
		}}
		stream := &mobileStream{view: view, last: 4, live: []string{"a.z", "status", "a.a"}}
		mobileTestCheckBatch(t, stream,
			[]mobileEvent{
				{Event: "remove", Data: []byte(`{"id":"a.z"}`)},
				{Event: "remove", Data: []byte(`{"id":"a.a"}`)},
			},
			4, 4, []string{"status"})
	})

	t.Run("nothing changed", func(t *testing.T) {
		view := &mobileView{epoch: epoch, serial: 5, parts: []mobilePart{
			mobileTestPart("m1.0", mobileKindMessage, 2, 2),
			mobileTestPart("t1.0", mobileKindTools, 2, 5),
			mobileTestPart("status", mobileKindStatus, 1, 1),
		}}
		stream := &mobileStream{view: view, last: 5, live: []string{"status"}}
		// No events, and the change number and the sent parts stay as they
		// were (9.3).
		mobileTestCheckBatch(t, stream, nil, 5, 5, []string{"status"})
	})

	t.Run("second batch sends only what changed since the first", func(t *testing.T) {
		view := &mobileView{epoch: epoch, serial: 8, parts: []mobilePart{
			mobileTestPart("m1.0", mobileKindMessage, 2, 2),
			mobileTestPart("status", mobileKindStatus, 1, 1),
		}}
		stream := &mobileStream{view: view, last: 5, live: []string{"status"}}
		mobileTestCheckBatch(t, stream, nil, 5, 5, []string{"status"})

		// A rebuilt part carries the new change number (7.3).
		view.parts = []mobilePart{
			mobileTestPart("m1.0", mobileKindMessage, 2, 2),
			mobileTestPart("m2.0", mobileKindMessage, 7, 7),
			mobileTestPart("status", mobileKindStatus, 1, 8),
		}
		view.serial = 8
		mobileTestCheckBatch(t, stream,
			[]mobileEvent{
				{Event: "add", Data: view.parts[1].Data},
				{Event: "replace", Data: view.parts[2].Data},
			},
			8, 8, []string{"status"})
	})
}

// S1 (what a sync sent): the live part IDs of a sync batch, in its order, are
// what the connection remembers (9.4).
func TestMobileStreamLiveIDs(t *testing.T) {
	events := []mobileEvent{
		{Event: "reset", Data: []byte(`{"scope":"all"}`)},
		{Event: "add", Data: mobileTestPart("m1.0", mobileKindMessage, 0, 0).Data},
		{Event: "add", Data: mobileTestPart("status", mobileKindStatus, 0, 0).Data},
		{Event: "add", Data: mobileTestPart("a.1", mobileKindApproval, 0, 0).Data},
		{Event: "replace", Data: mobileTestPart("a.1", mobileKindApproval, 0, 0).Data},
		{Event: "add", Data: mobileTestPart("draft", mobileKindDraft, 0, 0).Data},
		{Event: "remove", Data: []byte(`{"id":"a.0"}`)},
	}
	want := []string{"status", "a.1", "a.1", "draft"}
	if got := mobileStreamLiveIDs(events); !slices.Equal(got, want) {
		t.Errorf("live IDs = %v, want %v", got, want)
	}
	if got := mobileStreamLiveIDs(nil); got != nil {
		t.Errorf("live IDs of no events = %v, want none", got)
	}
}

// S11: stream and history answer not_open until the session is opened, and the
// methods and paths of 3章 are routed as specified. No Host is started here,
// so an unchanged home is all the test needs.
func TestMobileStreamRoutes(t *testing.T) {
	home := mobileTestHome(t)
	token, _ := mobileTestDevice(t, home)
	handler := newMobileHandler(home, io.Discard)
	const id = "r-0123456789abcdef.default"

	get := func(t *testing.T, path string) *httptest.ResponseRecorder {
		t.Helper()
		return mobileTestGuardRequest(t, handler, http.MethodGet, path, token)
	}

	t.Run("other paths", func(t *testing.T) {
		for _, path := range []string{"/sessions/" + id, "/sessions/" + id + "/other", "/sessions//stream"} {
			recorder := get(t, path)
			if recorder.Code != http.StatusNotFound {
				t.Errorf("GET %s status = %d, want %d", path, recorder.Code, http.StatusNotFound)
			}
			body := mobileTestErrorBody(t, recorder.Body.Bytes())
			if body["error"] != "not_found" {
				t.Errorf("GET %s error = %q, want %q", path, body["error"], "not_found")
			}
		}
	})

	t.Run("wrong methods", func(t *testing.T) {
		probes := []struct {
			method, path, message string
		}{
			{http.MethodPost, "/sessions", "この経路では GET だけを使えます"},
			{http.MethodGet, "/sessions/" + id + "/open", "この経路では POST だけを使えます"},
			{http.MethodPost, "/sessions/" + id + "/stream", "この経路では GET だけを使えます"},
			{http.MethodPost, "/sessions/" + id + "/history", "この経路では GET だけを使えます"},
		}
		for _, probe := range probes {
			recorder := mobileTestGuardRequest(t, handler, probe.method, probe.path, token)
			if recorder.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s status = %d, want %d", probe.method, probe.path, recorder.Code, http.StatusMethodNotAllowed)
			}
			if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
				t.Errorf("%s %s Content-Type = %q, want %q", probe.method, probe.path, contentType, "application/json")
			}
			body := mobileTestErrorBody(t, recorder.Body.Bytes())
			if body["error"] != "method_not_allowed" || body["message"] != probe.message {
				t.Errorf("%s %s body = %#v, want error method_not_allowed and message %q", probe.method, probe.path, body, probe.message)
			}
		}
	})

	t.Run("not opened", func(t *testing.T) {
		for _, path := range []string{"/sessions/" + id + "/stream", "/sessions/" + id + "/history"} {
			recorder := get(t, path)
			if recorder.Code != http.StatusConflict {
				t.Errorf("GET %s status = %d, want %d", path, recorder.Code, http.StatusConflict)
			}
			if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
				t.Errorf("GET %s Content-Type = %q, want %q", path, contentType, "application/json")
			}
			if cache := recorder.Header().Get("Cache-Control"); cache != "no-store" {
				t.Errorf("GET %s Cache-Control = %q, want %q", path, cache, "no-store")
			}
			body := mobileTestErrorBody(t, recorder.Body.Bytes())
			want := map[string]string{"error": "not_open", "message": "先にセッションを開いてください"}
			if body["error"] != want["error"] || body["message"] != want["message"] {
				t.Errorf("GET %s body = %#v, want %#v", path, body, want)
			}
		}
	})
}

// S12 (the response shape): a history page with no parts is an empty array,
// never null, and carries the parts in the order it was given (10.2).
func TestMobileHistoryReplyShape(t *testing.T) {
	empty, err := json.Marshal(mobileHistoryReplyFor(nil, false))
	if err != nil {
		t.Fatalf("marshal an empty page: %v", err)
	}
	if got, want := string(empty), `{"parts":[],"more":false}`; got != want {
		t.Errorf("empty page = %s, want %s", got, want)
	}

	page, err := json.Marshal(mobileHistoryReplyFor([]mobilePart{
		mobileTestPart("m3.0", mobileKindMessage, 0, 0),
		mobileTestPart("t3.0", mobileKindTools, 0, 0),
	}, true))
	if err != nil {
		t.Fatalf("marshal a page: %v", err)
	}
	want := `{"parts":[{"id":"m3.0","kind":"message"},{"id":"t3.0","kind":"tools"}],"more":true}`
	if got := string(page); got != want {
		t.Errorf("page = %s, want %s", got, want)
	}
}

// S7: a connection that sends nothing gets a comment line, and 9.1's headers
// start the stream.
func TestMobileStreamKeepsAlive(t *testing.T) {
	home := mobileTestHome(t)
	bridge := newMobileBridge(home, io.Discard)
	bridge.keepalive = 20 * time.Millisecond
	const id = "r-0123456789abcdef.default"
	view := &mobileView{
		id:     id,
		epoch:  "5f2c9a1e0b7d4c33",
		serial: 1,
		parts:  []mobilePart{mobileTestPart("status", mobileKindStatus, 1, 1)},
		wake:   make(chan struct{}),
	}
	bridge.mu.Lock()
	bridge.views[id] = view
	bridge.mu.Unlock()

	server := httptest.NewServer(bridge)
	// The handler ends when the request context ends, so cancel before the
	// server waits for it.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(server.Close)
	t.Cleanup(cancel)

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/sessions/"+id+"/stream", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("GET the stream: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if contentType := response.Header.Get("Content-Type"); contentType != "text/event-stream" {
		t.Errorf("Content-Type = %q, want %q", contentType, "text/event-stream")
	}
	if cache := response.Header.Get("Cache-Control"); cache != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cache, "no-store")
	}

	reader := bufio.NewReader(response.Body)
	keepalives := 0
	for keepalives < 2 {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading the stream after %d comment lines: %v", keepalives, err)
		}
		if line == ": keepalive\n" {
			keepalives++
			continue
		}
		// The sync batch of 9.4 comes before the first comment line: the
		// fields of 9.2 and the blank line that ends an event.
		switch {
		case line == "\n", strings.HasPrefix(line, "event: "), strings.HasPrefix(line, "data: "), strings.HasPrefix(line, "id: "):
		default:
			t.Fatalf("stream line %q, want a sync event or a comment line", line)
		}
	}
}

// mobileTestReadStreamEvent reads one event of 9.2 from an open stream: its
// fields up to the empty line that ends it. Comment lines are skipped.
func mobileTestReadStreamEvent(t *testing.T, reader *bufio.Reader) mobileEvent {
	t.Helper()
	var event mobileEvent
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading the stream: %v", err)
		}
		if line == "\n" {
			if event.Event == "" && event.ID == "" && len(event.Data) == 0 {
				// A comment line or a stray empty line; keep reading.
				continue
			}
			return event
		}
		switch {
		case strings.HasPrefix(line, "event: "):
			event.Event = strings.TrimSuffix(strings.TrimPrefix(line, "event: "), "\n")
		case strings.HasPrefix(line, "data: "):
			event.Data = []byte(strings.TrimSuffix(strings.TrimPrefix(line, "data: "), "\n"))
		case strings.HasPrefix(line, "id: "):
			event.ID = strings.TrimSuffix(strings.TrimPrefix(line, "id: "), "\n")
		case strings.HasPrefix(line, ":"):
			// A comment line of 9.6.
		default:
			t.Fatalf("stream line %q is not an event field", line)
		}
	}
}

// S2, S4 (delivery): a rebuild while a stream is open writes its batch out,
// even when it happens while the connection waits for the next change (9.1,
// 9.3).
func TestMobileStreamDeliversChanges(t *testing.T) {
	home := mobileTestHome(t)
	bridge := newMobileBridge(home, io.Discard)
	// The comment line of 9.6 must not mix into the events here.
	bridge.keepalive = time.Hour
	const id = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	view := &mobileView{
		id:     id,
		epoch:  epoch,
		serial: 1,
		parts:  []mobilePart{mobileTestPart("status", mobileKindStatus, 1, 1)},
		wake:   make(chan struct{}),
	}
	bridge.mu.Lock()
	bridge.views[id] = view
	bridge.mu.Unlock()

	server := httptest.NewServer(bridge)
	// The handler ends when the request context ends, so cancel before the
	// server waits for it.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(server.Close)
	t.Cleanup(cancel)

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/sessions/"+id+"/stream", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("GET the stream: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	reader := bufio.NewReader(response.Body)

	// The sync batch ends with the event that carries the ID (9.4).
	for {
		event := mobileTestReadStreamEvent(t, reader)
		if event.ID != "" {
			break
		}
	}

	// A rebuild of 7.3: the parts change, the change number advances, and the
	// wake channel of the waiting connection is closed and replaced.
	added := mobileTestPart("m1.0", mobileKindMessage, 2, 2)
	view.mu.Lock()
	view.parts = append([]mobilePart{added}, view.parts...)
	view.serial = 2
	close(view.wake)
	view.wake = make(chan struct{})
	view.mu.Unlock()

	var batch []mobileEvent
	for {
		event := mobileTestReadStreamEvent(t, reader)
		batch = append(batch, event)
		if event.ID != "" {
			break
		}
	}
	if len(batch) == 0 {
		t.Fatal("no event after the rebuild, want the add")
	}
	if batch[0].Event != "add" || string(batch[0].Data) != string(added.Data) {
		t.Errorf("first event after the rebuild = %s %s, want add %s", batch[0].Event, batch[0].Data, added.Data)
	}
	if got, want := batch[len(batch)-1].ID, mobileEventID(epoch, 2); got != want {
		t.Errorf("last event ID = %q, want %q", got, want)
	}
}

// mobileTestShown is one event of 9.2 reduced to what the app reads first: the
// event name and the id and kind its data carries.
type mobileTestShown struct {
	Event string
	ID    string
	Kind  string
}

// mobileTestSnapshots is a view's snapshot, swappable while the view runs: the
// replacement of take that keeps a stream test without a Host (7.3).
type mobileTestSnapshots struct {
	mu       sync.Mutex
	snapshot tui.Snapshot
}

func (s *mobileTestSnapshots) take() tui.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshot
}

func (s *mobileTestSnapshots) set(snapshot tui.Snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshot = snapshot
}

// mobileTestSnapshot is a connected, running snapshot with these entries.
func mobileTestSnapshot(entries ...tui.Entry) tui.Snapshot {
	return tui.Snapshot{Connected: true, Running: true, Entries: entries}
}

// mobileTestStreamView opens a view that a snapshot drives instead of a Host,
// rebuilt once so that its parts match the snapshot it starts with (7.3).
func mobileTestStreamView(t *testing.T, id, epoch string, snapshot tui.Snapshot) (*mobileView, *mobileTestSnapshots) {
	t.Helper()
	snapshots := &mobileTestSnapshots{snapshot: snapshot}
	view := &mobileView{
		id:       id,
		epoch:    epoch,
		ctx:      t.Context(),
		stopFunc: func() {},
		wake:     make(chan struct{}),
		take:     snapshots.take,
	}
	view.refresh()
	return view, snapshots
}

// mobileTestStreamBridge puts a view on a bridge and starts a server for it.
func mobileTestStreamBridge(t *testing.T, id string, view *mobileView) *httptest.Server {
	t.Helper()
	bridge := newMobileBridge(mobileTestHome(t), io.Discard)
	// The comment line of 9.6 must not mix into the events here.
	bridge.keepalive = time.Hour
	bridge.mu.Lock()
	bridge.views[id] = view
	bridge.mu.Unlock()
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	return server
}

// mobileTestStreamConnect opens GET /sessions/{id}/stream with the ID the
// connection claims, and returns the reader of its events and the function
// that closes it (9.1, 9.4).
func mobileTestStreamConnect(t *testing.T, server *httptest.Server, id, lastEventID string) (*bufio.Reader, func()) {
	t.Helper()
	// The handler ends when the request context ends, so the close function
	// cancels before the server waits for it.
	ctx, cancel := context.WithCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/sessions/"+id+"/stream", nil)
	if err != nil {
		cancel()
		t.Fatalf("request: %v", err)
	}
	if lastEventID != "" {
		request.Header.Set("Last-Event-ID", lastEventID)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		cancel()
		t.Fatalf("GET the stream: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		cancel()
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	return bufio.NewReader(response.Body), func() {
		response.Body.Close()
		cancel()
	}
}

// mobileTestStreamEvent reads one event of 9.2 without failing the test, so a
// wait for a batch can time out instead of hanging.
func mobileTestStreamEvent(reader *bufio.Reader) (mobileEvent, error) {
	var event mobileEvent
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return mobileEvent{}, err
		}
		if line == "\n" {
			if event.Event == "" && event.ID == "" && len(event.Data) == 0 {
				// A stray empty line or the end of a comment line; keep
				// reading.
				continue
			}
			return event, nil
		}
		switch {
		case strings.HasPrefix(line, "event: "):
			event.Event = strings.TrimSuffix(strings.TrimPrefix(line, "event: "), "\n")
		case strings.HasPrefix(line, "data: "):
			event.Data = []byte(strings.TrimSuffix(strings.TrimPrefix(line, "data: "), "\n"))
		case strings.HasPrefix(line, "id: "):
			event.ID = strings.TrimSuffix(strings.TrimPrefix(line, "id: "), "\n")
		case strings.HasPrefix(line, ":"):
			// A comment line of 9.6.
		default:
			return mobileEvent{}, fmt.Errorf("stream line %q is not an event field", line)
		}
	}
}

// mobileTestStreamBatch reads one batch: every event up to the one that
// carries the ID (9.2). It waits for the events to arrive and fails the test
// instead of hanging when none do.
func mobileTestStreamBatch(t *testing.T, reader *bufio.Reader) []mobileEvent {
	t.Helper()
	type result struct {
		events []mobileEvent
		err    error
	}
	done := make(chan result, 1)
	go func() {
		var events []mobileEvent
		for {
			event, err := mobileTestStreamEvent(reader)
			if err != nil {
				done <- result{err: err}
				return
			}
			events = append(events, event)
			if event.ID != "" {
				done <- result{events: events}
				return
			}
		}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("reading the stream: %v", got.err)
		}
		return got.events
	case <-time.After(10 * time.Second):
		t.Fatal("no batch arrived on the stream")
		return nil
	}
}

// mobileTestShownOf reduces one event to its name and the id and kind of its
// data.
func mobileTestShownOf(t *testing.T, event mobileEvent) mobileTestShown {
	t.Helper()
	var body struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}
	if len(event.Data) != 0 {
		if err := json.Unmarshal(event.Data, &body); err != nil {
			t.Fatalf("event %s data %s: %v", event.Event, event.Data, err)
		}
	}
	return mobileTestShown{Event: event.Event, ID: body.ID, Kind: body.Kind}
}

// mobileTestStreamCheckShown checks a batch in order: which event, on which
// part.
func mobileTestStreamCheckShown(t *testing.T, events []mobileEvent, want []mobileTestShown) {
	t.Helper()
	got := make([]mobileTestShown, 0, len(events))
	for _, event := range events {
		got = append(got, mobileTestShownOf(t, event))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// mobileTestStreamCheckID checks that only the last event of a batch carries
// its ID (9.2).
func mobileTestStreamCheckID(t *testing.T, events []mobileEvent, want string) {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("no event, want a batch")
	}
	for index, event := range events[:len(events)-1] {
		if event.ID != "" {
			t.Errorf("event %d ID = %q, want no ID before the last event", index, event.ID)
		}
	}
	if got := events[len(events)-1].ID; got != want {
		t.Errorf("last event ID = %q, want %q", got, want)
	}
}

// mobileTestPartData is the data of one part built from a snapshot, the way
// the view builds it (8章).
func mobileTestPartData(t *testing.T, snapshot tui.Snapshot, id string) []byte {
	t.Helper()
	parts := mobileParts(snapshot, snapshot.Permissions)
	for _, part := range parts {
		if part.ID == id {
			return part.Data
		}
	}
	t.Fatalf("no part %q in %v", id, mobileTestViewIDs(parts))
	return nil
}

// S1 (7.3, 9.4): a connection that declares nothing gets the whole display:
// reset all, the history parts in their order, then status, approvals and the
// draft, and the ID only on the last event.
func TestMobileStreamS1InitialSync(t *testing.T) {
	const id = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	snapshot := mobileTestSnapshot(
		tui.Entry{Sequence: 1, Role: "user", Text: "hello"},
		tui.Entry{Sequence: 2, Role: "assistant", Text: "hi"},
	)
	view, _ := mobileTestStreamView(t, id, epoch, snapshot)
	server := mobileTestStreamBridge(t, id, view)

	reader, closeStream := mobileTestStreamConnect(t, server, id, "")
	defer closeStream()

	events := mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "reset"},
		{Event: "add", ID: "m1.0", Kind: mobileKindMessage},
		{Event: "add", ID: "m2.0", Kind: mobileKindMessage},
		{Event: "add", ID: mobileStatusID, Kind: mobileKindStatus},
	})
	if got, want := string(events[0].Data), `{"scope":"all"}`; got != want {
		t.Errorf("reset data = %s, want %s", got, want)
	}
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 1))
	for index, partID := range []string{"m1.0", "m2.0", mobileStatusID} {
		if got, want := string(events[index+1].Data), string(mobileTestPartData(t, snapshot, partID)); got != want {
			t.Errorf("event %d data = %s, want %s", index+1, got, want)
		}
	}
}

// S2 (9.3, 9.4): an entry appended to the history reaches an open connection
// as one add, and the change number of the batch advances.
func TestMobileStreamS2Add(t *testing.T) {
	const id = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	first := tui.Entry{Sequence: 1, Role: "user", Text: "hello"}
	view, snapshots := mobileTestStreamView(t, id, epoch, mobileTestSnapshot(first))
	server := mobileTestStreamBridge(t, id, view)

	reader, closeStream := mobileTestStreamConnect(t, server, id, "")
	defer closeStream()
	mobileTestStreamBatch(t, reader)

	second := tui.Entry{Sequence: 2, Role: "assistant", Text: "again"}
	after := mobileTestSnapshot(first, second)
	snapshots.set(after)
	view.refresh()

	events := mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "add", ID: "m2.0", Kind: mobileKindMessage},
	})
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 2))
	if got, want := string(events[0].Data), string(mobileTestPartData(t, after, "m2.0")); got != want {
		t.Errorf("add data = %s, want %s", got, want)
	}
}

// S3 (9.3, 9.4): a change inside an existing tools part reaches an open
// connection as the replace of that part only; the message of the same entry
// stays as it is.
func TestMobileStreamS3Replace(t *testing.T) {
	const id = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	awaiting := tui.Entry{Sequence: 1, Role: "assistant", Text: "checking", Calls: []tui.Receipt{
		{Name: "Read", Target: "main.go", Status: operation.StatusAwaiting},
	}}
	view, snapshots := mobileTestStreamView(t, id, epoch, mobileTestSnapshot(awaiting))
	server := mobileTestStreamBridge(t, id, view)

	reader, closeStream := mobileTestStreamConnect(t, server, id, "")
	defer closeStream()
	mobileTestStreamBatch(t, reader)

	completed := tui.Entry{Sequence: 1, Role: "assistant", Text: "checking", Calls: []tui.Receipt{
		{Name: "Read", Target: "main.go", Status: operation.StatusCompleted},
	}}
	after := mobileTestSnapshot(completed)
	snapshots.set(after)
	view.refresh()

	events := mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "replace", ID: "t1.0", Kind: mobileKindTools},
	})
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 2))
	if got, want := string(events[0].Data), string(mobileTestPartData(t, after, "t1.0")); got != want {
		t.Errorf("replace data = %s, want %s", got, want)
	}
}

// S4 (8.6, 8.7, 9.3): approvals come and go as add and remove, the streaming
// answer as add and replace of the draft, and its arrival in the history
// removes the draft.
func TestMobileStreamS4Approvals(t *testing.T) {
	const id = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	base := mobileTestSnapshot(tui.Entry{Sequence: 1, Role: "user", Text: "hello"})
	// The model runs throughout, so the status part stays as it is and only
	// the approvals and the draft move.
	base.WaitingForModel = true
	view, snapshots := mobileTestStreamView(t, id, epoch, base)
	server := mobileTestStreamBridge(t, id, view)

	reader, closeStream := mobileTestStreamConnect(t, server, id, "")
	defer closeStream()
	mobileTestStreamBatch(t, reader)

	// The approval arrives.
	pending := base
	pending.Permissions = permission.ModeSnapshot{Revision: 1, Pending: []permission.Pending{{ID: "op1", Tool: "Read"}}}
	snapshots.set(pending)
	view.refresh()
	events := mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "add", ID: "a.op1", Kind: mobileKindApproval},
	})
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 2))

	// It is answered.
	snapshots.set(base)
	view.refresh()
	events = mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "remove", ID: "a.op1"},
	})
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 3))
	if got, want := string(events[0].Data), `{"id":"a.op1"}`; got != want {
		t.Errorf("remove data = %s, want %s", got, want)
	}

	// The answer starts to stream.
	streaming := base
	streaming.Progress = &host.Progress{Mode: "streaming", Text: "thinking"}
	snapshots.set(streaming)
	view.refresh()
	events = mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "add", ID: mobileDraftID, Kind: mobileKindDraft},
	})
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 4))

	// The sentence grows.
	grown := base
	grown.Progress = &host.Progress{Mode: "streaming", Text: "thinking more"}
	snapshots.set(grown)
	view.refresh()
	events = mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "replace", ID: mobileDraftID, Kind: mobileKindDraft},
	})
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 5))

	// The answer lands in the history: the add first, then the remove (9.3).
	answered := mobileTestSnapshot(tui.Entry{Sequence: 1, Role: "user", Text: "hello"},
		tui.Entry{Sequence: 2, Role: "assistant", Text: "the answer"})
	answered.WaitingForModel = true
	snapshots.set(answered)
	view.refresh()
	events = mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "add", ID: "m2.0", Kind: mobileKindMessage},
		{Event: "remove", ID: mobileDraftID},
	})
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 6))
}

// S5 (9.4): a connection that declares its ID gets only what changed while it
// was away: the live parts again, and the history parts added or changed after
// the ID it declared.
func TestMobileStreamS5Continuation(t *testing.T) {
	const id = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	awaiting := tui.Entry{Sequence: 1, Role: "assistant", Text: "checking", Calls: []tui.Receipt{
		{Name: "Read", Status: operation.StatusAwaiting},
	}}
	view, snapshots := mobileTestStreamView(t, id, epoch, mobileTestSnapshot(awaiting))
	server := mobileTestStreamBridge(t, id, view)

	reader, closeStream := mobileTestStreamConnect(t, server, id, "")
	first := mobileTestStreamBatch(t, reader)
	if len(first) == 0 {
		t.Fatal("no event in the first sync")
	}
	declared := first[len(first)-1].ID
	closeStream()

	rewritten := tui.Entry{Sequence: 1, Role: "assistant", Text: "checking", Calls: []tui.Receipt{
		{Name: "Read", Status: operation.StatusCompleted},
	}}
	after := mobileTestSnapshot(rewritten, tui.Entry{Sequence: 2, Role: "assistant", Text: "again"})
	snapshots.set(after)
	view.refresh()

	reader, closeStream = mobileTestStreamConnect(t, server, id, declared)
	defer closeStream()
	events := mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "reset"},
		{Event: "add", ID: "m2.0", Kind: mobileKindMessage},
		{Event: "replace", ID: "t1.0", Kind: mobileKindTools},
		{Event: "add", ID: mobileStatusID, Kind: mobileKindStatus},
	})
	if got, want := string(events[0].Data), `{"scope":"live"}`; got != want {
		t.Errorf("reset data = %s, want %s", got, want)
	}
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 2))
}

// S6 (9.4): an ID of another epoch, a change number beyond the display's, or a
// shape that is no ID at all makes the connection take the whole display
// again.
func TestMobileStreamS6FullSync(t *testing.T) {
	const id = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	snapshot := mobileTestSnapshot(tui.Entry{Sequence: 1, Role: "user", Text: "hello"})
	view, _ := mobileTestStreamView(t, id, epoch, snapshot)
	server := mobileTestStreamBridge(t, id, view)

	for _, test := range []struct {
		name        string
		lastEventID string
	}{
		{name: "other epoch", lastEventID: "0123456789abcdef-1"},
		{name: "beyond the display", lastEventID: epoch + "-9"},
		{name: "no shape", lastEventID: "zzz"},
		{name: "no number", lastEventID: epoch},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader, closeStream := mobileTestStreamConnect(t, server, id, test.lastEventID)
			defer closeStream()
			events := mobileTestStreamBatch(t, reader)
			mobileTestStreamCheckShown(t, events, []mobileTestShown{
				{Event: "reset"},
				{Event: "add", ID: "m1.0", Kind: mobileKindMessage},
				{Event: "add", ID: mobileStatusID, Kind: mobileKindStatus},
			})
			if got, want := string(events[0].Data), `{"scope":"all"}`; got != want {
				t.Errorf("reset data = %s, want %s", got, want)
			}
			mobileTestStreamCheckID(t, events, mobileEventID(epoch, 1))
		})
	}
}

// S8 (9.1, 9.3): two connections on one display both get every change, and
// closing one leaves the other connected.
func TestMobileStreamS8TwoConnections(t *testing.T) {
	const id = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	first := tui.Entry{Sequence: 1, Role: "user", Text: "hello"}
	view, snapshots := mobileTestStreamView(t, id, epoch, mobileTestSnapshot(first))
	server := mobileTestStreamBridge(t, id, view)

	one, closeOne := mobileTestStreamConnect(t, server, id, "")
	defer closeOne()
	two, closeTwo := mobileTestStreamConnect(t, server, id, "")
	defer closeTwo()
	mobileTestStreamBatch(t, one)
	mobileTestStreamBatch(t, two)

	// A change reaches both connections.
	second := tui.Entry{Sequence: 2, Role: "assistant", Text: "again"}
	snapshots.set(mobileTestSnapshot(first, second))
	view.refresh()
	want := []mobileTestShown{{Event: "add", ID: "m2.0", Kind: mobileKindMessage}}
	for _, reader := range []*bufio.Reader{one, two} {
		events := mobileTestStreamBatch(t, reader)
		mobileTestStreamCheckShown(t, events, want)
		mobileTestStreamCheckID(t, events, mobileEventID(epoch, 2))
	}

	// Closing the first leaves the second connected and receiving.
	closeOne()
	third := tui.Entry{Sequence: 3, Role: "assistant", Text: "once more"}
	snapshots.set(mobileTestSnapshot(first, second, third))
	view.refresh()
	events := mobileTestStreamBatch(t, two)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "add", ID: "m3.0", Kind: mobileKindMessage},
	})
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 3))
}

// mobileTestPageItems is one page of history: the tail the model reads and the
// page the history route loads at a time (10.1, cmd/internal/tui/history.go).
const mobileTestPageItems = 128

// mobileTestPartWire is one part of 8章 as it comes off the stream or a
// history reply.
type mobileTestPartWire struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Role         string `json:"role"`
	Text         string `json:"text"`
	At           string `json:"at"`
	Connected    bool   `json:"connected"`
	Running      bool   `json:"running"`
	Busy         bool   `json:"busy"`
	OlderHistory bool   `json:"olderHistory"`
	Operation    string `json:"operation"`
	Tool         string `json:"tool"`
	Scope        string `json:"scope"`
}

// mobileTestWireData reads the data of one event into a part.
func mobileTestWireData(t *testing.T, data []byte) mobileTestPartWire {
	t.Helper()
	var part mobileTestPartWire
	if err := json.Unmarshal(data, &part); err != nil {
		t.Fatalf("event data %s: %v", data, err)
	}
	return part
}

// mobileTestHistoryKind reports whether a kind is a history part (8.2).
func mobileTestHistoryKind(kind string) bool {
	return kind == mobileKindMessage || kind == mobileKindTools
}

// mobileTestCollected reads one stream connection in the background, so a test
// can wait for parts without owning the reader and still see every event.
type mobileTestCollected struct {
	mu     sync.Mutex
	events []mobileEvent
	end    error
	wake   chan struct{}
}

func mobileTestCollect(reader *bufio.Reader) *mobileTestCollected {
	collected := &mobileTestCollected{wake: make(chan struct{})}
	go func() {
		for {
			event, err := mobileTestStreamEvent(reader)
			collected.mu.Lock()
			if err != nil {
				collected.end = err
				close(collected.wake)
				collected.mu.Unlock()
				return
			}
			collected.events = append(collected.events, event)
			close(collected.wake)
			collected.wake = make(chan struct{})
			collected.mu.Unlock()
		}
	}()
	return collected
}

// count reports how many events arrived so far.
func (c *mobileTestCollected) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.events)
}

// wait returns every event once ready accepts them at the end of a batch, so
// what the test sees is never half of one rebuild (9.3). The deadline is the
// test's own, not the bridge's.
func (c *mobileTestCollected) wait(t *testing.T, what string, ready func([]mobileEvent) bool) []mobileEvent {
	t.Helper()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		events := append([]mobileEvent(nil), c.events...)
		wake, end := c.wake, c.end
		c.mu.Unlock()
		if len(events) != 0 && events[len(events)-1].ID != "" && ready(events) {
			return events
		}
		if end != nil {
			t.Fatalf("waiting for %s: the stream ended: %v", what, end)
		}
		select {
		case <-wake:
		case <-deadline.C:
			t.Fatalf("waiting for %s: nothing arrived within 30s after %d events", what, len(events))
		}
	}
}

// mobileTestDisplayPart is one part of the display of 9.5.
type mobileTestDisplayPart struct {
	ID   string
	Kind string
	Data []byte
}

// mobileTestDisplay is the app's side of 9.5: the parts in display order.
type mobileTestDisplay struct {
	parts []mobileTestDisplayPart
}

// mobileTestDisplayApply assembles the parts of one or more connections the
// way 9.5 tells the app to.
func mobileTestDisplayApply(t *testing.T, events []mobileEvent) *mobileTestDisplay {
	t.Helper()
	display := &mobileTestDisplay{}
	for _, event := range events {
		display.apply(t, event)
	}
	return display
}

func (d *mobileTestDisplay) apply(t *testing.T, event mobileEvent) {
	t.Helper()
	switch event.Event {
	case "reset":
		var body struct {
			Scope string `json:"scope"`
		}
		if err := json.Unmarshal(event.Data, &body); err != nil {
			t.Fatalf("reset data %s: %v", event.Data, err)
		}
		kept := make([]mobileTestDisplayPart, 0, len(d.parts))
		for _, part := range d.parts {
			if body.Scope != "all" && mobileTestHistoryKind(part.Kind) {
				kept = append(kept, part)
			}
		}
		d.parts = kept
	case "add", "replace":
		part := mobileTestWireData(t, event.Data)
		kept := mobileTestDisplayPart{ID: part.ID, Kind: part.Kind, Data: append([]byte(nil), event.Data...)}
		for index, current := range d.parts {
			if current.ID != part.ID {
				continue
			}
			d.parts[index] = kept
			return
		}
		if event.Event == "replace" {
			// A part the display does not hold is ignored (9.5).
			return
		}
		d.parts = append(d.parts, kept)
	case "remove":
		var body struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(event.Data, &body); err != nil {
			t.Fatalf("remove data %s: %v", event.Data, err)
		}
		kept := make([]mobileTestDisplayPart, 0, len(d.parts))
		for _, part := range d.parts {
			if part.ID != body.ID {
				kept = append(kept, part)
			}
		}
		d.parts = kept
	default:
		t.Fatalf("event %q is not one of 9.2", event.Event)
	}
}

// history returns the history parts in display order.
func (d *mobileTestDisplay) history() []mobileTestDisplayPart {
	var history []mobileTestDisplayPart
	for _, part := range d.parts {
		if mobileTestHistoryKind(part.Kind) {
			history = append(history, part)
		}
	}
	return history
}

// part returns one part of the display.
func (d *mobileTestDisplay) part(id string) (mobileTestDisplayPart, bool) {
	for _, part := range d.parts {
		if part.ID == id {
			return part, true
		}
	}
	return mobileTestDisplayPart{}, false
}

// status returns the status part of the display.
func (d *mobileTestDisplay) status(t *testing.T) mobileTestPartWire {
	t.Helper()
	part, ok := d.part(mobileStatusID)
	if !ok {
		t.Fatalf("the display has no status part: %v", d.ids())
	}
	return mobileTestWireData(t, part.Data)
}

// ids lists the parts of the display for a failure message.
func (d *mobileTestDisplay) ids() []string {
	ids := make([]string, 0, len(d.parts))
	for _, part := range d.parts {
		ids = append(ids, part.ID)
	}
	return ids
}

// mobileTestDisplayCheck checks that two displays hold the same parts in the
// same order, data included.
func mobileTestDisplayCheck(t *testing.T, got, want *mobileTestDisplay) {
	t.Helper()
	if len(got.parts) != len(want.parts) {
		t.Fatalf("the display has %d parts %v, a full sync has %d %v", len(got.parts), got.ids(), len(want.parts), want.ids())
	}
	for index := range got.parts {
		one, two := got.parts[index], want.parts[index]
		if one.ID != two.ID || one.Kind != two.Kind || string(one.Data) != string(two.Data) {
			t.Errorf("part %d = %s %s %s, want %s %s %s", index, one.ID, one.Kind, one.Data, two.ID, two.Kind, two.Data)
		}
	}
}

// mobileTestAdds returns the parts that arrived as add, in order, filtered by
// kind and role when they are not empty.
func mobileTestAdds(t *testing.T, events []mobileEvent, kind, role string) []mobileTestPartWire {
	t.Helper()
	var parts []mobileTestPartWire
	for _, event := range events {
		if event.Event != "add" {
			continue
		}
		part := mobileTestWireData(t, event.Data)
		if kind != "" && part.Kind != kind {
			continue
		}
		if role != "" && part.Role != role {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

// mobileTestHistory asks GET /sessions/{id}/history?before=<before> (10章).
func mobileTestHistory(t *testing.T, server *httptest.Server, id, before string) struct {
	Parts []mobileTestPartWire `json:"parts"`
	More  bool                 `json:"more"`
} {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/sessions/"+id+"/history?before="+before, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("GET the history: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading the history: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("history before %s = %d %s, want 200", before, response.StatusCode, body)
	}
	var reply struct {
		Parts []mobileTestPartWire `json:"parts"`
		More  bool                 `json:"more"`
	}
	if err = json.Unmarshal(body, &reply); err != nil {
		t.Fatalf("history body %s: %v", body, err)
	}
	return reply
}

// mobileTestHistoryBefore checks that every part is a history part before the
// given one and that the parts keep the order of 8.2.
func mobileTestHistoryBefore(t *testing.T, parts []mobileTestPartWire, before string) {
	t.Helper()
	for index, part := range parts {
		if !mobileTestHistoryKind(part.Kind) {
			t.Errorf("part %s is %q, want a history part", part.ID, part.Kind)
		}
		if !mobileHistoryBefore(part.ID, before) {
			t.Errorf("part %s is not before %s", part.ID, before)
		}
		if index == 0 {
			continue
		}
		if !mobileHistoryBefore(parts[index-1].ID, part.ID) {
			t.Errorf("part %s does not follow %s", part.ID, parts[index-1].ID)
		}
	}
}

// mobileTestNoHosts checks that this test left no Host for the target behind.
func mobileTestNoHosts(t *testing.T, target mobileTarget) {
	t.Helper()
	if pids := mobileTestSocketHosts(t, target); len(pids) != 0 {
		t.Errorf("Hosts are still serving %s: %v", target.socket, pids)
	}
}

// S9 (7章, 9.4): a session the PC opened is streamed from the real Host. Its
// history arrives as parts after reset all, and an input this test sends to
// the Host arrives as the message of the user and the message of the model.
func TestMobileStreamS9HostHistory(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	id := target.state + "." + target.name
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, true); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, id)
	reader, closeStream := mobileTestStreamConnect(t, server.server, id, "")
	defer closeStream()
	collected := mobileTestCollect(reader)

	// The PC's turn is the Host's history: reset all, the messages, status.
	events := collected.wait(t, "the Host's history", func(events []mobileEvent) bool {
		display := mobileTestDisplayApply(t, events)
		if _, ok := display.part(mobileStatusID); !ok {
			return false
		}
		return len(mobileTestAdds(t, events, mobileKindMessage, "you")) > 0 &&
			len(mobileTestAdds(t, events, mobileKindMessage, "agent")) > 0
	})
	if events[0].Event != "reset" {
		t.Fatalf("first event = %s, want a reset", events[0].Event)
	}
	if got, want := string(events[0].Data), `{"scope":"all"}`; got != want {
		t.Errorf("reset data = %s, want %s", got, want)
	}
	pc := mobileTestAdds(t, events, mobileKindMessage, "you")
	if len(pc) != 1 || pc[0].Text != "こんにちは" {
		t.Errorf("the PC's messages = %+v, want one %q", pc, "こんにちは")
	}
	answer := mobileTestAdds(t, events, mobileKindMessage, "agent")
	if len(answer) != 1 || answer[0].Text != "mobile host response" {
		t.Errorf("the model's messages = %+v, want one %q", answer, "mobile host response")
	}
	display := mobileTestDisplayApply(t, events)
	if status := display.status(t); !status.Connected || !status.Running {
		t.Errorf("status = %+v, want connected and running", status)
	}

	// The input goes to the Host, not through the bridge.
	mark := collected.count()
	client := gateway.NewClient(target.socket)
	defer client.Close()
	view := mobileTestInspect(t, target, target.name)
	if !view.Running {
		t.Fatalf("session %s is not running", target.name)
	}
	submitInteractive(t, client, view, "s9-input", "S9 input")
	after := collected.wait(t, "the messages of the new turn", func(events []mobileEvent) bool {
		return len(mobileTestAdds(t, events[mark:], mobileKindMessage, "you")) > 0 &&
			len(mobileTestAdds(t, events[mark:], mobileKindMessage, "agent")) > 0
	})

	youAt, agentAt := -1, -1
	var input mobileTestPartWire
	for index, event := range after[mark:] {
		if event.Event != "add" {
			continue
		}
		current := mobileTestWireData(t, event.Data)
		if current.Kind != mobileKindMessage || current.Role != "you" || current.Text != "S9 input" {
			continue
		}
		youAt, input = index, current
		break
	}
	if youAt < 0 {
		t.Fatalf("no message %q arrived on the stream: %v", "S9 input", after[mark:])
	}
	if _, ok := display.part(input.ID); ok {
		t.Errorf("part %s was already in the display", input.ID)
	}
	for index, event := range after[mark:] {
		if index <= youAt || event.Event != "add" {
			continue
		}
		if current := mobileTestWireData(t, event.Data); current.Kind == mobileKindMessage && current.Role == "agent" {
			agentAt = index
			break
		}
	}
	if agentAt < 0 {
		t.Fatalf("the model's message did not follow the user's: %v", after[mark:])
	}

	mobileTestStopHosts(t, target)
	mobileTestNoHosts(t, target)
}

// S10 (9.4, 9.5): a connection that comes back with the ID it last saw gets
// only what happened while it was away, after reset live. Assembled the way
// 9.5 tells the app to, the two connections show what one full sync shows.
func TestMobileStreamS10Reconnect(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	id := target.state + "." + target.name
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	if _, starts := mobileTestWrapperRun(t, target, true); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, id)
	reader, closeStream := mobileTestStreamConnect(t, server.server, id, "")
	collected := mobileTestCollect(reader)
	first := collected.wait(t, "the whole display", func(events []mobileEvent) bool {
		display := mobileTestDisplayApply(t, events)
		if _, ok := display.part(mobileStatusID); !ok {
			return false
		}
		return len(display.history()) > 0 && len(mobileTestAdds(t, events, mobileKindMessage, "agent")) > 0
	})
	declared := ""
	for _, event := range first {
		if event.ID != "" {
			declared = event.ID
		}
	}
	if declared == "" {
		t.Fatal("the sync carried no event ID")
	}
	before := mobileTestDisplayApply(t, first)
	closeStream()

	// While the connection is gone the Host gets an input from this test.
	client := gateway.NewClient(target.socket)
	defer client.Close()
	view := mobileTestInspect(t, target, target.name)
	submitInteractive(t, client, view, "s10-input", "S10 input")
	// Wait for the turn itself; the bridge is not connected and cannot help.
	inspectInteractive(t, client, session.ID(target.name), func(v host.View) bool {
		return responseCount(v) >= 2
	})
	// The Host's record is ahead of the bridge's display: tui.Watch and the
	// rebuild of 7.1, 7.3 catch up afterwards. Wait until the bridge's own
	// display shows the finished second turn too, so the reconnect sees all of
	// it already there.
	bridgeView := server.bridge.view(id)
	if bridgeView == nil {
		t.Fatalf("session %s is not open in the bridge", id)
	}
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for {
		wake := bridgeView.changed()
		parts, _, _ := bridgeView.state()
		finished, agentShown := false, false
		for _, part := range parts {
			switch part.ID {
			case mobileStatusID:
				finished = !mobileTestWireData(t, part.Data).Busy
			case "m10.0":
				wire := mobileTestWireData(t, part.Data)
				agentShown = wire.Kind == mobileKindMessage && wire.Role == "agent"
			}
		}
		if finished && agentShown {
			break
		}
		select {
		case <-wake:
		case <-deadline.C:
			t.Fatalf("waiting for the display of %s to show the finished second turn: %v", id, mobileTestViewIDs(parts))
		}
	}

	reader, closeAgain := mobileTestStreamConnect(t, server.server, id, declared)
	second := mobileTestCollect(reader)
	continued := second.wait(t, "the messages missed while away", func(events []mobileEvent) bool {
		display := mobileTestDisplayApply(t, events)
		status, ok := display.part(mobileStatusID)
		if !ok || mobileTestWireData(t, status.Data).Busy {
			return false
		}
		return len(mobileTestAdds(t, events, mobileKindMessage, "you")) > 0 &&
			len(mobileTestAdds(t, events, mobileKindMessage, "agent")) > 0
	})
	if continued[0].Event != "reset" {
		t.Fatalf("first event = %s, want a reset", continued[0].Event)
	}
	if got, want := string(continued[0].Data), `{"scope":"live"}`; got != want {
		t.Errorf("reset data = %s, want %s", got, want)
	}
	for _, event := range continued {
		if event.Event != "replace" {
			continue
		}
		if part := mobileTestWireData(t, event.Data); mobileTestHistoryKind(part.Kind) {
			t.Errorf("history part %s came as replace, want only what is new", part.ID)
		}
	}
	missed := mobileTestAdds(t, continued, mobileKindMessage, "you")
	if len(missed) != 1 || missed[0].Text != "S10 input" {
		t.Errorf("the messages missed while away = %+v, want one %q", missed, "S10 input")
	}
	if _, ok := before.part(missed[0].ID); ok {
		t.Errorf("part %s was already on the first connection", missed[0].ID)
	}
	if len(mobileTestAdds(t, continued, mobileKindMessage, "agent")) != 1 {
		t.Errorf("the model's message of the turn did not come as one add: %v", continued)
	}

	// 9.5: what the two connections make together is what one full sync makes.
	assembled := mobileTestDisplayApply(t, append(append([]mobileEvent{}, first...), continued...))
	freshReader, closeFresh := mobileTestStreamConnect(t, server.server, id, "")
	defer closeFresh()
	fresh := mobileTestStreamBatch(t, freshReader)
	if fresh[0].Event != "reset" {
		t.Fatalf("first event = %s, want a reset", fresh[0].Event)
	}
	if got, want := string(fresh[0].Data), `{"scope":"all"}`; got != want {
		t.Errorf("reset data = %s, want %s", got, want)
	}
	mobileTestDisplayCheck(t, assembled, mobileTestDisplayApply(t, fresh))
	closeAgain()

	mobileTestStopHosts(t, target)
	mobileTestNoHosts(t, target)
}

// mobileTestStatePart is the part with this ID in a display's state.
func mobileTestStatePart(t *testing.T, parts []mobilePart, id string) mobilePart {
	t.Helper()
	for _, part := range parts {
		if part.ID == id {
			return part
		}
	}
	t.Fatalf("no part %q in %v", id, mobileTestViewIDs(parts))
	return mobilePart{}
}

// TestMobileViewOlderKeepsNewPartsLive (7.3, 9.3, 10.1): LoadOlder's rebuild
// runs while a newer message reached the snapshot. Only the history part the
// load added is 0/0 and stays off the stream; the newer message was not in the
// display before, so it is new and reaches an open connection.
func TestMobileViewOlderKeepsNewPartsLive(t *testing.T) {
	const id = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	held := tui.Entry{Sequence: 5, Role: "assistant", Text: "five"}
	view, snapshots := mobileTestStreamView(t, id, epoch, mobileTestSnapshot(held))
	server := mobileTestStreamBridge(t, id, view)

	reader, closeStream := mobileTestStreamConnect(t, server, id, "")
	defer closeStream()
	mobileTestStreamBatch(t, reader)

	// The older page brings m1.0; Watch delivered m9.0 meanwhile.
	older := tui.Entry{Sequence: 1, Role: "user", Text: "one"}
	newer := tui.Entry{Sequence: 9, Role: "assistant", Text: "nine"}
	snapshots.set(mobileTestSnapshot(older, held, newer))
	view.refreshOlder()

	parts, serial, _ := view.state()
	mobileTestViewCheckIDs(t, parts, []string{"m1.0", "m5.0", "m9.0", mobileStatusID})
	if got, want := serial, uint64(2); got != want {
		t.Errorf("change number = %d, want %d", got, want)
	}
	if part := mobileTestStatePart(t, parts, "m1.0"); part.Created != 0 || part.Changed != 0 {
		t.Errorf("m1.0 = %d/%d, want 0/0: the older page added it", part.Created, part.Changed)
	}
	if part := mobileTestStatePart(t, parts, "m9.0"); part.Created != serial || part.Changed != serial {
		t.Errorf("m9.0 = %d/%d, want %d/%d: it is new, not older history", part.Created, part.Changed, serial, serial)
	}

	events := mobileTestStreamBatch(t, reader)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "add", ID: "m9.0", Kind: mobileKindMessage},
	})
	mobileTestStreamCheckID(t, events, mobileEventID(epoch, 2))
}

// S12 (10章, 9.3): a session longer than a page of history reports older
// history, the history route answers it in order with `more`, those parts stay
// off the stream, and a connection opened afterwards sees them in its sync.
func TestMobileStreamS12OlderHistory(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	id := target.state + "." + target.name
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	mobileTestSeedStreamHistory(t, target)
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}

	client := gateway.NewClient(target.socket)
	defer client.Close()
	tailView, err := client.InspectBefore(t.Context(), session.ID(target.name), 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !tailView.Running || int(tailView.History.NextAfter) <= 3*mobileTestPageItems {
		t.Fatalf("Host running=%v, items=%d, want over three history pages", tailView.Running, tailView.History.NextAfter)
	}

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, id)
	reader, closeStream := mobileTestStreamConnect(t, server.server, id, "")
	defer closeStream()
	collected := mobileTestCollect(reader)
	events := collected.wait(t, "the tail page with older history", func(events []mobileEvent) bool {
		display := mobileTestDisplayApply(t, events)
		status, ok := display.part(mobileStatusID)
		return ok && mobileTestWireData(t, status.Data).OlderHistory
	})
	display := mobileTestDisplayApply(t, events)
	tail := display.history()
	if len(tail) == 0 {
		t.Fatalf("the tail page has no history part: %v", display.ids())
	}
	if status := display.status(t); !status.Running {
		t.Errorf("status = %+v, want running", status)
	}

	// Read the history before the oldest part of the tail page to its end.
	mark := collected.count()
	before := tail[0].ID
	oldest := before
	var older []mobileTestPartWire
	for page := 0; ; page++ {
		if page == 8 {
			t.Fatalf("the history still has more after 8 pages")
		}
		reply := mobileTestHistory(t, server.server, id, before)
		mobileTestHistoryBefore(t, reply.Parts, before)
		if page == 0 && !reply.More {
			t.Errorf("more = false on the first page, want true until the history is read")
		}
		if reply.More && len(reply.Parts) == 0 {
			t.Fatalf("more = true but no part came back before %s", before)
		}
		older = append(older, reply.Parts...)
		if len(reply.Parts) != 0 {
			oldest = reply.Parts[0].ID
		}
		if !reply.More {
			break
		}
		before = reply.Parts[0].ID
	}
	if len(older) == 0 {
		t.Errorf("no older part came back")
	}

	// None of them streams: only status says the history is read (9.3).
	after := collected.wait(t, "the status of the older history", func(events []mobileEvent) bool {
		display := mobileTestDisplayApply(t, events)
		status, ok := display.part(mobileStatusID)
		return ok && !mobileTestWireData(t, status.Data).OlderHistory
	})
	if len(after) == mark {
		t.Fatalf("no event after the history was read")
	}
	for _, event := range after[mark:] {
		part := mobileTestWireData(t, event.Data)
		if mobileTestHistoryKind(part.Kind) {
			t.Errorf("older part %s came on the stream as %s", part.ID, event.Event)
		}
		if event.Event != "replace" || part.ID != mobileStatusID {
			t.Errorf("event %s for %s came with the older history, want only the status replace", event.Event, part.ID)
		}
	}

	// Everything that was read is history the display now holds.
	reader, closeFresh := mobileTestStreamConnect(t, server.server, id, "")
	defer closeFresh()
	fresh := mobileTestStreamBatch(t, reader)
	if got, want := string(fresh[0].Data), `{"scope":"all"}`; got != want {
		t.Errorf("reset data = %s, want %s", got, want)
	}
	whole := mobileTestDisplayApply(t, fresh)
	if got, want := len(whole.history()), len(tail)+len(older); got != want {
		t.Errorf("the full sync has %d history parts, the tail page and the older pages %d", got, want)
	}
	added := make(map[string]bool, len(fresh))
	for _, part := range mobileTestAdds(t, fresh, "", "") {
		added[part.ID] = true
	}
	for _, part := range older {
		if !added[part.ID] {
			t.Errorf("the full sync misses the older part %s", part.ID)
		}
	}

	// Nothing is left before the oldest part: an empty array, not null (10.2).
	empty := mobileTestHistory(t, server.server, id, oldest)
	if empty.More {
		t.Errorf("more = true before the oldest part %s", oldest)
	}
	if empty.Parts == nil {
		t.Errorf("parts = null, want an empty array")
	}
	if len(empty.Parts) != 0 {
		t.Errorf("parts before the oldest part = %v, want none", empty.Parts)
	}

	// The restored session stays live after reading the prefix. The same
	// stream must still deliver a real turn without replaying older messages.
	mark = collected.count()
	submitInteractive(t, client, tailView, "s12-live", "S12 live input")
	collected.wait(t, "the new turn after paging", func(events []mobileEvent) bool {
		users := mobileTestAdds(t, events[mark:], mobileKindMessage, "you")
		answers := mobileTestAdds(t, events[mark:], mobileKindMessage, "agent")
		return len(users) == 1 && users[0].Text == "S12 live input" && len(answers) == 1 && answers[0].Text == "mobile host response"
	})

	mobileTestStopHosts(t, target)
	mobileTestNoHosts(t, target)
}

// S13 (7.1, 7.4, 8.6): another client holds the permission control right while
// the bridge streams the session. The bridge does not take that right, so the
// other client's approval goes through, and the pending approval reaches the
// stream as a part of 8.6.
func TestMobileStreamS13OtherClientApproval(t *testing.T) {
	home, target := mobileTestShortTarget(t, "default")
	id := target.state + "." + target.name
	mobileTestHostSetup(t, home, target)
	mobileTestTrackHosts(t, target)
	mobileTestRemoveSession(t, target)
	effect := filepath.Join(target.workspace, "mobile-approved.txt")
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var outputs []any
		if calls.Add(1) == 1 {
			// The tool of the approval; the mode is asked, so it waits.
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
	// The ceiling and the modes of the hand example; the mode itself is set by
	// the other client below, not by the bridge.
	mobileTestRuntimeConfig(t, target, humanModeConfiguration(codexServeConfiguration(target.workspace, endpoint.URL)))
	if _, starts := mobileTestWrapperRun(t, target, false); starts != 1 {
		t.Fatalf("the wrapper started %d Hosts, want 1", starts)
	}

	// The other client takes the right to decide, before the bridge streams.
	client := gateway.NewClient(target.socket)
	defer client.Close()
	opened := inspectInteractive(t, client, session.ID(target.name), func(v host.View) bool {
		return v.Running
	})
	control, err := client.WatchPermissions(t.Context(), session.ID(target.name), opened.Generation)
	if err != nil {
		t.Fatalf("the other client did not get the permission control: %v", err)
	}
	defer control.Cancel()
	setGatewayHumanMode(t, control, permission.Ask)

	server := mobileTestServe(t, home)
	mobileTestOpenOK(t, server, id)
	reader, closeStream := mobileTestStreamConnect(t, server.server, id, "")
	defer closeStream()
	collected := mobileTestCollect(reader)
	collected.wait(t, "the first display", func(events []mobileEvent) bool {
		display := mobileTestDisplayApply(t, events)
		status, ok := display.part(mobileStatusID)
		return ok && mobileTestWireData(t, status.Data).Connected
	})

	submitInteractive(t, client, opened, "s13-input", "S13 input")
	events := collected.wait(t, "the pending approval", func(events []mobileEvent) bool {
		return len(mobileTestAdds(t, events, mobileKindApproval, "")) > 0
	})
	pending := mobileTestAdds(t, events, mobileKindApproval, "")[0]
	if pending.ID == "" || pending.Operation == "" {
		t.Errorf("the approval part = %+v, want an id and an operation", pending)
	}
	if pending.Tool != "Bash" {
		t.Errorf("the approval tool = %q, want %q", pending.Tool, "Bash")
	}
	if _, err := os.Stat(effect); !os.IsNotExist(err) {
		t.Fatalf("the tool ran before the approval: %v", err)
	}

	decision := inspectInteractive(t, client, session.ID(target.name), func(v host.View) bool {
		if v.Failure != "" {
			t.Fatal(v.Failure)
		}
		return len(v.Permissions.Pending) == 1
	})
	if got := decision.Permissions.Pending[0].ID; got != pending.Operation {
		t.Errorf("the pending operation = %s, the streamed approval = %s", got, pending.Operation)
	}
	if _, err = control.Request(t.Context(), permission.ControlRequest{Action: "decide", Expected: decision.Permissions.Revision, Operation: decision.Permissions.Pending[0].ID, Allow: true}); err != nil {
		t.Fatalf("the other client's approval did not go through: %v", err)
	}
	end := inspectInteractive(t, client, session.ID(target.name), func(v host.View) bool {
		if v.Failure != "" {
			t.Fatal(v.Failure)
		}
		for _, op := range v.Operations {
			if op.ToolName == "Bash" && op.Status == operation.StatusCompleted {
				return true
			}
		}
		return false
	})
	approved := false
	for _, op := range end.Operations {
		if op.ToolName == "Bash" && op.Status == operation.StatusCompleted && op.Permission != nil && op.Denial == nil {
			approved = true
		}
	}
	if !approved {
		t.Errorf("operations = %+v, want the Bash operation completed with its permission", end.Operations)
	}
	if content, err := os.ReadFile(effect); err != nil || string(content) != "approved" {
		t.Errorf("the approved tool wrote %q (%v), want %q", content, err, "approved")
	}

	// The stream showed the approval go away, decided by the other client.
	collected.wait(t, "the decided approval", func(events []mobileEvent) bool {
		for _, event := range events {
			if event.Event != "remove" {
				continue
			}
			if part := mobileTestWireData(t, event.Data); part.ID == pending.ID {
				return true
			}
		}
		return false
	})

	mobileTestStopHosts(t, target)
	mobileTestNoHosts(t, target)
}

// mobileTestRevokeStreamConnect opens GET /sessions/{id}/stream with a device
// token, and returns the reader of its events and the function that closes it
// (9.1, 9.4).
func mobileTestRevokeStreamConnect(t *testing.T, server *httptest.Server, id, token string) (*bufio.Reader, func()) {
	t.Helper()
	// The handler ends when the request context ends, so the close function
	// cancels before the server waits for it.
	ctx, cancel := context.WithCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/sessions/"+id+"/stream", nil)
	if err != nil {
		cancel()
		t.Fatalf("request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		cancel()
		t.Fatalf("GET the stream: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		cancel()
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	return bufio.NewReader(response.Body), func() {
		response.Body.Close()
		cancel()
	}
}

// T9: revocation denies the next request and ends only the revoked device's
// existing stream, without restarting the bridge or requiring a heartbeat.
func TestMobileRevokeT9EndsOnlyRevokedStream(t *testing.T) {
	home := mobileTestHome(t)
	token, id := mobileTestDevice(t, home)
	otherToken, _ := mobileTestDevice(t, home, "iPad mini")
	const streamID = "r-0123456789abcdef.default"
	const epoch = "5f2c9a1e0b7d4c33"
	first := tui.Entry{Sequence: 1, Role: "user", Text: "hello"}
	view, snapshots := mobileTestStreamView(t, streamID, epoch, mobileTestSnapshot(first))
	bridge := newMobileBridge(home, io.Discard)
	// The comment line of 9.6 must not mix into the events here.
	bridge.keepalive = time.Hour
	bridge.mu.Lock()
	bridge.views[streamID] = view
	bridge.mu.Unlock()
	guard := mobileGuard{auth: mobileAuthFor(home), bridge: bridge, output: io.Discard}
	server := httptest.NewServer(guard)
	t.Cleanup(server.Close)
	t.Cleanup(bridge.close)

	reader, closeStream := mobileTestRevokeStreamConnect(t, server, streamID, token)
	defer closeStream()
	mobileTestStreamBatch(t, reader)
	other, closeOther := mobileTestRevokeStreamConnect(t, server, streamID, otherToken)
	defer closeOther()
	mobileTestStreamBatch(t, other)

	// 6.3: the two lines, and nothing else.
	var revoked strings.Builder
	if err := mobileRunRevoke(mobileAuthFor(home), id, &revoked); err != nil {
		t.Fatalf("mobile revoke: %v", err)
	}
	want := id + "（iPhone）を無効にしました。\n" +
		"この端末の配信は次の登録確認時に終了します。\n"
	if got := revoked.String(); got != want {
		t.Errorf("output of mobile revoke = %q, want %q", got, want)
	}

	// 5.2: the next request is refused without restarting the bridge.
	recorder := mobileTestGuardRequest(t, guard, http.MethodGet, "/sessions", token)
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if body := mobileTestErrorBody(t, recorder.Body.Bytes()); body["error"] != "unauthorized" {
		t.Errorf("error = %q, want %q", body["error"], "unauthorized")
	}

	// The other device is still paired.
	recorder = mobileTestGuardRequest(t, guard, http.MethodGet, "/sessions", otherToken)
	if recorder.Code != http.StatusOK {
		t.Errorf("the other device status = %d, want %d", recorder.Code, http.StatusOK)
	}

	closed := make(chan error, 1)
	go func() { _, err := reader.ReadByte(); closed <- err }()
	select {
	case err := <-closed:
		if err != io.EOF {
			t.Fatalf("revoked stream ended with %v, want EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the revoked stream did not close")
	}

	// The other device's established stream still receives the next update.
	second := tui.Entry{Sequence: 2, Role: "assistant", Text: "again"}
	after := mobileTestSnapshot(first, second)
	snapshots.set(after)
	view.refresh()
	events := mobileTestStreamBatch(t, other)
	mobileTestStreamCheckShown(t, events, []mobileTestShown{
		{Event: "add", ID: "m2.0", Kind: mobileKindMessage},
	})
	if got, want := string(events[0].Data), string(mobileTestPartData(t, after, "m2.0")); got != want {
		t.Errorf("add data = %s, want %s", got, want)
	}
}
