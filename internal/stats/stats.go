// Package stats summarises what calls cost and how long they took.
package stats

import (
	"math"
	"slices"
	"sort"

	"github.com/solasamuel/llmtap/internal/model"
)

// Percentile is the nearest-rank percentile of values: the smallest value
// that at least p percent of them do not exceed. It is always one of the
// values, so with one or two of them it says nothing a mean would not.
// The values need not be sorted and are not changed. No values: 0.
func Percentile(values []int64, p float64) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

// Sample is one call: a captured case or a replayed answer.
type Sample struct {
	Model     string
	Stream    bool
	LatencyMs int64
	TTFBMs    int64 // streams only
	Usage     model.Usage
	CostUSD   *float64 // nil: unknown
	// Free: the call went through a free route. Its cost is exactly
	// zero, with or without token counts.
	Free bool
}

// Group is the samples of one model, or of all of them, summed up.
type Group struct {
	Model            string  `json:"model,omitempty"`
	Cases            int     `json:"cases"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CostUSD          float64 `json:"cost_usd"`     // of the samples that have a cost
	UnknownCost      int     `json:"unknown_cost"` // samples that have none
	// Free counts the samples that cost nothing because their route is
	// free. They are not in UnknownCost.
	Free int `json:"free,omitempty"`
	// UnknownUsage counts the samples whose response carried no token
	// counts. They are in none of the token sums, and have no cost.
	UnknownUsage int   `json:"unknown_usage"`
	LatencyP50Ms int64 `json:"latency_p50_ms"`
	LatencyP95Ms int64 `json:"latency_p95_ms"`
	Streams      int   `json:"streams"`
	TTFBP50Ms    int64 `json:"ttfb_p50_ms"` // over the streams; 0 when there are none
	TTFBP95Ms    int64 `json:"ttfb_p95_ms"`
}

func summarise(name string, samples []Sample) Group {
	g := Group{Model: name, Cases: len(samples)}
	var latency, ttfb []int64
	for _, s := range samples {
		if s.Usage.Unknown {
			g.UnknownUsage++
		} else {
			g.InputTokens += s.Usage.InputTokens
			g.OutputTokens += s.Usage.OutputTokens
			g.CacheReadTokens += s.Usage.CacheReadTokens
			g.CacheWriteTokens += s.Usage.CacheWriteTokens
		}
		switch {
		case s.Free:
			g.Free++
		case s.CostUSD != nil && !s.Usage.Unknown:
			g.CostUSD += *s.CostUSD
		default:
			g.UnknownCost++
		}
		latency = append(latency, s.LatencyMs)
		if s.Stream {
			g.Streams++
			ttfb = append(ttfb, s.TTFBMs)
		}
	}
	g.LatencyP50Ms, g.LatencyP95Ms = Percentile(latency, 50), Percentile(latency, 95)
	g.TTFBP50Ms, g.TTFBP95Ms = Percentile(ttfb, 50), Percentile(ttfb, 95)
	return g
}

// Summarise groups samples by model, sorted by model name.
func Summarise(samples []Sample) []Group {
	by := map[string][]Sample{}
	for _, s := range samples {
		by[s.Model] = append(by[s.Model], s)
	}
	names := make([]string, 0, len(by))
	for name := range by {
		names = append(names, name)
	}
	sort.Strings(names)
	groups := make([]Group, 0, len(names))
	for _, name := range names {
		groups = append(groups, summarise(name, by[name]))
	}
	return groups
}

// Total is every sample as one group. Percentiles cannot be added up
// from the groups, so it works from the samples.
func Total(samples []Sample) Group { return summarise("", samples) }
