package agyagent

import (
	"context"
	"encoding/json/v2"
	"os/exec"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

const usageProbeInterval = 5 * time.Minute

// A Client can be recreated for each request. Keep one process-wide slot and
// key the cooldown by the Unreal Session, not agy's ACP session id.
var usageProbes = usageProbeGate{started: make(map[string]time.Time)}

type usageProbeGate struct {
	mu      sync.Mutex
	busy    bool
	started map[string]time.Time
}

func (g *usageProbeGate) reserve(session string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy {
		return false
	}
	if at, ok := g.started[session]; ok && time.Since(at) < usageProbeInterval {
		return false
	}
	g.busy = true
	return true
}

func (g *usageProbeGate) markStart(session string) {
	at := time.Now()
	g.mu.Lock()
	g.started[session] = at
	g.mu.Unlock()
	time.AfterFunc(usageProbeInterval, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.started[session] == at {
			delete(g.started, session)
		}
	})
}

func (g *usageProbeGate) release() {
	g.mu.Lock()
	g.busy = false
	g.mu.Unlock()
}

// startUsageObservation probes `agy usage --json` in the background after a
// turn that sent session/prompt. The probe runs under the background owner's
// lifetime, not the request's, and any failure records nothing.
func startUsageObservation(ctx context.Context, config Config, model llm.Model, opt llm.RequestOptions) {
	record := opt.RecordActivity
	if opt.StartBackground == nil || record == nil || ctx.Err() != nil || !usageProbes.reserve(opt.Identity.SessionID) {
		return
	}
	session := opt.Identity.SessionID
	binary, dir, env := config.Binary, config.Directory, environment(config.Environ())
	if !opt.StartBackground(func(owner context.Context) {
		if owner.Err() != nil {
			usageProbes.release()
			return
		}
		probe := exec.CommandContext(owner, binary, "usage", "--json")
		probe.Dir, probe.Env = dir, env
		isolate(probe)
		usageProbes.markStart(session)
		output, err := probe.Output()
		usageProbes.release()
		if err != nil {
			return
		}
		if windows := usageWindows(output); len(windows) != 0 && owner.Err() == nil {
			_ = record(owner, llm.ActivityRecord{
				Kind: llm.ActivitySubscriptionUsage, Provider: ProviderID, ID: opt.Identity.TurnID,
				Model: model.ID, Effort: string(model.ReasoningEffort), Subscription: windows,
			})
		}
	}) {
		usageProbes.release()
	}
}

// usageWindows parses `agy usage --json`: one llm.SubscriptionUsage per usable
// bucket. Groups stay in JSON order and each group's buckets are recorded
// shorter window first (5h, then weekly), as the other providers do; agy
// itself lists the weekly bucket first. Buckets with an unknown window, no
// id, or a missing or out-of-range remaining_fraction are skipped. An
// unparseable reset_time leaves ResetsAt zero for that bucket.
func usageWindows(output []byte) []llm.SubscriptionUsage {
	var payload struct {
		Status  string `json:"status"`
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID                string   `json:"id"`
						Window            string   `json:"window"`
						RemainingFraction *float64 `json:"remaining_fraction"`
						ResetTime         string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if json.Unmarshal(output, &payload) != nil || payload.Status != "SUCCESS" {
		return nil
	}
	var windows []llm.SubscriptionUsage
	for _, group := range payload.Command.Data.Groups {
		for _, window := range []string{"5h", "weekly"} {
			minutes := int64(300)
			if window == "weekly" {
				minutes = 10080
			}
			for _, bucket := range group.Buckets {
				if bucket.Window != window || bucket.ID == "" || bucket.RemainingFraction == nil || *bucket.RemainingFraction < 0 || *bucket.RemainingFraction > 1 {
					continue
				}
				var reset time.Time
				if bucket.ResetTime != "" {
					if at, err := time.Parse(time.RFC3339, bucket.ResetTime); err == nil {
						reset = at
					}
				}
				windows = append(windows, llm.SubscriptionUsage{
					Window:        bucket.ID,
					UsedPercent:   new((1 - *bucket.RemainingFraction) * 100),
					WindowMinutes: new(minutes),
					ResetsAt:      reset,
				})
			}
		}
	}
	return windows
}
