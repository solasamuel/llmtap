package replay

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

// The orders a run's cases can be dispatched in.
const (
	// OrderDefault sends the cases by id: the order they were captured in.
	OrderDefault = "default"
	// OrderPrefix groups the cases by prompt fingerprint and then by
	// request, so that consecutive requests share a prefix and a
	// single-slot server can serve it from its prompt cache.
	OrderPrefix = "prefix"
)

// ValidOrder reports whether name is a dispatch order.
func ValidOrder(name string) bool { return name == OrderDefault || name == OrderPrefix }

// InOrder returns the cases in the given dispatch order. It never changes
// which cases there are, and leaves the slice it was given alone.
func InOrder(cases []model.Case, order string) []model.Case {
	out := slices.Clone(cases)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if order == OrderPrefix {
			switch {
			case a.PromptFP != b.PromptFP:
				return a.PromptFP < b.PromptFP
			case a.RequestHash != b.RequestHash:
				return a.RequestHash < b.RequestHash
			case a.Copy != b.Copy:
				return a.Copy < b.Copy
			}
		}
		return a.ID < b.ID
	})
	return out
}

// Rates are how fast a server reads a prompt and writes an answer, in
// tokens a second.
type Rates struct{ Prefill, Decode float64 }

func median(values []float64) float64 {
	sort.Float64s(values)
	mid := len(values) / 2
	if len(values)%2 == 1 {
		return values[mid]
	}
	return (values[mid-1] + values[mid]) / 2
}

// MedianRates gives the median prefill and decode rates of stored
// timings. A timing that measured no tokens, or took no time, says
// nothing about a rate and is left out. ok is false unless both rates
// have at least one measurement.
func MedianRates(timings []model.Timings) (Rates, bool) {
	var prefill, decode []float64
	for _, t := range timings {
		if t.PromptN > 0 && t.PromptMs > 0 {
			prefill = append(prefill, float64(t.PromptN)/(t.PromptMs/1000))
		}
		if t.PredictedN > 0 && t.PredictedMs > 0 {
			decode = append(decode, float64(t.PredictedN)/(t.PredictedMs/1000))
		}
	}
	if len(prefill) == 0 || len(decode) == 0 {
		return Rates{}, false
	}
	return Rates{Prefill: median(prefill), Decode: median(decode)}, true
}

// Duration is how long a replay is expected to take.
type Duration struct {
	Known   time.Duration // for Cases cases
	Cases   int
	Unknown int // cases with no rates, or no token counts to apply them to
}

// tokens gives the size of a case's prompt and answer: from its usage, or
// else from the timings the server reported with it.
func tokens(c model.Case) (prompt, output int64, ok bool) {
	switch {
	case !c.Usage.Unknown:
		return c.Usage.InputTokens + c.Usage.CacheReadTokens + c.Usage.CacheWriteTokens, c.Usage.OutputTokens, true
	case c.Timings != nil:
		return int64(c.Timings.PromptN + c.Timings.CacheN), int64(c.Timings.PredictedN), true
	}
	return 0, 0, false
}

// EstimateDuration sizes a replay in time: for each case, its prompt
// tokens over the prefill rate plus its output tokens over the decode
// rate. rates gives the rates a case will be replayed at, and false when
// there are none. It assumes nothing is read from a prompt cache, so on a
// server that has one this is an upper estimate.
func EstimateDuration(cases []model.Case, rates func(model.Case) (Rates, bool)) Duration {
	var d Duration
	for _, c := range cases {
		r, known := rates(c)
		prompt, output, sized := tokens(c)
		if !known || !sized || r.Prefill <= 0 || r.Decode <= 0 {
			d.Unknown++
			continue
		}
		seconds := float64(prompt)/r.Prefill + float64(output)/r.Decode
		d.Known += time.Duration(seconds * float64(time.Second))
		d.Cases++
	}
	return d
}

func cases(n int) string {
	if n == 1 {
		return "1 case"
	}
	return fmt.Sprintf("%d cases", n)
}

// String says the estimate in words, and what it does not cover.
func (d Duration) String() string {
	if d.Cases == 0 {
		return "unknown: no timings are stored for the served model of these cases"
	}
	took := d.Known.Round(time.Second)
	if d.Known < 10*time.Second {
		took = d.Known.Round(time.Millisecond)
	}
	parts := []string{fmt.Sprintf("about %s for %s, one at a time, from the stored prefill and decode rates of the served model", took, cases(d.Cases))}
	if d.Unknown > 0 {
		parts = append(parts, fmt.Sprintf("unknown for %s with no stored timings", cases(d.Unknown)))
	}
	return strings.Join(parts, "; ")
}
