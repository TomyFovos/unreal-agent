//go:build linux || darwin

package main

import (
	"context"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// mobileEvent is one server-sent event of 9.2. ID is set on the last event of
// a batch only.
type mobileEvent struct {
	Event string
	Data  []byte
	ID    string
}

// mobileHistoryReply is the body of GET /sessions/{id}/history (10.2).
type mobileHistoryReply struct {
	Parts []jsontext.Value `json:"parts"`
	More  bool             `json:"more"`
}

// mobileStream is one stream connection's memory of what it has sent (9.4).
type mobileStream struct {
	view *mobileView
	last uint64
	live []string
}

// batch returns the events for everything that changed since the last batch,
// in the order of 9.3, and the change number they carry.
func (s *mobileStream) batch() ([]mobileEvent, uint64) {
	// The history parts grow or change; the live parts also disappear (8.1).
	history := func(part mobilePart) bool {
		return part.Kind == mobileKindMessage || part.Kind == mobileKindTools
	}
	livePart := func(part mobilePart) bool {
		switch part.Kind {
		case mobileKindStatus, mobileKindApproval, mobileKindDraft:
			return true
		}
		return false
	}
	parts, serial, epoch := s.view.state()
	events := make([]mobileEvent, 0, len(parts))
	// History parts: the adds in history order, then the replaces (9.3).
	for _, part := range parts {
		if history(part) && part.Created > s.last {
			events = append(events, mobileEvent{Event: "add", Data: part.Data})
		}
	}
	for _, part := range parts {
		if history(part) && part.Created <= s.last && part.Changed > s.last {
			events = append(events, mobileEvent{Event: "replace", Data: part.Data})
		}
	}
	// Live parts: the removals in the order this connection sent them, then
	// the adds and replaces in display order (9.3).
	sent := make(map[string]bool, len(s.live))
	for _, id := range s.live {
		sent[id] = true
	}
	shown := make(map[string]bool, len(parts))
	live := make([]string, 0, len(s.live))
	for _, part := range parts {
		if livePart(part) {
			shown[part.ID] = true
			live = append(live, part.ID)
		}
	}
	for _, id := range s.live {
		if shown[id] {
			continue
		}
		data, err := json.Marshal(struct {
			ID string `json:"id"`
		}{ID: id})
		if err != nil {
			// A part ID is plain text, so this cannot happen.
			panic("mobile: cannot encode the ID of a removed part: " + err.Error())
		}
		events = append(events, mobileEvent{Event: "remove", Data: data})
	}
	for _, part := range parts {
		if !livePart(part) {
			continue
		}
		if !sent[part.ID] {
			events = append(events, mobileEvent{Event: "add", Data: part.Data})
			continue
		}
		if part.Changed > s.last {
			events = append(events, mobileEvent{Event: "replace", Data: part.Data})
		}
	}
	if len(events) == 0 {
		// An empty batch changes neither the change number nor the sent
		// parts (9.3).
		return nil, s.last
	}
	s.last = serial
	s.live = live
	events[len(events)-1].ID = mobileEventID(epoch, serial)
	return events, serial
}

// mobileWriteEvents writes one batch of 9.2 and sends it out.
func mobileWriteEvents(w io.Writer, events []mobileEvent) error {
	var batch strings.Builder
	for _, event := range events {
		batch.WriteString("event: ")
		batch.WriteString(event.Event)
		batch.WriteString("\n")
		// The ID comes before the data, as in the example of 9.2.
		if event.ID != "" {
			batch.WriteString("id: ")
			batch.WriteString(event.ID)
			batch.WriteString("\n")
		}
		batch.WriteString("data: ")
		batch.Write(event.Data)
		// The empty line ends the event (9.2).
		batch.WriteString("\n\n")
	}
	if batch.Len() == 0 {
		return nil
	}
	_, err := io.WriteString(w, batch.String())
	return err
}

// mobileEventID formats the ID of a batch (9.3).
func mobileEventID(epoch string, serial uint64) string {
	return epoch + "-" + strconv.FormatUint(serial, 10)
}

// mobileLastEventID reads a Last-Event-ID header (9.4).
func mobileLastEventID(raw string) (epoch string, serial uint64, ok bool) {
	epoch, number, found := strings.Cut(raw, "-")
	if !found || len(epoch) != 16 {
		return "", 0, false
	}
	if _, err := hex.DecodeString(epoch); err != nil {
		return "", 0, false
	}
	serial, err := strconv.ParseUint(number, 10, 64)
	if err != nil {
		return "", 0, false
	}
	return epoch, serial, true
}

// mobileStreamLiveIDs lists the IDs of the live parts a sync sent, in the
// order it sent them (9.4).
func mobileStreamLiveIDs(events []mobileEvent) []string {
	var live []string
	for _, event := range events {
		if event.Event != "add" && event.Event != "replace" {
			continue
		}
		var part struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(event.Data, &part); err != nil {
			continue
		}
		switch part.Kind {
		case mobileKindStatus, mobileKindApproval, mobileKindDraft:
			live = append(live, part.ID)
		}
	}
	return live
}

// sync builds the initial batch of a connection (9.4) and returns the change
// number it carries.
func (v *mobileView) sync(lastEventID string) ([]mobileEvent, uint64) {
	history := func(part mobilePart) bool {
		return part.Kind == mobileKindMessage || part.Kind == mobileKindTools
	}
	v.mu.Lock()
	parts := append([]mobilePart(nil), v.parts...)
	serial := v.serial
	epoch := v.epoch
	v.mu.Unlock()

	events := make([]mobileEvent, 0, len(parts)+1)
	fromEpoch, fromSerial, ok := mobileLastEventID(lastEventID)
	switch {
	case !ok || fromEpoch != epoch || fromSerial > serial:
		// The connection knows nothing this display can continue from, so it
		// takes the whole display again (9.4). The parts are in 8.2 order:
		// the history, then status, approvals and the draft.
		events = append(events, mobileEvent{Event: "reset", Data: []byte(`{"scope":"all"}`)})
		for _, part := range parts {
			events = append(events, mobileEvent{Event: "add", Data: part.Data})
		}
	default:
		events = append(events, mobileEvent{Event: "reset", Data: []byte(`{"scope":"live"}`)})
		for _, part := range parts {
			if history(part) && part.Created > fromSerial {
				events = append(events, mobileEvent{Event: "add", Data: part.Data})
			}
		}
		for _, part := range parts {
			if history(part) && part.Created <= fromSerial && part.Changed > fromSerial {
				events = append(events, mobileEvent{Event: "replace", Data: part.Data})
			}
		}
		for _, part := range parts {
			if !history(part) {
				events = append(events, mobileEvent{Event: "add", Data: part.Data})
			}
		}
	}
	if len(events) != 0 {
		// Only the last event of a batch carries the ID (9.2, 9.4).
		events[len(events)-1].ID = mobileEventID(epoch, serial)
	}
	return events, serial
}

// older reads the history before one part (10章) and reports whether older
// history remains.
func (v *mobileView) older(ctx context.Context, before string) ([]mobilePart, bool, error) {
	if _, _, _, ok := mobileHistoryKey(before); !ok {
		return nil, false, mobileFail("invalid_before", nil)
	}
	// Does the display already hold history before that part (10.1)?
	v.mu.Lock()
	present := false
	for _, part := range v.parts {
		if mobileHistoryBefore(part.ID, before) {
			present = true
			break
		}
	}
	v.mu.Unlock()

	snapshot := v.take()
	if !present && snapshot.OlderDropped && v.reader != nil {
		// LoadOlder takes the model's lock and talks to the Host, so it runs
		// outside v.mu (10.1).
		if err := v.model.LoadOlder(ctx, v.reader); err != nil {
			return nil, false, mobileFail("history_failed", err)
		}
		v.refreshOlder()
		snapshot = v.take()
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	var parts []mobilePart
	for _, part := range v.parts {
		if mobileHistoryBefore(part.ID, before) {
			parts = append(parts, part)
		}
	}
	return parts, snapshot.OlderDropped, nil
}

// mobileHistoryReplyFor builds the body of 10.2 from the parts of a view. An
// empty page is an empty array, never null.
func mobileHistoryReplyFor(parts []mobilePart, more bool) mobileHistoryReply {
	reply := mobileHistoryReply{Parts: make([]jsontext.Value, 0, len(parts)), More: more}
	for _, part := range parts {
		reply.Parts = append(reply.Parts, jsontext.Value(part.Data))
	}
	return reply
}

// serveStream answers GET /sessions/{id}/stream (9章).
func (b *mobileBridge) serveStream(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では GET だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	release := view.subscribe()
	defer release()
	// httptest recorders and the HTTP server both flush; a writer without a
	// flusher still gets every event, only buffered by the transport.
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	fail := func(err error) {
		// The peer is gone or the connection broke; nothing else to send.
		fmt.Fprintf(b.output, "mobile: streaming %s failed: %v\n", id, err)
	}
	events, serial := view.sync(r.Header.Get("Last-Event-ID"))
	if err := mobileWriteEvents(w, events); err != nil {
		fail(err)
		return
	}
	flush()
	stream := &mobileStream{view: view, last: serial, live: mobileStreamLiveIDs(events)}
	ticker := time.NewTicker(b.keepalive)
	defer ticker.Stop()
	for {
		// Read the channel that the next rebuild closes, then build the
		// batch: a rebuild in between closes the channel read here, so the
		// select below returns at once and nothing is missed.
		wake := view.changed()
		pending, _ := stream.batch()
		if len(pending) != 0 {
			if err := mobileWriteEvents(w, pending); err != nil {
				fail(err)
				return
			}
			flush()
		}
		select {
		case <-wake:
		case <-ticker.C:
			// The comment line of 9.6 keeps the connection under the client's
			// idle cut-off.
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				fail(err)
				return
			}
			flush()
		case <-r.Context().Done():
			return
		case <-b.ctx.Done():
			return
		}
	}
}

// serveHistory answers GET /sessions/{id}/history (10章).
func (b *mobileBridge) serveHistory(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では GET だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	parts, more, err := view.older(r.Context(), r.URL.Query().Get("before"))
	if err != nil {
		b.fail(w, r, err)
		return
	}
	mobileReply(w, b.output, http.StatusOK, mobileHistoryReplyFor(parts, more))
}
