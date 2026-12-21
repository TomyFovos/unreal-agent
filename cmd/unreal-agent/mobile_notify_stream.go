//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"time"
)

// serveNotifications answers GET /notifications (4章): the events the watch
// finds, sent to every connected phone in the order it found them.
func (b *mobileBridge) serveNotifications(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では GET だけを使えます"})
		return
	}
	// 3.1: the first connection starts the watch and the last one stops it.
	events, release := b.notify.acquire()
	defer release()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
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
		fmt.Fprintf(b.output, "mobile: streaming the notifications failed: %v\n", err)
	}
	// The headers go out at once: nothing follows them until the first event
	// or comment line, so without this flush the phone waits for one.
	flush()
	ticker := time.NewTicker(b.keepalive)
	defer ticker.Stop()
	for {
		select {
		case event := <-events:
			data, err := json.Marshal(event)
			if err != nil {
				fail(err)
				return
			}
			// 4章: one event is "event: notify" and its JSON, with no "id:"
			// line, so a reconnection receives nothing it missed.
			if _, err = io.WriteString(w, "event: notify\ndata: "+string(data)+"\n\n"); err != nil {
				fail(err)
				return
			}
			flush()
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
