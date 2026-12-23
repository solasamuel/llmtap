package stats

import (
	"math"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// TC-254, the arithmetic: prefill and decode rates are tokens over the
// time the server reported for them; the median is the nearest-rank 50th
// percentile and the slowest 5% is the rate that 95% of the calls reach
// or beat; the cache share is cached prompt tokens over all prompt
// tokens. A timing with no tokens or no time for a phase says nothing
// about that phase's rate (AC14.5.1).
func TestThroughputOf(t *testing.T) {
	timings := []model.Timings{
		{PromptN: 400, PromptMs: 1000, PredictedN: 40, PredictedMs: 1000},
		{PromptN: 100, PromptMs: 1000, PredictedN: 20, PredictedMs: 1000},
		{PromptN: 300, PromptMs: 1000, PredictedN: 30, PredictedMs: 1000, CacheN: 300},
		{PromptN: 200, PromptMs: 1000, PredictedN: 10, PredictedMs: 1000, CacheN: 100},
	}
	got := ThroughputOf(timings)
	if got == nil {
		t.Fatal("no throughput from four timings")
	}
	// Rates in order: prefill 100 200 300 400, decode 10 20 30 40.
	if got.Timed != 4 || !near(got.PrefillP50, 200) || !near(got.PrefillP95, 100) || !near(got.DecodeP50, 20) || !near(got.DecodeP95, 10) {
		t.Errorf("rates: %+v", got)
	}
	if got.PromptTokens != 1400 || got.CachedTokens != 400 || !near(got.CacheShare, 400.0/1400) {
		t.Errorf("cache share: %+v", got)
	}

	// With forty timings the slowest 5% is the second slowest, not the
	// slowest: 95% of the calls were at least that fast.
	var many []model.Timings
	for i := 1; i <= 40; i++ {
		many = append(many, model.Timings{PromptN: 10 * i, PromptMs: 1000, PredictedN: i, PredictedMs: 500})
	}
	if got := ThroughputOf(many); !near(got.PrefillP50, 200) || !near(got.PrefillP95, 20) || !near(got.DecodeP50, 40) || !near(got.DecodeP95, 4) {
		t.Errorf("forty timings: %+v", got)
	}

	// A phase that measured nothing is left out of that rate only.
	partial := ThroughputOf([]model.Timings{
		{PromptN: 0, PromptMs: 0, CacheN: 50, PredictedN: 8, PredictedMs: 400},
		{PromptN: 60, PromptMs: 300, PredictedN: 0, PredictedMs: 0},
	})
	if partial.Timed != 2 || partial.PrefillTimed != 1 || partial.DecodeTimed != 1 || !near(partial.PrefillP50, 200) || !near(partial.DecodeP50, 20) || !near(partial.CacheShare, 50.0/110) {
		t.Errorf("partial timings: %+v", partial)
	}
	if ThroughputOf(nil) != nil {
		t.Error("throughput from no timings")
	}
}

// TC-255, the arithmetic: replayed against captured is the ratio of the
// medians; a side with no timings gives no ratio (AC14.5.2).
func TestCompareThroughput(t *testing.T) {
	fast := []model.Timings{{PromptN: 400, PromptMs: 1000, PredictedN: 40, PredictedMs: 1000}}
	slow := []model.Timings{{PromptN: 200, PromptMs: 1000, PredictedN: 10, PredictedMs: 1000}}
	c := CompareThroughput(fast, slow)
	if c == nil || c.Captured == nil || c.Replayed == nil || c.PrefillRatio == nil || c.DecodeRatio == nil || !near(*c.PrefillRatio, 0.5) || !near(*c.DecodeRatio, 0.25) {
		t.Fatalf("comparison: %+v", c)
	}
	if one := CompareThroughput(nil, slow); one == nil || one.Captured != nil || one.Replayed == nil || one.PrefillRatio != nil || one.DecodeRatio != nil {
		t.Errorf("replayed only: %+v", one)
	}
	if CompareThroughput(nil, nil) != nil {
		t.Error("a comparison of nothing")
	}
}
