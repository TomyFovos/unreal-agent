package host

import (
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func TestSubscriptionUsagePublishedFromNewItems(t *testing.T) {
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	var published []llm.SubscriptionObservations
	h := &Host{config: Config{OnSubscriptionUsage: func(delta llm.SubscriptionObservations) {
		published = append(published, delta.Clone())
	}}}
	s := &Session{owner: h, ID: "publish", Generation: "g", running: true, subscribers: map[uint64]chan Event{}}
	percent := 42.0
	activity := sessionstore.Item{Sequence: 1, RecordedAt: at, Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude",
			Subscription: []llm.SubscriptionUsage{{Window: "five_hour", UsedPercent: &percent}}},
	}}
	s.rememberItem(activity, true)
	if len(published) != 1 || len(published[0]) != 1 {
		t.Fatalf("activity did not publish once: %+v", published)
	}
	if got := published[0][0]; got.Provider != "claude" || got.Window != "five_hour" ||
		got.UsedPercent == nil || *got.UsedPercent != percent || !got.ObservedAt.Equal(at) {
		t.Fatalf("activity delta = %+v", got)
	}
	responseAt := at.Add(time.Minute)
	response := sessionstore.Item{Sequence: 2, RecordedAt: responseAt, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{
		TurnID: "turn", Response: llm.Response{Provider: "claude", Stop: llm.StopComplete},
	}}
	s.rememberOwnedItem(response, true)
	if len(published) != 2 || len(published[1]) != 1 {
		t.Fatalf("claude success did not publish once: %+v", published)
	}
	if got := published[1][0]; got.Provider != "claude" || got.Window != "" || !got.ObservedAt.Equal(responseAt) {
		t.Fatalf("claude success delta = %+v", got)
	}
	// Items that record no allowance observation publish nothing.
	s.rememberItem(sessionstore.Item{Sequence: 3, RecordedAt: responseAt, Kind: sessionstore.ItemInput, Data: input("plain", "hello")}, true)
	if len(published) != 2 {
		t.Fatalf("unrelated item published: %+v", published)
	}
	// Restoring history (notify=false) must never publish,
	s.restoreItems([]sessionstore.Item{activity, response})
	if len(published) != 2 {
		t.Fatalf("restored history published: %+v", published)
	}
	// and a nil callback or an unowned Session is safe.
	unconfigured := &Host{}
	(&Session{owner: unconfigured, ID: "nil", running: true, subscribers: map[uint64]chan Event{}}).rememberItem(activity, true)
	(&Session{ID: "orphan", running: true, subscribers: map[uint64]chan Event{}}).rememberItem(activity, true)
}

func TestSubscriptionUsageObserverPublishesOnce(t *testing.T) {
	ctx := t.Context()
	store, err := localfile.New(t.TempDir())
	mustHistory(t, err)
	const id session.ID = "subscription-publish"
	lease, err := store.AcquireWriter(id)
	mustHistory(t, err)
	defer lease.Close()
	snapshot, err := store.Create(ctx, id)
	mustHistory(t, err)
	var mu sync.Mutex
	var published []llm.SubscriptionObservations
	h := &Host{config: Config{OnSubscriptionUsage: func(delta llm.SubscriptionObservations) {
		mu.Lock()
		defer mu.Unlock()
		published = append(published, delta.Clone())
	}}}
	s := &Session{owner: h, ID: id, store: store, snapshot: snapshot, Generation: "g", running: true, subscribers: map[uint64]chan Event{}}
	store.AddObserver(func(itemID session.ID, item sessionstore.Item) {
		if itemID == s.ID {
			s.rememberItem(item, true)
		}
	})
	mustHistory(t, store.AppendHostRecord(ctx, id, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude",
			Subscription: []llm.SubscriptionUsage{{Window: "seven_day", UsedPercent: new(23.0)}}}}))
	mu.Lock()
	defer mu.Unlock()
	if len(published) != 1 || len(published[0]) != 1 {
		t.Fatalf("observer path published %+v", published)
	}
	if got := published[0][0]; got.Provider != "claude" || got.Window != "seven_day" ||
		got.UsedPercent == nil || *got.UsedPercent != 23 {
		t.Fatalf("observed delta = %+v", got)
	}
}
