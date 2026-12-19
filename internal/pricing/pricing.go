// Package pricing turns token counts into money. It holds a small table of
// published prices, lets the configuration add to it, and refuses to guess:
// a model or a kind of token with no known price has an unknown cost,
// which is never reported as zero.
package pricing

import (
	"sort"

	"github.com/solasamuel/llmtap/internal/model"
)

// AsOf is the day the embedded prices were read from the provider's
// price list. Prices change; the configuration overrides the table.
const AsOf = "2026-11-03"

// Price is what a model costs, in USD per million tokens.
type Price struct {
	Input, Output float64
	// CacheRead and CacheWrite are nil when the rate is not known. A
	// response that used such tokens then has an unknown cost.
	CacheRead, CacheWrite *float64
	// Long, if set, replaces Input and Output for a request whose prompt
	// is longer than Long.Above tokens.
	Long *LongPrompt
}

// LongPrompt is the rate for requests with long prompts.
type LongPrompt struct {
	Above         int64 // prompt tokens, counting cached ones
	Input, Output float64
}

func usd(v float64) *float64 { return &v }

// embedded holds Anthropic's first-party API prices for the models whose
// published rates were to hand when this was written. Cache-write rates
// were not, and no other provider's prices are here at all: those are
// unknown until the configuration supplies them.
var embedded = map[string]Price{
	"claude-fable-5-2":  {Input: 8, Output: 40, CacheRead: usd(0.20)},
	"claude-mythos-5-2": {Input: 8, Output: 40, CacheRead: usd(0.20)},
	"claude-fable-5-1":  {Input: 10, Output: 50},
	"claude-mythos-5-1": {Input: 10, Output: 50},
	"claude-fable-5":    {Input: 10, Output: 50},
	"claude-opus-5-5":   {Input: 4, Output: 20, CacheRead: usd(0.20)},
	"claude-opus-5":     {Input: 5, Output: 25},
	"claude-opus-4-8":   {Input: 5, Output: 25},
	"claude-opus-4-7":   {Input: 5, Output: 25},
	"claude-opus-4-6":   {Input: 5, Output: 25},
	"claude-sonnet-5-5": {Input: 2, Output: 10, CacheRead: usd(0.10)},
	"claude-sonnet-5":   {Input: 2, Output: 10},
	"claude-sonnet-4-6": {Input: 3, Output: 15},
	"claude-haiku-5-5":  {Input: 0.10, Output: 0.50, Long: &LongPrompt{Above: 100_000, Input: 0.50, Output: 2.50}},
	"claude-haiku-4-5":  {Input: 1, Output: 5},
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

// Cost is what a response with this usage cost, and false if that cannot
// be worked out from the table.
func (t Table) Cost(name string, u model.Usage) (float64, bool) {
	p, ok := t.Lookup(name)
	if !ok {
		return 0, false
	}
	in, out := p.Input, p.Output
	if p.Long != nil && u.InputTokens+u.CacheReadTokens+u.CacheWriteTokens > p.Long.Above {
		in, out = p.Long.Input, p.Long.Output
	}
	total := float64(u.InputTokens)*in + float64(u.OutputTokens)*out
	for _, cached := range []struct {
		tokens int64
		rate   *float64
	}{{u.CacheReadTokens, p.CacheRead}, {u.CacheWriteTokens, p.CacheWrite}} {
		switch {
		case cached.tokens == 0:
		case cached.rate == nil:
			return 0, false
		default:
			total += float64(cached.tokens) * *cached.rate
		}
	}
	return total / 1e6, true
}
