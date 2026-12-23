package replay

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

// TC-249, the estimate's half: cases on a free route are priced, at zero,
// even with a model that has no price and even with no token counts; the
// same model elsewhere is unknown (AC14.4.1).
func TestEstimateCountsFreeCasesAsPriced(t *testing.T) {
	usage := model.Usage{InputTokens: 100, OutputTokens: 20}
	cases := []model.Case{
		{ID: 1, Route: "local", Model: "q4.gguf", Usage: usage},
		{ID: 2, Route: "local", Model: "q4.gguf", Usage: model.Usage{Unknown: true}},
		{ID: 3, Route: "hosted", Model: "q4.gguf", Usage: usage},
	}
	free := func(c model.Case) bool { return c.Route == "local" }
	consulted := 0
	price := func(name string, _ model.Usage) (float64, bool) {
		consulted++
		return 0, false
	}
	est := EstimateWith(cases, model.Override{}, price, free)
	if est.Priced != 2 || est.Free != 2 || est.CostUSD != 0 || est.Unknown["q4.gguf"] != 1 || len(est.Unknown) != 1 || est.NoUsage != 0 {
		t.Errorf("estimate %+v: want two free cases priced at zero and one unknown", est)
	}
	if consulted != 1 {
		t.Errorf("the price table was asked %d times, want once: never for a free route", consulted)
	}
	if est := EstimateWith(cases[:2], model.Override{}, price, free); len(est.Unknown) != 0 {
		t.Errorf("free cases alone leave nothing unknown: %+v", est)
	}
}

func timed(promptN int, promptMs float64, predictedN int, predictedMs float64) model.Timings {
	return model.Timings{PromptN: promptN, PromptMs: promptMs, PredictedN: predictedN, PredictedMs: predictedMs}
}

// TC-252: a case's estimated duration is its prompt tokens over the
// prefill rate plus its output tokens over the decode rate, each rate the
// median of the stored timings; a case with no rates is counted as
// unknown, never as nothing (AC14.4.4).
func TestDurationEstimateFromStoredTimings(t *testing.T) {
	// Prefill 100, 50 and 25 tokens a second; decode 10, 5 and 2.
	rates, ok := MedianRates([]model.Timings{
		timed(100, 1000, 10, 1000), timed(100, 2000, 10, 2000), timed(100, 4000, 10, 5000),
		timed(0, 0, 0, 0), // says nothing: not a rate of zero
	})
	if !ok || rates.Prefill != 50 || rates.Decode != 5 {
		t.Fatalf("median rates %+v, %v: want 50 and 5", rates, ok)
	}
	if _, ok := MedianRates(nil); ok {
		t.Error("rates from no timings")
	}
	if _, ok := MedianRates([]model.Timings{timed(100, 1000, 0, 0)}); ok {
		t.Error("rates need both a prefill and a decode figure")
	}

	usage := func(in, out int64) model.Usage { return model.Usage{InputTokens: in, OutputTokens: out} }
	cases := []model.Case{
		{ID: 1, Route: "local", Usage: usage(100, 10)},
		{ID: 2, Route: "local", Usage: model.Usage{InputTokens: 150, CacheReadTokens: 50, OutputTokens: 20}},
		// No usage, as a stream without include_usage: the timings say.
		{ID: 3, Route: "local", Usage: model.Usage{Unknown: true}, Timings: &model.Timings{PromptN: 40, CacheN: 10, PredictedN: 5}},
		{ID: 4, Route: "plain", Usage: usage(100, 10)},
		{ID: 5, Route: "local", Usage: model.Usage{Unknown: true}},
	}
	est := EstimateDuration(cases, func(c model.Case) (Rates, bool) { return rates, c.Route == "local" })
	// (100/50 + 10/5) + (200/50 + 20/5) + (50/50 + 5/5) seconds.
	if want := 14 * time.Second; est.Known != want || est.Cases != 3 || est.Unknown != 2 {
		t.Fatalf("estimate %+v, want %s over 3 cases and 2 unknown", est, want)
	}
	if s := est.String(); !strings.Contains(s, "14s") || !strings.Contains(s, "3 cases") || !strings.Contains(s, "unknown for 2") {
		t.Errorf("estimate reads %q", s)
	}
	none := EstimateDuration(cases[3:], func(model.Case) (Rates, bool) { return Rates{}, false })
	if none.Known != 0 || none.Cases != 0 || !strings.Contains(none.String(), "unknown") {
		t.Errorf("no rates at all: %+v %q", none, none.String())
	}
	all := EstimateDuration(cases[:1], func(model.Case) (Rates, bool) { return rates, true })
	if strings.Contains(all.String(), "unknown") {
		t.Errorf("every case estimated, and it still says unknown: %q", all.String())
	}
}

// TC-253: prefix order groups the cases by prompt fingerprint and then by
// request, so neighbours share a prefix; the default order is by id. The
// order never changes which cases there are (AC14.4.5).
func TestPrefixDispatchOrder(t *testing.T) {
	var cases []model.Case
	id := int64(0)
	for _, fp := range []string{"cccc", "aaaa", "bbbb"} {
		for _, hash := range []string{"h3", "h1", "h2"} {
			id++
			cases = append(cases, model.Case{ID: id, PromptFP: fp, RequestHash: fp + hash})
		}
	}
	cases = append(cases, model.Case{ID: 10, PromptFP: "aaaa", RequestHash: "aaaah1", Copy: 1})
	rng := rand.New(rand.NewPCG(7, 7))
	rng.Shuffle(len(cases), func(i, j int) { cases[i], cases[j] = cases[j], cases[i] })
	shuffled := slices.Clone(cases)

	ids := func(cs []model.Case) (out []int64) {
		for _, c := range cs {
			out = append(out, c.ID)
		}
		return out
	}
	prefix := InOrder(cases, OrderPrefix)
	if got, want := ids(prefix), []int64{5, 10, 6, 4, 8, 9, 7, 2, 3, 1}; !slices.Equal(got, want) {
		t.Errorf("prefix order %v, want %v", got, want)
	}
	byID := InOrder(cases, OrderDefault)
	if got, want := ids(byID), []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}; !slices.Equal(got, want) {
		t.Errorf("default order %v, want %v", got, want)
	}
	a, b := ids(prefix), ids(byID)
	slices.Sort(a)
	slices.Sort(b)
	if !slices.Equal(a, b) {
		t.Error("the two orders hold different cases")
	}
	if !slices.Equal(ids(cases), ids(shuffled)) {
		t.Error("ordering changed the slice it was given")
	}
	if ValidOrder("random") || !ValidOrder(OrderPrefix) || !ValidOrder(OrderDefault) {
		t.Error("the orders are default and prefix")
	}
}
