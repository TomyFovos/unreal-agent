package contextbuilder

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestCalibrationSeparatesFixedPartFromRatio(t *testing.T) {
	// Claude Code adds its own system prompt and tools (about 26k tokens) and
	// tokenizes the rest at about 1.45 times this estimate.
	const fixed, ratio = 26_000, 1.45
	reported := func(estimate int64) int64 { return int64(math.Round(fixed + ratio*float64(estimate))) }

	var c estimateCalibration
	if gotFixed, gotRatio := c.model(); gotFixed != 0 || gotRatio != 1 {
		t.Fatalf("unmeasured calibration %v %v", gotFixed, gotRatio)
	}
	// One sample cannot separate a fixed part from a ratio, so it fixes only the
	// ratio: 26,000 + 1.45*20,000 = 55,000 over 20,000.
	c.observe(20_000, reported(20_000))
	if gotFixed, gotRatio := c.model(); gotFixed != 0 || math.Abs(gotRatio-2.75) > 0.001 {
		t.Fatalf("a single sample must not invent a fixed part: %v %v", gotFixed, gotRatio)
	}
	for _, estimate := range []int64{60_000, 74_000, 100_000, 130_000} {
		c.observe(estimate, reported(estimate))
	}
	gotFixed, gotRatio := c.model()
	if math.Abs(gotFixed-fixed) > 50 || math.Abs(gotRatio-ratio) > 0.01 {
		t.Fatalf("learned %v %v, want ~%v ~%v", gotFixed, gotRatio, fixed, ratio)
	}
	// One ratio alone sizes a 100k target as 100,000/1.9 = 52,631 estimated
	// tokens, which the provider reports as 26,000 + 1.45*52,631 = 102,315.
	target := int64(100_000)
	if actual := fixed + ratio*(float64(target)/1.9); math.Abs(actual-float64(target)) < 500 {
		t.Fatal("fixture does not tell the two models apart")
	}
	b := &builder{provider: "claude", request: llm.Request{Model: llm.Model{ID: "synthetic-model"}}, calibration: map[string]*estimateCalibration{"claude/synthetic-model": &c}}
	sizing := b.rebuildSizingTarget(target, 0)
	if actual := fixed + ratio*float64(sizing); math.Abs(actual-float64(target)) > 1 {
		t.Fatalf("sized %d for a reported input of %v, want %d", sizing, actual, target)
	}
}

// The recorded case of 2026-12-25: a usage-limit wait stored one input 33 times
// in Claude Code's conversation, whose next request then reported 635,154
// tokens for an estimate of 119,808.
func TestCalibrationIgnoresAnOutlier(t *testing.T) {
	const fixed, ratio = 13_000, 1.42
	reported := func(estimate int64) int64 { return int64(math.Round(fixed + ratio*float64(estimate))) }
	for _, before := range []int{3, 5, 40} {
		var c estimateCalibration
		for i := range before {
			c.observe(16_000+int64(i%7)*3_000, reported(16_000+int64(i%7)*3_000))
		}
		c.observe(119_808, 635_154)
		check := func(when string) {
			t.Helper()
			gotFixed, gotRatio := c.model()
			if math.Abs(gotRatio-ratio) > 0.02 || math.Abs(gotFixed-fixed) > 500 {
				t.Fatalf("%d samples, %s: learned %v %v, want ~%v ~%v", before, when, gotFixed, gotRatio, fixed, ratio)
			}
		}
		if before > 3 {
			check("right after the outlier")
		}
		for i := range 10 {
			c.observe(18_000+int64(i%5)*2_500, reported(18_000+int64(i%5)*2_500))
		}
		check("ten requests later")
	}
}

// A CLI update can change the fixed part. The session follows it once the new
// requests outnumber the old ones among the samples it keeps.
func TestCalibrationFollowsAChangedProvider(t *testing.T) {
	var c estimateCalibration
	observe := func(count int, p syntheticProvider) {
		for i := range count {
			estimate := 20_000 + int64(i%9)*5_000
			c.observe(estimate, p.actual(estimate))
		}
	}
	observe(500, syntheticProvider{fixed: 26_000, ratio: 1.45})
	if len(c.samples) != maxCalibrationSamples {
		t.Fatalf("kept %d samples, want %d", len(c.samples), maxCalibrationSamples)
	}
	now := syntheticProvider{fixed: 35_000, ratio: 1.6}
	observe(maxCalibrationSamples, now)
	if fixed, ratio := c.model(); math.Abs(fixed-now.fixed) > 50 || math.Abs(ratio-now.ratio) > 0.01 {
		t.Fatalf("learned %v %v, want ~%v ~%v", fixed, ratio, now.fixed, now.ratio)
	}
}

func TestCalibrationKeepsTheEstimateInsideItsBounds(t *testing.T) {
	for _, tc := range []struct {
		name        string
		estimate    int64
		actual      int64
		wantRatio   float64
		wantClamped bool
	}{
		{name: "reported-below-estimate", estimate: 10_000, actual: 6_000, wantRatio: minCalibrationRatio},
		{name: "reported-far-above", estimate: 10_000, actual: 50_000, wantRatio: maxCalibrationRatio, wantClamped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c estimateCalibration
			c.observe(tc.estimate, tc.actual)
			fixed, ratio := c.model()
			if fixed != 0 || ratio != tc.wantRatio {
				t.Fatalf("clamped %v %v, want 0 %v", fixed, ratio, tc.wantRatio)
			}
			// The bound belongs to the estimate: a provider reporting three times
			// the estimate cannot shrink a rebuild below a third of its target.
			b := &builder{provider: "claude", request: llm.Request{Model: llm.Model{ID: "synthetic-model"}}, calibration: map[string]*estimateCalibration{"claude/synthetic-model": &c}}
			if got := b.rebuildSizingTarget(300_000, 0); tc.wantClamped && got != 100_000 {
				t.Fatalf("clamped ratio sized %d, want 100000", got)
			}
		})
	}
	// A fitted fixed part above the target keeps today's target instead of
	// asking for a negative estimate.
	var c estimateCalibration
	c.observe(1_000, 41_400)
	c.observe(2_000, 42_800)
	if fixed, ratio := c.model(); math.Abs(fixed-40_000) > 50 || math.Abs(ratio-1.4) > 0.01 {
		t.Fatalf("fixture model %v %v, want 40000 1.4", fixed, ratio)
	}
	b := &builder{provider: "claude", request: llm.Request{Model: llm.Model{ID: "synthetic-model"}}, calibration: map[string]*estimateCalibration{"claude/synthetic-model": &c}}
	if got := b.rebuildSizingTarget(1_000, 0); got != 1_000 {
		t.Fatalf("unusable fit sized %d, want the raw target", got)
	}
	if got := b.rebuildSizingTarget(100_000, 40_000); got <= 40_000 {
		t.Fatalf("sizing %d does not keep room above the header", got)
	}
}

// syntheticProvider reports the input a provider reports for this builder's
// estimate: a fixed part plus a ratio of the estimate.
type syntheticProvider struct{ fixed, ratio float64 }

func (p syntheticProvider) actual(estimate int64) int64 {
	return int64(math.Round(p.fixed + p.ratio*float64(estimate)))
}

// rebuildFixture builds one session whose next request must rebuild: 300 turns
// of history exceed the threshold, and two responses report the synthetic
// provider's input for their own estimates, as a session learns them.
func rebuildFixture(t *testing.T, provider string, config contextengine.Config, p syntheticProvider) (*contextFixture, []sessionstore.ContextRecord) {
	t.Helper()
	f := newContextFixture(t, provider, config)
	// A window source enables the excerpting that shapes a rebuild's size, as
	// the Host's own rebuilds have.
	f.b.SetWindowSource("fixture", nil)
	f.user(t, "brief", "Continue the review.")
	answer := func(id session.TurnID, tokens int, measured bool) {
		t.Helper()
		f.item(t, sessionstore.ItemTurn, session.Turn{ID: id, Type: session.TurnRegular})
		response := llm.Response{Output: []llm.Item{
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: strings.Repeat("w", tokens)}},
		}}
		if measured {
			estimate, found := f.b.turnEstimates[id]
			if !found {
				t.Fatalf("no measured estimate for %s", id)
			}
			response.Usage = llm.Usage{InputTokens: p.actual(estimate.tokens)}
		}
		f.item(t, sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: id, Response: response})
	}
	for i := range 300 {
		answer(session.TurnID(fmt.Sprintf("turn-%03d", i)), 2_400, i == 149)
	}
	answer("measure", 0, true)
	return f, nil
}

func boundaryRecords(records []sessionstore.ContextRecord) []sessionstore.ContextRecord {
	var boundaries []sessionstore.ContextRecord
	for _, r := range records {
		if r.Kind == sessionstore.ContextWindowBoundary {
			boundaries = append(boundaries, r)
		}
	}
	return boundaries
}

// Claude measured 1.90 reported tokens per estimated token right after a
// rebuild, which is the fixed part spread over the window: a ratio measured
// near the window end overshoots a 100k target. The fixed part and the ratio
// make the rebuilt window land near the target in reported tokens.
func TestRebuildCalibrationLandsNearTheReportedTarget(t *testing.T) {
	const target = 100_000
	config := contextengine.Config{
		WindowThresholdTokens: 2 * target, PostRebuildRatio: 0.5, L2TargetTokens: 5_000, FallbackWindow: 272_000,
	}
	claude := syntheticProvider{fixed: 26_000, ratio: 1.45}
	f, records := rebuildFixture(t, "claude", config, claude)
	if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), false); err != nil {
		t.Fatal(err)
	}
	boundaries := boundaryRecords(records)
	if len(boundaries) != 1 {
		t.Fatalf("expected one rebuild, got %+v", records)
	}
	w := boundaries[0].Window
	if w.RebuildTargetTokens != target || w.AfterTokens >= target || w.AfterTokens < target*2/5 {
		t.Fatalf("unexpected rebuild %+v", w)
	}
	// The uncorrected target overshoots: the fixture reproduces Claude's 11.3万.
	sizing := f.b.rebuildSizingTarget(target, *w.HeaderTokens)
	if sizing == target {
		t.Fatal("the session learned nothing to calibrate")
	}
	fixed, ratio := f.b.calibration["claude/synthetic-model"].model()
	if math.Abs(fixed-claude.fixed) > 10_000 || math.Abs(ratio-claude.ratio) > 0.2 {
		t.Fatalf("learned %v %v, want roughly %v %v", fixed, ratio, claude.fixed, claude.ratio)
	}
	uncalibrated, calibrated := claude.actual(target), claude.actual(sizing)
	if uncalibrated < target*11/10 {
		t.Fatalf("the uncorrected target reports only %d, so the fixture misses the overshoot", uncalibrated)
	}
	if math.Abs(float64(calibrated-uncalibrated)) < 5_000 || math.Abs(float64(calibrated-target)) > float64(target)/20 {
		t.Fatalf("calibrated rebuild reports %d, uncalibrated %d, target %d", calibrated, uncalibrated, target)
	}
	// Measured against a session that already rebuilt at the target, the fitted
	// model keeps the next rebuild near the target too: the fixed part does not
	// grow with the window, so a small window would have been sized too large.
	if got := claude.actual(f.b.rebuildSizingTarget(target, 0)); math.Abs(float64(got-target)) > float64(target)/20 {
		t.Fatalf("sizing %d reports %d, want ~%d", sizing, got, target)
	}
}

// The correction sizes rebuilds only. Admission keeps comparing the estimate
// and the provider's own reported input with the configured budget, so the same
// session takes the same decision: the same boundary, cause and measured input.
func TestRebuildCalibrationDoesNotChangeAdmission(t *testing.T) {
	const target = 100_000
	config := contextengine.Config{
		WindowThresholdTokens: 2 * target, PostRebuildRatio: 0.5, L2TargetTokens: 5_000, FallbackWindow: 272_000,
	}
	p := syntheticProvider{fixed: 26_000, ratio: 1.45}
	type decision struct {
		measurement            string
		before, after, budget  int64
		threshold, target      int64
		causes                 string
		inputTokens, estimated int64
	}
	run := func(calibrated bool) decision {
		t.Helper()
		f, records := rebuildFixture(t, "claude", config, p)
		if !calibrated {
			f.b.calibration = nil
		}
		if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), false); err != nil {
			t.Fatal(err)
		}
		boundaries := boundaryRecords(records)
		if len(boundaries) != 1 {
			t.Fatalf("expected one rebuild, got %+v", records)
		}
		built, err := f.b.Build()
		if err != nil {
			t.Fatal(err)
		}
		d, w := built.Report.Context, boundaries[0].Window
		return decision{measurement: w.BeforeMeasurement, before: w.BeforeTokens, after: w.AfterTokens,
			budget: d.Budget.Input, threshold: w.ThresholdTokens, target: w.RebuildTargetTokens,
			causes: strings.Join(w.Causes, ","), inputTokens: d.InputTokens, estimated: d.EstimatedInputTokens}
	}
	uncalibrated, calibrated := run(false), run(true)
	// The provider's input decides admission in both.
	if !strings.Contains(uncalibrated.causes, "admission") || calibrated.causes != uncalibrated.causes {
		t.Fatalf("calibration changed the cause: %q vs %q", calibrated.causes, uncalibrated.causes)
	}
	if calibrated.before != uncalibrated.before || calibrated.measurement != uncalibrated.measurement ||
		calibrated.threshold != uncalibrated.threshold || calibrated.budget != uncalibrated.budget ||
		calibrated.target != uncalibrated.target || calibrated.before <= calibrated.budget/2 {
		t.Fatalf("calibration changed admission inputs: %+v vs %+v", calibrated, uncalibrated)
	}
	// It changes the rebuild's size, which is what it is for.
	if calibrated.after == uncalibrated.after || calibrated.after >= uncalibrated.after {
		t.Fatalf("calibration did not size the rebuild: %+v vs %+v", calibrated, uncalibrated)
	}
	// A session under both limits rebuilds in neither, with or without learning.
	for _, calibrated := range []bool{false, true} {
		f, records := rebuildFixture(t, "claude", contextengine.Config{
			WindowThresholdTokens: 10 * target, PostRebuildRatio: 0.5, L2TargetTokens: 5_000, FallbackWindow: 2_000_000,
		}, p)
		if !calibrated {
			f.b.calibration = nil
		}
		if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), false); err != nil {
			t.Fatal(err)
		}
		if got := boundaryRecords(records); len(got) != 0 {
			t.Fatalf("calibrated=%v rebuilt without exceeding a limit: %+v", calibrated, got)
		}
	}
}

// One provider can serve models whose ratios differ (Sol 1.15, Luna 1.06). A
// session learns them apart and falls back to the provider's own history only
// until the model has its own measurement.
func TestCalibrationKeepsModelsOfOneProviderApart(t *testing.T) {
	b := &builder{provider: "openai-codex", request: llm.Request{Model: llm.Model{ID: "sol"}}}
	b.observeCalibration("openai-codex", "luna", 100_000, 106_000)
	if got := b.rebuildSizingTarget(100_000, 0); got != 100_000 {
		t.Fatalf("an unmeasured model did not fall back to the raw target: %d", got)
	}
	b.observeCalibration("openai-codex", "sol", 100_000, 115_000)
	if got := b.rebuildSizingTarget(100_000, 0); got != 86_956 {
		t.Fatalf("sol sized %d, want 100000/1.15", got)
	}
	b.request.Model.ID = "luna"
	if got := b.rebuildSizingTarget(100_000, 0); got != 94_339 {
		t.Fatalf("luna sized %d, want 100000/1.06", got)
	}
	// A request without a model falls back to the provider's own history.
	b.request.Model.ID = ""
	b.observeCalibration("openai-codex", "", 100_000, 110_000)
	if got := b.rebuildSizingTarget(100_000, 0); got != 90_909 {
		t.Fatalf("provider-level sizing %d, want 100000/1.1", got)
	}
}

// A Host restart replays canonical history into a new builder. The measured
// usage is part of that history, so the resumed session sizes its next rebuild
// the same way instead of starting from the raw target.
func TestRebuildCalibrationSurvivesResume(t *testing.T) {
	const target = 100_000
	config := contextengine.Config{
		WindowThresholdTokens: 2 * target, PostRebuildRatio: 0.5, L2TargetTokens: 5_000, FallbackWindow: 272_000,
	}
	f, records := rebuildFixture(t, "claude", config, syntheticProvider{fixed: 26_000, ratio: 1.45})
	if err := f.b.PrepareContext(t.Context(), windowRecorder(t, f, &records), false); err != nil {
		t.Fatal(err)
	}
	boundaries := boundaryRecords(records)
	if len(boundaries) != 1 {
		t.Fatalf("expected one rebuild, got %d", len(boundaries))
	}
	live := boundaries[0].Window.AfterTokens
	replay := newContextFixture(t, "claude", config)
	replay.b.SetWindowSource("fixture", nil)
	for _, item := range f.history {
		replay.item(t, item.Kind, item.Data)
	}
	// The resumed session already holds the boundary; a replayed header change
	// makes it size the same rebuild again.
	replay.b.rebuildHistoricalWindow = true
	var resumed []sessionstore.ContextRecord
	if err := replay.b.PrepareContext(t.Context(), windowRecorder(t, replay, &resumed), false); err != nil {
		t.Fatal(err)
	}
	again := boundaryRecords(resumed)
	if len(again) != 1 || again[0].Window.AfterTokens != live {
		t.Fatalf("resume rebuilt at %+v, the live session at %d", again, live)
	}
}
