//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

type mobileTailReader struct {
	*mobileNotifyFake
	tails   int
	failure error
}

func (r *mobileTailReader) InspectBefore(_ context.Context, id session.ID, before sessionstore.Sequence, limit int) (host.View, error) {
	r.tails++
	if before != 0 || limit != 1 || string(id) != r.name {
		return host.View{}, errors.New("expected tail of selected session")
	}
	if r.failure != nil {
		return host.View{}, r.failure
	}
	v := host.View{Running: r.running, Generation: r.generation, HistoryState: &host.HistoryState{Background: true}}
	v.History.NextAfter = sessionstore.Sequence(len(r.items))
	if len(r.items) > 0 {
		v.History.Items = r.items[len(r.items)-1:]
	}
	v.Permissions.Pending = r.pending
	return v, nil
}

func TestMobileNotifyReconnectTailAndDelta(t *testing.T) {
	n := &mobileNotifier{}
	sub := &mobileNotifySub{events: make(chan mobileNotifyEvent, 8)}
	run := &mobileNotifyRun{subs: map[*mobileNotifySub]struct{}{sub: {}}}
	f := &mobileNotifyFake{state: "r-0123456789abcdef", name: "chat", items: make([]host.HistoryItem, 10000), generation: "first", running: true}
	f.items[0] = mobileNotifyInput(1, inbox.InputPeer)
	f.items[9999] = mobileNotifyMessage(10000, "old")
	f.setPending("old")
	id := mobileSessionID(f.state, f.name)
	states := map[string]*mobileNotifyState{}
	observe := func(reader mobileNotifyReader) { n.observeReader(t.Context(), run, states, f.session(), reader) }

	observe(f)
	if len(f.calls) != 79 || states[id] == nil || states[id].after != 10000 {
		t.Fatalf("legacy reader: %d pages, state %+v", len(f.calls), states[id])
	}
	f.calls = nil
	r := &mobileTailReader{mobileNotifyFake: f}
	for connection := 1; connection <= 2; connection++ {
		clear(states)
		observe(r)
		if r.tails != connection || len(f.calls) != 0 || len(sub.events) != 0 || states[id] == nil || states[id].after != 10000 || !states[id].background {
			t.Fatalf("connection %d: tails %d forward %v events %d state %+v", connection, r.tails, f.calls, len(sub.events), states[id])
		}
	}
	f.add(mobileNotifyMessage(10001, "background"))
	observe(r)
	if len(f.calls) != 1 || f.calls[0] != 10000 || len(sub.events) != 0 {
		t.Fatalf("first delta %v, events %d", f.calls, len(sub.events))
	}
	f.add(mobileNotifyInput(10002, inbox.InputExternal), mobileNotifyMessage(10003, "new"))
	f.setPending("old", "new")
	observe(r)
	observe(r)
	if len(sub.events) != 2 || (<-sub.events).Kind != mobileNotifyTurn || (<-sub.events).Kind != mobileNotifyApproval {
		t.Fatal("expected one new turn and one new approval")
	}
	f.setGeneration("next")
	f.add(mobileNotifyMessage(10004, "restart"))
	observe(r)
	if r.tails != 3 || states[id] == nil || states[id].generation != "next" || states[id].after != 10004 || len(sub.events) != 0 {
		t.Fatalf("restart: %d tails, state %+v", r.tails, states[id])
	}
	n.list = func(context.Context) ([]mobileSession, error) { return nil, nil }
	n.round(t.Context(), run, states)
	if len(states) != 0 {
		t.Fatal("removed session still observed")
	}
	f.calls = nil
	r.failure = errors.New("disconnected")
	observe(r)
	if len(states) != 0 || len(f.calls) != 0 {
		t.Fatal("transient error triggered a full read")
	}
	r.failure = &gateway.Error{Code: "unknown_method"}
	observe(r)
	if len(f.calls) != 79 || states[id] == nil || states[id].after != 10004 || len(sub.events) != 0 {
		t.Fatal("legacy gateway did not seed silently")
	}
}

func TestMobileNotifyRejectsBrokenPage(t *testing.T) {
	n := &mobileNotifier{}
	reader := &mobileNotifyFake{name: "chat", generation: "new", running: true, items: []host.HistoryItem{mobileNotifyMessage(1, "earlier")}}
	first := host.View{Running: true, Generation: "old", History: host.HistoryPage{More: true, NextAfter: 1}}
	if _, err := n.read(t.Context(), reader, reader.session(), &mobileNotifyState{generation: "old"}, nil, first); err == nil {
		t.Fatal("mixed two generations")
	}
	first.History.NextAfter = 0
	reader.calls = nil
	if _, err := n.read(t.Context(), reader, reader.session(), &mobileNotifyState{generation: "old"}, nil, first); err == nil || len(reader.calls) > 0 {
		t.Fatal("followed non-advancing cursor")
	}
}
