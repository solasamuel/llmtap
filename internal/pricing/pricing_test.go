package pricing

import (
	"math"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func rate(v float64) *float64 { return &v }

// TC-097: cost is tokens times the table's rate per million, each kind of
// token at its own rate.
func TestCost(t *testing.T) {
	table := Default()
	for _, tt := range []struct {
		model string
		usage model.Usage
		want  float64
	}{
		// 1M in at $4 and 100k out at $20.
		{"claude-opus-5-5", model.Usage{InputTokens: 1_000_000, OutputTokens: 100_000}, 4 + 2},
		// 1,234 in at $2 and 567 out at $10.
		{"claude-sonnet-5-5", model.Usage{InputTokens: 1234, OutputTokens: 567}, 1234*2e-6 + 567*10e-6},
		// Cache reads at their own rate: 500k at $0.20.
		{"claude-opus-5-5", model.Usage{InputTokens: 1000, OutputTokens: 1000, CacheReadTokens: 500_000}, 0.004 + 0.02 + 0.1},
		{"claude-fable-5-2", model.Usage{InputTokens: 10, OutputTokens: 10}, 10*8e-6 + 10*40e-6},
		{"claude-haiku-4-5", model.Usage{}, 0},
	} {
		got, ok := table.Cost(tt.model, tt.usage)
		if !ok || !near(got, tt.want) {
			t.Errorf("Cost(%s, %+v) = %v, %v; want %v", tt.model, tt.usage, got, ok, tt.want)
		}
	}
}

// TC-098: what has no price has an unknown cost. It is never free.
func TestUnknownIsNeverZero(t *testing.T) {
	// A configured price with no cache rates: such tokens cannot be priced.
	table := Default().With(map[string]Price{"bare-model": {Input: 1, Output: 2}})
	for name, tt := range map[string]struct {
		model string
		usage model.Usage
	}{
		"unknown model":            {"some-new-model", model.Usage{InputTokens: 10, OutputTokens: 10}},
		"no model":                 {"", model.Usage{InputTokens: 10}},
		"other provider":           {"gpt-4o", model.Usage{InputTokens: 10, OutputTokens: 10}},
		"a longer name":            {"claude-opus-5-5-preview", model.Usage{InputTokens: 10}},
		"a shorter name":           {"claude-opus", model.Usage{InputTokens: 10}},
		"cache writes, no rate":    {"bare-model", model.Usage{InputTokens: 10, CacheWriteTokens: 5}},
		"cache reads, no rate":     {"bare-model", model.Usage{InputTokens: 10, CacheReadTokens: 5}},
		"not a date after the id":  {"claude-opus-5-5-2026", model.Usage{InputTokens: 10}},
		"letters where a date was": {"claude-opus-5-5-2026040a", model.Usage{InputTokens: 10}},
	} {
		if cost, ok := table.Cost(tt.model, tt.usage); ok || cost != 0 {
			t.Errorf("%s: Cost = %v, %v; want unknown", name, cost, ok)
		}
	}
	if _, ok := table.Lookup("gpt-4o"); ok {
		t.Error("a price was found for a model that is not in the table")
	}
}

// A model id with a release date on the end is the same model.
func TestDatedIDs(t *testing.T) {
	table := Default()
	plain, _ := table.Cost("claude-haiku-4-5", model.Usage{InputTokens: 1000, OutputTokens: 1000})
	dated, ok := table.Cost("claude-haiku-4-5-20251001", model.Usage{InputTokens: 1000, OutputTokens: 1000})
	if !ok || dated != plain || plain == 0 {
		t.Errorf("dated id: %v, %v; plain %v", dated, ok, plain)
	}
	// An exact entry wins over the date rule.
	custom := table.With(map[string]Price{"claude-haiku-4-5-20251001": {Input: 100, Output: 100}})
	if got, _ := custom.Cost("claude-haiku-4-5-20251001", model.Usage{InputTokens: 1_000_000}); got != 100 {
		t.Errorf("exact entry: %v", got)
	}
}

// Claude Haiku 5.5 costs more per token for a long prompt.
func TestLongPromptRate(t *testing.T) {
	table := Default()
	short, ok := table.Cost("claude-haiku-5-5", model.Usage{InputTokens: 50_000, OutputTokens: 1000})
	if !ok || !near(short, 50_000*0.10e-6+1000*0.50e-6) {
		t.Errorf("short prompt: %v, %v", short, ok)
	}
	long, ok := table.Cost("claude-haiku-5-5", model.Usage{InputTokens: 150_000, OutputTokens: 1000})
	if !ok || !near(long, 150_000*0.50e-6+1000*2.50e-6) {
		t.Errorf("long prompt: %v, %v", long, ok)
	}
	// Exactly at the threshold is still the lower rate.
	if at, _ := table.Cost("claude-haiku-5-5", model.Usage{InputTokens: 100_000}); !near(at, 0.01) {
		t.Errorf("at the threshold: %v", at)
	}
}

// AC6.4.3: the configuration adds to the table and overrides it.
func TestConfiguredPrices(t *testing.T) {
	table := Default().With(map[string]Price{
		"gpt-4o":          {Input: 2.5, Output: 10, CacheRead: rate(1.25)},
		"claude-opus-5-5": {Input: 1, Output: 2, CacheRead: rate(0.5), CacheWrite: rate(3)},
		"local-llama":     {}, // free, and said to be
	})
	if got, ok := table.Cost("gpt-4o", model.Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000}); !ok || !near(got, 13.75) {
		t.Errorf("added: %v, %v", got, ok)
	}
	if got, ok := table.Cost("claude-opus-5-5", model.Usage{InputTokens: 1_000_000, CacheWriteTokens: 1_000_000}); !ok || !near(got, 4) {
		t.Errorf("overridden: %v, %v", got, ok)
	}
	if got, ok := table.Cost("local-llama", model.Usage{InputTokens: 5000, OutputTokens: 5000}); !ok || got != 0 {
		t.Errorf("a model priced at zero on purpose: %v, %v", got, ok)
	}
	// The default table is not changed by deriving from it.
	if got, _ := Default().Cost("claude-opus-5-5", model.Usage{InputTokens: 1_000_000}); got != 4 {
		t.Errorf("the default table changed: %v", got)
	}
}

func TestTheEmbeddedTableIsSane(t *testing.T) {
	models := Default().Models()
	if len(models) < 10 {
		t.Fatalf("%d models in the table", len(models))
	}
	for _, name := range models {
		p, _ := Default().Lookup(name)
		if p.Input <= 0 || p.Output <= p.Input {
			t.Errorf("%s: input %v, output %v", name, p.Input, p.Output)
		}
		if p.CacheRead != nil && (*p.CacheRead <= 0 || *p.CacheRead >= p.Input) {
			t.Errorf("%s: cache read %v against input %v", name, *p.CacheRead, p.Input)
		}
		if p.Long != nil && (p.Long.Above <= 0 || p.Long.Input <= p.Input || p.Long.Output <= p.Output) {
			t.Errorf("%s: long-prompt rate %+v", name, *p.Long)
		}
	}
	if AsOf == "" {
		t.Error("the table does not say when its prices were read")
	}
}
