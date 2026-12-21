//go:build linux || darwin

package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// mobileOrchestrationSent is what one connection of
// GET /sessions/{id}/orchestration has sent: the JSON of every agent by ID and
// the JSON of the three parts that always go (5.2).
type mobileOrchestrationSent struct {
	agents map[string]jsontext.Value
	order  jsontext.Value
	loaded jsontext.Value
	hidden jsontext.Value
}

// mobileOrchestrationReply is one update of 5.1: the changed agents, and the
// order, loaded and hidden of every round.
type mobileOrchestrationReply struct {
	Agents []jsontext.Value `json:"agents"`
	Order  []string         `json:"order"`
	Loaded bool             `json:"loaded"`
	Hidden int              `json:"hidden"`
}

// next returns the update to write for round and whether anything changed
// since the last write (5.2). An agent that leaves the order is forgotten, so
// it is sent again when it comes back.
func (s *mobileOrchestrationSent) next(round mobileOrchestrationUpdate) (mobileOrchestrationReply, bool, error) {
	if s.agents == nil {
		s.agents = map[string]jsontext.Value{}
	}
	order := make(map[string]struct{}, len(round.Order))
	for _, id := range round.Order {
		order[id] = struct{}{}
	}
	for id := range s.agents {
		if _, ok := order[id]; !ok {
			delete(s.agents, id)
		}
	}
	reply := mobileOrchestrationReply{
		Agents: make([]jsontext.Value, 0, len(round.Agents)),
		Order:  round.Order,
		Loaded: round.Loaded,
		Hidden: round.Hidden,
	}
	changed := false
	for _, agent := range round.Agents {
		if _, ok := order[agent.ID]; !ok {
			continue
		}
		encoded, err := json.Marshal(agent)
		if err != nil {
			return mobileOrchestrationReply{}, false, err
		}
		if previous, ok := s.agents[agent.ID]; ok && string(previous) == string(encoded) {
			continue
		}
		s.agents[agent.ID] = encoded
		reply.Agents = append(reply.Agents, encoded)
		changed = true
	}
	parts := []struct {
		sent  *jsontext.Value
		value any
	}{
		{&s.order, round.Order},
		{&s.loaded, round.Loaded},
		{&s.hidden, round.Hidden},
	}
	for _, part := range parts {
		encoded, err := json.Marshal(part.value)
		if err != nil {
			return mobileOrchestrationReply{}, false, err
		}
		if string(*part.sent) != string(encoded) {
			*part.sent = encoded
			changed = true
		}
	}
	return reply, changed, nil
}

// serveOrchestration answers GET /sessions/{id}/orchestration (5.1): one
// update as soon as the connection opens, then one whenever a round changed.
func (b *mobileBridge) serveOrchestration(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では GET だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	release := view.subscribePanel()
	defer release()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	fail := func(err error) {
		fmt.Fprintf(b.output, "mobile: streaming the orchestration of %s failed: %v\n", id, err)
	}
	// 5.4: the panel lives only as long as this connection; the client under
	// it belongs to the view, so a reconnection continues its child reads.
	panel := viewer.NewPanel(r.Context(), view.name, view.viewer)
	panel.SetTopologyVisible(true)
	defer panel.Close()
	display := mobileLoadDisplay(view.displayFile)
	sent := &mobileOrchestrationSent{}
	rounds := time.NewTicker(b.orchestration)
	defer rounds.Stop()
	comments := time.NewTicker(b.keepalive)
	defer comments.Stop()
	write := func() bool {
		now := time.Now()
		reply, changed, err := sent.next(mobileBuildOrchestrationDisplaying(view.take(), panel.Snapshot(now), now, display))
		if err != nil {
			fail(err)
			return false
		}
		if !changed {
			return true
		}
		data, err := json.Marshal(reply)
		if err == nil {
			_, err = fmt.Fprintf(w, "event: update\ndata: %s\n\n", data)
		}
		if err != nil {
			fail(err)
			return false
		}
		flush()
		return true
	}
	if !write() {
		return
	}
	for {
		select {
		case <-rounds.C:
			if !write() {
				return
			}
		case <-comments.C:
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
