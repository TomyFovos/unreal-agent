package claudeagent

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

const usageProbeInterval = 5 * time.Minute

// A Client can be recreated for each request. Keep one process-wide slot and
// use the Unreal Session's base UUID, not the rotating Claude conversation ID.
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

func startUsageObservation(ctx context.Context, base string, cmd *exec.Cmd, model llm.Model, opt llm.RequestOptions) {
	record := opt.RecordActivity
	if opt.StartBackground == nil || record == nil || ctx.Err() != nil || !usageProbes.reserve(base) {
		return
	}
	binary, dir, env := cmd.Path, cmd.Dir, cmd.Env
	if !opt.StartBackground(func(owner context.Context) {
		if owner.Err() != nil {
			usageProbes.release()
			return
		}
		probe := exec.CommandContext(owner, binary, "-p", "/usage", "--output-format", "json", "--no-session-persistence")
		probe.Dir, probe.Env = dir, env
		isolate(probe)
		usageProbes.markStart(base)
		output, err := probe.Output()
		usageProbes.release()
		if err != nil {
			return
		}
		if windows := usageWindows(output, time.Now()); len(windows) != 0 && owner.Err() == nil {
			_ = record(owner, llm.ActivityRecord{
				Kind: llm.ActivitySubscriptionUsage, Provider: ProviderID, ID: opt.Identity.TurnID,
				Model: model.ID, Effort: string(model.ReasoningEffort), Subscription: windows,
			})
		}
	}) {
		usageProbes.release()
	}
}

var usageLine = regexp.MustCompile(`^(Current session|Current week \(([^()]+)\)):\s*([0-9]+)% used$`)

func usageWindows(output []byte, now time.Time) []llm.SubscriptionUsage {
	var payload struct {
		Result  string `json:"result"`
		IsError bool   `json:"is_error"`
	}
	if json.Unmarshal(output, &payload) != nil || payload.IsError {
		return nil
	}
	var windows []llm.SubscriptionUsage
	for line := range strings.SplitSeq(payload.Result, "\n") {
		usage, hint, _ := strings.Cut(strings.TrimSpace(line), " · ")
		m := usageLine.FindStringSubmatch(usage)
		if m == nil {
			continue
		}
		percent, err := strconv.Atoi(m[3])
		if err != nil {
			continue
		}
		window := "five_hour"
		if m[1] != "Current session" {
			model := strings.ToLower(strings.TrimSpace(m[2]))
			if model == "" {
				continue
			}
			window = "seven_day"
			if model != "all models" {
				window += "_" + model
			}
		}
		reset, _ := strings.CutPrefix(hint, "resets ")
		windows = append(windows, llm.SubscriptionUsage{
			Window: window, UsedPercent: new(float64(percent)), ResetsAt: parseUsageReset(reset, now), PercentFromClaudeUsage: true,
		})
	}
	return windows
}

func parseUsageReset(reset string, now time.Time) time.Time {
	clock, zone, _ := strings.Cut(reset, " (")
	name, ok := strings.CutSuffix(zone, ")")
	if !ok || name == "" {
		return time.Time{}
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.Time{}
	}
	clock = strings.ToLower(strings.TrimSpace(clock))
	nearest := func(best, at time.Time) time.Time {
		if best.IsZero() || at.Sub(now).Abs() < best.Sub(now).Abs() {
			return at.UTC()
		}
		return best
	}
	// Formats with an explicit year already name their date; parse them as written.
	for _, layout := range []string{"Jan 2, 2006, 3:04pm", "Jan 2, 2006, 3pm", "Jan 2, 2006 at 3:04pm", "Jan 2, 2006 at 3pm"} {
		if at, err := time.ParseInLocation(layout, clock, loc); err == nil {
			return at.UTC()
		}
	}
	// Pick the nearest occurrence in the displayed timezone. A displayed
	// minute can already have started, so do not treat it as next year's reset.
	local := now.In(loc)
	var nearestAt time.Time
	for _, y := range []int{local.Year(), local.Year() - 1, local.Year() + 1} {
		value := fmt.Sprintf("%04d %s", y, clock)
		for _, layout := range []string{"2006 Jan 2, 3:04pm", "2006 Jan 2, 3pm", "2006 Jan 2 at 3:04pm", "2006 Jan 2 at 3pm"} {
			if at, err := time.ParseInLocation(layout, value, loc); err == nil {
				nearestAt = nearest(nearestAt, at)
			}
		}
	}
	if !nearestAt.IsZero() {
		return nearestAt
	}
	// Time-only resets fall on today, yesterday or tomorrow in the displayed timezone.
	for _, layout := range []string{"3:04pm", "3pm"} {
		at, err := time.ParseInLocation(layout, clock, loc)
		if err != nil {
			continue
		}
		for _, day := range []int{-1, 0, 1} {
			nearestAt = nearest(nearestAt, time.Date(local.Year(), local.Month(), local.Day()+day, at.Hour(), at.Minute(), 0, 0, loc))
		}
	}
	return nearestAt
}
