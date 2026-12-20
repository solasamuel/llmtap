package stats

import (
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

// TC-129: nearest-rank percentiles, checked by hand, including the sets
// too small to have a tail.
func TestPercentile(t *testing.T) {
	for _, c := range []struct {
		values []int64
		p      float64
		want   int64
	}{
		{nil, 50, 0},
		{[]int64{7}, 50, 7},
		{[]int64{7}, 95, 7},
		{[]int64{1, 2}, 50, 1},
		{[]int64{2, 1}, 95, 2},
		{[]int64{5, 1, 3, 2, 4}, 50, 3},
		{[]int64{5, 1, 3, 2, 4}, 95, 5},
		{[]int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}, 50, 50},
		{[]int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}, 90, 90},
		{[]int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}, 95, 100},
		{[]int64{10, 20, 30, 40}, 0, 10},
		{[]int64{10, 20, 30, 40}, 100, 40},
	} {
		in := append([]int64(nil), c.values...)
		if got := Percentile(c.values, c.p); got != c.want {
			t.Errorf("P%v of %v = %d, want %d", c.p, c.values, got, c.want)
		}
		for i := range in {
			if in[i] != c.values[i] {
				t.Errorf("Percentile reordered its input: %v became %v", in, c.values)
				break
			}
		}
	}
	// The hundred values 1..100: P95 is the 95th.
	var hundred []int64
	for i := int64(100); i >= 1; i-- {
		hundred = append(hundred, i)
	}
	if got := Percentile(hundred, 95); got != 95 {
		t.Errorf("P95 of 1..100 = %d", got)
	}
}

func cost(v float64) *float64 { return &v }

func TestSummarise(t *testing.T) {
	groups := Summarise([]Sample{
		{Model: "b", LatencyMs: 300, Usage: model.Usage{InputTokens: 10, OutputTokens: 1}, CostUSD: cost(0.5)},
		{Model: "a", LatencyMs: 100, Usage: model.Usage{InputTokens: 100, OutputTokens: 10, CacheReadTokens: 5}, CostUSD: cost(1)},
		{Model: "a", LatencyMs: 900, Stream: true, TTFBMs: 90, Usage: model.Usage{InputTokens: 200, OutputTokens: 20}},
		{Model: "a", LatencyMs: 500, Stream: true, TTFBMs: 50, Usage: model.Usage{InputTokens: 300, OutputTokens: 30, CacheWriteTokens: 7}, CostUSD: cost(2)},
	})
	if len(groups) != 2 || groups[0].Model != "a" || groups[1].Model != "b" {
		t.Fatalf("groups: %+v", groups)
	}
	a := groups[0]
	want := Group{Model: "a", Cases: 3, InputTokens: 600, OutputTokens: 60, CacheReadTokens: 5, CacheWriteTokens: 7,
		CostUSD: 3, UnknownCost: 1, LatencyP50Ms: 500, LatencyP95Ms: 900, Streams: 2, TTFBP50Ms: 50, TTFBP95Ms: 90}
	if a != want {
		t.Errorf("a = %+v\nwant %+v", a, want)
	}
	if b := groups[1]; b.Cases != 1 || b.Streams != 0 || b.TTFBP50Ms != 0 || b.LatencyP95Ms != 300 || b.CostUSD != 0.5 {
		t.Errorf("b = %+v", b)
	}
	total := Total(groups, []Sample{{LatencyMs: 300}, {LatencyMs: 100}, {LatencyMs: 900}, {LatencyMs: 500}})
	if total.Cases != 4 || total.InputTokens != 610 || total.CostUSD != 3.5 || total.UnknownCost != 1 || total.Streams != 2 || total.LatencyP50Ms != 300 || total.LatencyP95Ms != 900 {
		t.Errorf("total = %+v", total)
	}
	if got := Summarise(nil); len(got) != 0 {
		t.Errorf("no samples: %+v", got)
	}
}
