// Package pricing turns token counts into money. It holds a small table of
// published prices, lets the configuration add to it, and refuses to guess:
// a model or a kind of token with no known price has an unknown cost,
// which is never reported as zero.
package pricing

import (
	"sort"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

// AsOf is the day the embedded prices were read from Anthropic's price
// list. Prices change; the configuration overrides the table.
const AsOf = "2026-12-20"

// staleAfter is how long the table is trusted without a warning.
const staleAfter = 90 * 24 * time.Hour

// Now is the clock Stale is asked about; tests replace it.
var Now = time.Now

// Stale reports whether the embedded table was checked more than 90 days
// before now.
func Stale(now time.Time) bool {
	checked, err := time.Parse("2006-01-02", AsOf)
	return err != nil || now.Sub(checked) > staleAfter
}

// Price is what a model costs, in USD per million tokens.
type Price struct {
	Input, Output float64
	// CacheRead, CacheWrite (a 5-minute write) and CacheWrite1h are nil
	// when the rate is not known. A response that used such tokens then
	// has an unknown cost.
	CacheRead, CacheWrite, CacheWrite1h *float64
	// Long, if set, replaces every rate for a request whose prompt is
	// longer than Long.Above tokens.
	Long *LongPrompt
	// Fast, if set, is the price in fast mode. The cache rates keep their
	// ratio to the input price. A fast response on a model with no fast
	// price has an unknown cost.
	Fast *FastMode
}

// LongPrompt is the rate for requests with long prompts.
type LongPrompt struct {
	Above         int64 // prompt tokens, counting cached ones
	Input, Output float64
}

// FastMode is the rate for requests run with speed "fast".
type FastMode struct{ Input, Output float64 }

func usd(v float64) *float64 { return &v }

// claude builds a row of Anthropic's price list. A 5-minute cache write
// costs 1.25 times the input price and a 1-hour write twice; a cache read
// costs readFactor times it, which differs by model.
func claude(input, output, readFactor float64) Price {
	return Price{Input: input, Output: output, CacheRead: usd(input * readFactor), CacheWrite: usd(input * 1.25), CacheWrite1h: usd(input * 2)}
}

func (p Price) fast(input, output float64) Price {
	p.Fast = &FastMode{Input: input, Output: output}
	return p
}

func (p Price) long(above int64, input, output float64) Price {
	p.Long = &LongPrompt{Above: above, Input: input, Output: output}
	return p
}

// embedded holds Anthropic's first-party API prices, as published on the
// day in AsOf. They also apply where Claude is billed at Anthropic's
// rates (Claude Platform on AWS, Microsoft Foundry). Amazon Bedrock and
// Google's Vertex AI set their own prices, and no other provider's prices
// are here at all: those are unknown until the configuration supplies them.
//
// The price list names models, not ids; the ids are the API's.
var embedded = map[string]Price{
	"claude-fable-5-2":  claude(8, 40, 0.025).fast(16, 80),
	"claude-mythos-5-2": claude(8, 40, 0.025).fast(16, 80),
	"claude-fable-5-1":  claude(10, 50, 0.025),
	"claude-mythos-5-1": claude(10, 50, 0.025),
	"claude-fable-5":    claude(10, 50, 0.1),
	"claude-mythos-5":   claude(10, 50, 0.1),
	"claude-opus-5-5":   claude(4, 20, 0.05).fast(8, 40),
	"claude-opus-5":     claude(5, 25, 0.1).fast(10, 50),
	"claude-opus-4-8":   claude(5, 25, 0.1),
	"claude-opus-4-7":   claude(5, 25, 0.1),
	"claude-opus-4-6":   claude(5, 25, 0.1),
	"claude-opus-4-5":   claude(5, 25, 0.1),
	"claude-opus-4-1":   claude(15, 75, 0.1),
	"claude-sonnet-5-5": claude(2, 10, 0.05),
	"claude-sonnet-5":   claude(2, 10, 0.1),
	"claude-sonnet-4-6": claude(3, 15, 0.1),
	"claude-sonnet-4-5": claude(3, 15, 0.1),
	"claude-haiku-5-5":  claude(0.10, 0.50, 0.1).long(100_000, 0.50, 2.50),
	"claude-haiku-4-5":  claude(1, 5, 0.1),
}

// Table maps model ids to prices.
type Table struct{ prices map[string]Price }

// Default is the embedded table.
func Default() Table { return Table{prices: embedded} }

// With returns a table with the given prices added, replacing any the
// table already has for the same model.
func (t Table) With(prices map[string]Price) Table {
	out := make(map[string]Price, len(t.prices)+len(prices))
	for name, p := range t.prices {
		out[name] = p
	}
	for name, p := range prices {
		out[name] = p
	}
	return Table{prices: out}
}

// Models lists the models with a price, sorted.
func (t Table) Models() []string {
	out := make([]string, 0, len(t.prices))
	for name := range t.prices {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Lookup finds a model's price. The id must match exactly, except that a
// release date on the end ("-20251001") is ignored: it names a snapshot
// of the same model. Nothing looser is tried. A near miss that priced a
// new model at an old one's rate would be a wrong number with no warning.
func (t Table) Lookup(name string) (Price, bool) {
	if p, ok := t.prices[name]; ok {
		return p, true
	}
	if base, ok := undated(name); ok {
		p, ok := t.prices[base]
		return p, ok
	}
	return Price{}, false
}

// undated strips a trailing "-YYYYMMDD".
func undated(name string) (string, bool) {
	const suffix = len("-20060102")
	if len(name) <= suffix || name[len(name)-suffix] != '-' {
		return "", false
	}
	for _, c := range name[len(name)-suffix+1:] {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return name[:len(name)-suffix], true
}

// Platforms that set their own prices for Claude. What a response cost
// there is not in this table.
var partnerPriced = map[string]bool{"bedrock": true, "vertex": true}

// CostOn is Cost for a response that came through a platform: "" or
// "anthropic" for Anthropic's own API. A platform that sets its own
// prices has an unknown cost.
func (t Table) CostOn(platform, name string, u model.Usage) (float64, bool) {
	if partnerPriced[platform] {
		return 0, false
	}
	return t.Cost(name, u)
}

// Cost is what a response with this usage cost, and false if that cannot
// be worked out from the table.
func (t Table) Cost(name string, u model.Usage) (float64, bool) {
	if u.Unknown {
		return 0, false // no token counts: the cost is unknown, whatever the price
	}
	p, ok := t.Lookup(name)
	if !ok {
		return 0, false
	}
	// Every rate moves with the input price: under the long-prompt tier
	// and in fast mode the cache rates keep their ratio to it.
	in, out, scale := p.Input, p.Output, 1.0
	if p.Long != nil && u.InputTokens+u.CacheReadTokens+u.CacheWriteTokens > p.Long.Above {
		in, out = p.Long.Input, p.Long.Output
	}
	if u.Fast {
		if p.Fast == nil {
			return 0, false
		}
		in, out = p.Fast.Input, p.Fast.Output
	}
	if p.Input > 0 {
		scale = in / p.Input
	}
	hour := min(max(u.CacheWrite1hTokens, 0), u.CacheWriteTokens)
	total := float64(u.InputTokens)*in + float64(u.OutputTokens)*out
	for _, cached := range []struct {
		tokens int64
		rate   *float64
	}{{u.CacheReadTokens, p.CacheRead}, {u.CacheWriteTokens - hour, p.CacheWrite}, {hour, p.CacheWrite1h}} {
		switch {
		case cached.tokens == 0:
		case cached.rate == nil:
			return 0, false
		default:
			total += float64(cached.tokens) * *cached.rate * scale
		}
	}
	return total / 1e6, true
}

// Routed prices a call by the route it goes through as well as by its
// model. A free route costs exactly zero for every token kind and every
// model, and the table is not consulted for it. That zero belongs to the
// route: the same model on any other route is priced from the table, or
// has no price.
type Routed struct {
	Table Table
	// Free reports whether a route is free. Nil: none is.
	Free func(route string) bool
}

// Cost is what a call cost. known is false when the price is not known;
// free is true when the cost is zero because the route is free, which
// holds even when the call's token counts are unknown.
func (r Routed) Cost(route, platform, name string, u model.Usage) (usd float64, known, free bool) {
	if r.Free != nil && r.Free(route) {
		return 0, true, true
	}
	if u.Unknown {
		return 0, false, false
	}
	usd, known = r.Table.CostOn(platform, name, u)
	return usd, known, false
}
