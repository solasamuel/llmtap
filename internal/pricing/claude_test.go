package pricing

import (
	"regexp"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

// TC-173: every listed model has all four rates, the table says when it
// was checked, and the configuration's price wins (AC11.6.1).
func TestTableIsCompleteAndOverridable(t *testing.T) {
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(AsOf) {
		t.Fatalf("AsOf = %q", AsOf)
	}
	table := Default()
	if len(table.Models()) < 15 {
		t.Errorf("only %d models", len(table.Models()))
	}
	for _, name := range table.Models() {
		p, _ := table.Lookup(name)
		if p.Input <= 0 || p.Output <= 0 || p.CacheRead == nil || p.CacheWrite == nil || p.CacheWrite1h == nil {
			t.Errorf("%s: a rate is missing: %+v", name, p)
			continue
		}
		// The published rule: a 5-minute write is 1.25x input, a 1-hour write 2x.
		if !near(*p.CacheWrite, 1.25*p.Input) || !near(*p.CacheWrite1h, 2*p.Input) || *p.CacheRead >= p.Input {
			t.Errorf("%s: cache rates do not follow from input %v: %v %v %v", name, p.Input, *p.CacheRead, *p.CacheWrite, *p.CacheWrite1h)
		}
	}
	over := table.With(map[string]Price{"claude-opus-5-5": {Input: 1, Output: 2, CacheRead: rate(0.5), CacheWrite: rate(3)}})
	if got, ok := over.Cost("claude-opus-5-5", model.Usage{InputTokens: 1e6, OutputTokens: 1e6, CacheReadTokens: 1e6, CacheWriteTokens: 1e6}); !ok || !near(got, 6.5) {
		t.Errorf("overridden cost %v, %v; want 6.5", got, ok)
	}
}

// TC-174: cache tokens, the long-prompt tier and fast mode, each against a
// figure worked out by hand from the published prices (AC11.6.2).
func TestCacheTierAndFastModeCost(t *testing.T) {
	table := Default()
	for name, tt := range map[string]struct {
		model string
		usage model.Usage
		want  float64
	}{
		// Opus 5.5: 1,000 in at $4, 2,000 out at $20, 100,000 read at $0.20, 10,000 written at $5.
		"cache read and write": {"claude-opus-5-5", model.Usage{InputTokens: 1000, OutputTokens: 2000, CacheReadTokens: 100_000, CacheWriteTokens: 10_000},
			(1000*4 + 2000*20 + 100_000*0.20 + 10_000*5) / 1e6},
		// Of the 10,000 written, 4,000 are 1-hour writes at $8; the other 6,000 at $5.
		"one-hour writes": {"claude-opus-5-5", model.Usage{CacheWriteTokens: 10_000, CacheWrite1hTokens: 4000}, (6000*5 + 4000*8) / 1e6},
		// Sonnet 4.6: reads at 0.1x of $3.
		"standard read rate": {"claude-sonnet-4-6", model.Usage{CacheReadTokens: 1_000_000}, 0.30},
		// Haiku 5.5 up to 100,000 prompt tokens: $0.10 in, $0.50 out, $0.01 read.
		"haiku short": {"claude-haiku-5-5", model.Usage{InputTokens: 40_000, CacheReadTokens: 60_000, OutputTokens: 1000}, (40_000*0.10 + 60_000*0.01 + 1000*0.50) / 1e6},
		// One more prompt token, cached ones counted: $0.50 in, $2.50 out, $0.05 read, $0.625 written.
		"haiku long": {"claude-haiku-5-5", model.Usage{InputTokens: 40_001, CacheReadTokens: 50_000, CacheWriteTokens: 10_000, OutputTokens: 1000},
			(40_001*0.50 + 50_000*0.05 + 10_000*0.625 + 1000*2.50) / 1e6},
		// Fast mode on Opus 5.5 is $8 and $40; cache multipliers apply on top: reads 0.05 x 8, writes 1.25 x 8.
		"fast": {"claude-opus-5-5", model.Usage{InputTokens: 1000, OutputTokens: 1000, CacheReadTokens: 1000, CacheWriteTokens: 1000, Fast: true},
			(1000*8 + 1000*40 + 1000*0.40 + 1000*10) / 1e6},
		"fast fable": {"claude-fable-5-2", model.Usage{InputTokens: 1e6, OutputTokens: 1e6, Fast: true}, 96},
	} {
		got, ok := table.Cost(tt.model, tt.usage)
		if !ok || !near(got, tt.want) {
			t.Errorf("%s: %v, %v; want %v", name, got, ok, tt.want)
		}
	}
	// Fast mode on a model with no fast price is unknown, not standard.
	if cost, ok := table.Cost("claude-sonnet-5-5", model.Usage{InputTokens: 10, Fast: true}); ok || cost != 0 {
		t.Errorf("fast without a fast price: %v, %v", cost, ok)
	}
}

// TC-175: a table checked long ago says so, and traffic through a partner
// platform, which sets its own prices, has an unknown cost (AC11.6.3).
func TestStaleTableAndPartnerPlatforms(t *testing.T) {
	checked, err := time.Parse("2006-01-02", AsOf)
	if err != nil {
		t.Fatal(err)
	}
	if Stale(checked.AddDate(0, 0, 90)) || !Stale(checked.AddDate(0, 0, 91)) || Stale(checked.AddDate(0, 0, -5)) {
		t.Error("the table is stale after more than 90 days, and not before")
	}
	table := Default()
	u := model.Usage{InputTokens: 1000, OutputTokens: 1000}
	for _, platform := range []string{"bedrock", "vertex"} {
		if cost, ok := table.CostOn(platform, "claude-opus-5-5", u); ok || cost != 0 {
			t.Errorf("%s: %v, %v; want unknown", platform, cost, ok)
		}
	}
	// Anthropic's own API, and the platforms billed at its rates.
	for _, platform := range []string{"", "anthropic", "foundry", "aws"} {
		if cost, ok := table.CostOn(platform, "claude-opus-5-5", u); !ok || !near(cost, 0.024) {
			t.Errorf("%q: %v, %v; want 0.024", platform, cost, ok)
		}
	}
	// A partner platform's model id is not a first-party id either.
	for _, id := range []string{"anthropic.claude-opus-5-5-v1:0", "us.anthropic.claude-sonnet-5-5-v1:0", "claude-opus-5-5@20260801"} {
		if _, ok := table.Cost(id, u); ok {
			t.Errorf("%s has a price", id)
		}
	}
}
