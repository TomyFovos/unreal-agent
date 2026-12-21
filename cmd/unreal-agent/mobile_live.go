//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/usage"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

const (
	mobileSpendWatchInterval     = 15 * time.Second
	mobileSubscriptionRetryDelay = time.Second
)

// mobileLiveState is what the open chat streams observed from the Host.
type mobileLiveState struct {
	spend      []usage.Spend
	childUsage llm.SubscriptionObservations
}

type mobileWatchSubscriptionRequest struct {
	Action            string
	ParentID          session.ID
	SubscriptionAfter *host.ObservationVersion `json:",omitzero"`
}

type mobileWatchSubscriptionReply struct {
	SubscriptionVersion *host.ObservationVersion
	SubscriptionUsage   llm.SubscriptionObservations `json:",omitzero"`
	Error               string                       `json:",omitzero"`
}

func (v *mobileView) liveState() mobileLiveState {
	v.mu.Lock()
	defer v.mu.Unlock()
	return mobileLiveState{spend: v.spend, childUsage: v.childUsage}
}

func (v *mobileView) liveSetSpend(spend []usage.Spend) {
	v.mu.Lock()
	changed := !reflect.DeepEqual(v.spend, spend)
	if changed {
		v.spend = spend
	}
	v.mu.Unlock()
	if changed {
		v.markChanged()
	}
}

func (v *mobileView) liveSetChildUsage(observations llm.SubscriptionObservations) {
	v.mu.Lock()
	changed := !reflect.DeepEqual(v.childUsage, observations)
	if changed {
		v.childUsage = observations
	}
	v.mu.Unlock()
	if changed {
		v.markChanged()
	}
}

// mobileWatchSpend polls the Host's spend report immediately and then at the
// TUI's interval while a chat stream is open. A failed read keeps the last
// successful value.
func (v *mobileView) mobileWatchSpend(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = mobileSpendWatchInterval
	}
	remote := viewer.Remote{ParentID: v.name, Parent: v.reader, Call: v.host.Extension}
	load := func() bool {
		spend, err := remote.Spend(ctx)
		if err != nil {
			return ctx.Err() == nil
		}
		v.liveSetSpend(spend)
		return true
	}
	if !load() {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !load() {
				return
			}
		}
	}
}

// mobileWatchChildSubscriptions keeps the Host's descendant subscription
// observations flowing while a chat stream is open. It uses the Host's
// existing watch_subscription action, the same one the TUI's panel uses.
func (v *mobileView) mobileWatchChildSubscriptions(ctx context.Context) {
	var after host.ObservationVersion
	for {
		if ctx.Err() != nil {
			return
		}
		version, observations, err := v.mobileChildSubscriptions(ctx, after)
		if err == nil {
			after = version
			v.liveSetChildUsage(observations)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(mobileSubscriptionRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (v *mobileView) mobileChildSubscriptions(ctx context.Context, after host.ObservationVersion) (host.ObservationVersion, llm.SubscriptionObservations, error) {
	request := mobileWatchSubscriptionRequest{
		Action:            "watch_subscription",
		ParentID:          v.name,
		SubscriptionAfter: &after,
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return host.ObservationVersion{}, nil, err
	}
	replyData, err := v.host.Extension(ctx, encoded)
	if err != nil {
		return host.ObservationVersion{}, nil, err
	}
	var reply mobileWatchSubscriptionReply
	if err := json.Unmarshal(replyData, &reply); err != nil {
		return host.ObservationVersion{}, nil, err
	}
	if reply.Error != "" {
		return host.ObservationVersion{}, nil, errors.New(reply.Error)
	}
	if reply.SubscriptionVersion == nil {
		return host.ObservationVersion{}, nil, errors.New("watch_subscription: missing version")
	}
	return *reply.SubscriptionVersion, reply.SubscriptionUsage, nil
}
