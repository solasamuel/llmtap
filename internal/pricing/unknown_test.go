package pricing

import (
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

// TC-282: a call whose token counts are unknown has no cost, whatever the
// model costs, a model priced at zero included (AC3.7.2).
func TestUnknownUsageHasNoCost(t *testing.T) {
	table := Default().With(map[string]Price{"local-model": {}})
	for _, name := range []string{"claude-opus-5-5", "local-model"} {
		if cost, ok := table.Cost(name, model.Usage{Unknown: true}); ok {
			t.Errorf("%s: unknown usage priced at %v", name, cost)
		}
		if _, ok := table.Cost(name, model.Usage{}); !ok {
			t.Errorf("%s: zero tokens, which is a count, has no cost", name)
		}
		if _, ok := table.CostOn("", name, model.Usage{Unknown: true}); ok {
			t.Errorf("%s: CostOn priced unknown usage", name)
		}
	}
}
