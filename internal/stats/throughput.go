package stats

import (
	"math"
	"slices"

	"github.com/solasamuel/llmtap/internal/model"
)

// Throughput is how fast a server read prompts and wrote answers over a
// set of calls, from the timings it reported with them. Rates are tokens
// a second.
type Throughput struct {
	// Timed counts the calls that carried timings; PrefillTimed and
	// DecodeTimed those whose timings measured that phase.
	Timed        int `json:"timed"`
	PrefillTimed int `json:"prefill_timed"`
	DecodeTimed  int `json:"decode_timed"`
	// P50 is the median rate. P95 is the rate of the slowest 5% of the
	// calls: 95% of them were at least this fast.
	PrefillP50 float64 `json:"prefill_tps_p50"`
	PrefillP95 float64 `json:"prefill_tps_p95"`
	DecodeP50  float64 `json:"decode_tps_p50"`
	DecodeP95  float64 `json:"decode_tps_p95"`
	// PromptTokens are the prompt tokens of the timed calls, read or
	// taken from the server's prompt cache; CachedTokens those taken from
	// the cache, and CacheShare their share.
	PromptTokens int64   `json:"prompt_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	CacheShare   float64 `json:"cache_share"`
}

// rank is the nearest-rank percentile of values, as Percentile is for
// whole numbers. No values: 0.
func rank(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	at := int(math.Ceil(p / 100 * float64(len(sorted))))
	return sorted[min(max(at, 1), len(sorted))-1]
}

// ThroughputOf sums up timings. A timing that measured no tokens or no
// time for a phase says nothing about that phase's rate and is left out
// of it. No timings: nil.
func ThroughputOf(timings []model.Timings) *Throughput {
	if len(timings) == 0 {
		return nil
	}
	t := &Throughput{Timed: len(timings)}
	var prefill, decode []float64
	for _, tm := range timings {
		if tm.PromptN > 0 && tm.PromptMs > 0 {
			prefill = append(prefill, float64(tm.PromptN)/(tm.PromptMs/1000))
		}
		if tm.PredictedN > 0 && tm.PredictedMs > 0 {
			decode = append(decode, float64(tm.PredictedN)/(tm.PredictedMs/1000))
		}
		t.PromptTokens += int64(tm.PromptN) + int64(tm.CacheN)
		t.CachedTokens += int64(tm.CacheN)
	}
	t.PrefillTimed, t.DecodeTimed = len(prefill), len(decode)
	// The slowest 5% of the calls are at the low end of the rates.
	t.PrefillP50, t.PrefillP95 = rank(prefill, 50), rank(prefill, 5)
	t.DecodeP50, t.DecodeP95 = rank(decode, 50), rank(decode, 5)
	if t.PromptTokens > 0 {
		t.CacheShare = float64(t.CachedTokens) / float64(t.PromptTokens)
	}
	return t
}

// ThroughputComparison sets the throughput of captured calls beside that
// of their replayed answers.
type ThroughputComparison struct {
	Captured *Throughput `json:"captured,omitempty"`
	Replayed *Throughput `json:"replayed,omitempty"`
	// The ratios are the replayed median rate over the captured one:
	// 0.5 is half as fast. Absent when either side did not measure it.
	PrefillRatio *float64 `json:"prefill_ratio,omitempty"`
	DecodeRatio  *float64 `json:"decode_ratio,omitempty"`
}

// CompareThroughput compares the timings of captured calls with those of
// their replayed answers. Neither side has timings: nil.
func CompareThroughput(captured, replayed []model.Timings) *ThroughputComparison {
	c := &ThroughputComparison{Captured: ThroughputOf(captured), Replayed: ThroughputOf(replayed)}
	if c.Captured == nil && c.Replayed == nil {
		return nil
	}
	if c.Captured != nil && c.Replayed != nil {
		if c.Captured.PrefillP50 > 0 && c.Replayed.PrefillP50 > 0 {
			r := c.Replayed.PrefillP50 / c.Captured.PrefillP50
			c.PrefillRatio = &r
		}
		if c.Captured.DecodeP50 > 0 && c.Replayed.DecodeP50 > 0 {
			r := c.Replayed.DecodeP50 / c.Captured.DecodeP50
			c.DecodeRatio = &r
		}
	}
	return c
}
