package contextbuilder

import (
	"math"
	"slices"
)

// A provider does not report the input this builder estimates. Claude Code adds
// its own system prompt and tools (about 26k tokens for a main session) and
// every provider tokenizes the rest at its own ratio. Keeping the fixed part and
// the ratio apart matters: one ratio measured at 1.6 near the window end sizes a
// 100k target into about 117k reported tokens, because that ratio is the fixed
// part spread over a smaller window.
//
// A completed request pairs the provider's reported input with this builder's
// estimate for the same request, so a session learns each provider's fixed part
// and ratio. The model measures growth inside a window and sizes its rebuild.
// Admission keeps comparing the uncorrected estimate and the provider's own
// input with the configured budget.
//
// The fit is a median, not a mean. One Claude conversation that had stored the
// same input 33 times reported 635k tokens for an estimate of 120k; under least
// squares that single request held the ratio at its bound for the 104 samples
// that followed, so every later window ended early and kept too little.
type estimateCalibration struct {
	samples []calibrationSample // the latest maxCalibrationSamples, oldest first
}

type calibrationSample struct{ estimate, actual float64 }

// These bounds belong to the estimate, so one anomalous request cannot grow a
// rebuilt window far past its target. They are not admission limits.
const (
	minCalibrationRatio = 1.0
	maxCalibrationRatio = 3.0
	// Estimates that barely vary cannot separate a fixed part from a ratio; the
	// slope would fit noise. Comparing it with the mean keeps the check scale free.
	minCalibrationSpread = 0.05
	// Enough for a stable median, and few enough that a session follows a CLI
	// update that changes the fixed part.
	maxCalibrationSamples = 64
)

func (c *estimateCalibration) observe(estimate, actual int64) {
	if estimate <= 0 || actual <= 0 {
		return
	}
	if len(c.samples) == maxCalibrationSamples {
		c.samples = slices.Delete(c.samples, 0, 1)
	}
	c.samples = append(c.samples, calibrationSample{estimate: float64(estimate), actual: float64(actual)})
}

// model returns the fixed part and the ratio of reported tokens to estimated
// tokens. Before any measurement it keeps the raw estimate. One sample, or
// estimates that barely vary, fixes only the ratio. The ratio is the median
// slope over all pairs of samples (Theil-Sen), so up to about a quarter of the
// samples can be wrong without moving it.
func (c *estimateCalibration) model() (fixed, ratio float64) {
	if len(c.samples) == 0 {
		return 0, 1
	}
	var mean float64
	for _, s := range c.samples {
		mean += s.estimate / float64(len(c.samples))
	}
	var slopes []float64
	for i, a := range c.samples {
		for _, b := range c.samples[:i] {
			if spread := a.estimate - b.estimate; math.Abs(spread) > minCalibrationSpread*mean {
				slopes = append(slopes, (a.actual-b.actual)/spread)
			}
		}
	}
	values := make([]float64, len(c.samples))
	if len(slopes) == 0 {
		for i, s := range c.samples {
			values[i] = s.actual / s.estimate
		}
		return 0, clampCalibrationRatio(median(values))
	}
	ratio = clampCalibrationRatio(median(slopes))
	for i, s := range c.samples {
		values[i] = s.actual - ratio*s.estimate
	}
	return max(0, median(values)), ratio
}

// median sorts values in place. It needs at least one value.
func median(values []float64) float64 {
	slices.Sort(values)
	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle]
	}
	return (values[middle-1] + values[middle]) / 2
}

func clampCalibrationRatio(ratio float64) float64 {
	switch {
	case !(ratio > minCalibrationRatio): // also rejects NaN
		return minCalibrationRatio
	case ratio > maxCalibrationRatio:
		return maxCalibrationRatio
	}
	return ratio
}

// calibrationKey names the measurement a session learns. One provider can
// serve models whose ratio differs (Sol 1.15, Luna 1.06), so the model is part
// of the key; an empty model measures the provider alone.
func calibrationKey(provider, model string) string {
	if model == "" {
		return provider
	}
	return provider + "/" + model
}

func (b *builder) observeCalibration(provider, model string, estimate, actual int64) {
	if estimate <= 0 || actual <= 0 {
		return
	}
	if b.calibration == nil {
		b.calibration = map[string]*estimateCalibration{}
	}
	key := calibrationKey(provider, model)
	entry := b.calibration[key]
	if entry == nil {
		entry = &estimateCalibration{}
		b.calibration[key] = entry
	}
	entry.observe(estimate, actual)
}

// calibrationFor returns the measurement for this request's provider and model,
// falling back to the provider's own history when this model has none yet.
func (b *builder) calibrationFor() *estimateCalibration {
	if b.calibration == nil {
		return nil
	}
	if entry := b.calibration[calibrationKey(b.provider, b.request.Model.ID)]; entry != nil {
		return entry
	}
	return b.calibration[calibrationKey(b.provider, "")]
}

// reportedGrowthTokens converts growth between two estimates into the tokens
// the provider would report for it, so W compares like with like across
// providers: Claude reports 1.45 times the estimate, Sol 1.15. The fixed part
// cancels in the difference, so only the ratio applies. Before a session
// measures its provider the ratio is 1 and the growth is unchanged.
func (b *builder) reportedGrowthTokens(growth int64) int64 {
	if growth <= 0 {
		return growth
	}
	ratio := 1.0
	if entry := b.calibrationFor(); entry != nil {
		_, ratio = entry.model()
	}
	return int64(math.Round(float64(growth) * ratio))
}

// rebuildSizingTarget is the estimate-side size that lands the provider's
// reported input near the configured rebuild target.
func (b *builder) rebuildSizingTarget(target, headTokens int64) int64 {
	fixed, ratio := 0.0, 1.0
	if entry := b.calibrationFor(); entry != nil {
		fixed, ratio = entry.model()
	}
	if fixed == 0 && ratio == 1 {
		return target
	}
	size := int64(math.Floor((float64(target) - fixed) / ratio))
	if size <= 0 {
		return target // an unusable fit keeps today's target
	}
	return max(headTokens+1, size)
}
