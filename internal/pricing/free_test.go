package pricing

import (
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

// TC-249, the pricing half: a free route prices every token kind at
// exactly zero, whatever the model and without consulting the table; the
// same model on another route is priced from the table, or unknown
// (AC14.4.1).
func TestFreeRoutesCostZeroAndOnlyForThemselves(t *testing.T) {
	r := Routed{Table: Default(), Free: func(route string) bool { return route == "local" }}
	u := model.Usage{InputTokens: 1000, OutputTokens: 500, CacheReadTokens: 200, CacheWriteTokens: 100}

	cost, known, free := r.Cost("local", "", "unlisted-q4.gguf", u)
	if cost != 0 || !known || !free {
		t.Errorf("free route, unlisted model: %v %v %v, want 0 true true", cost, known, free)
	}
	// No token counts: still exactly zero, not unknown.
	if cost, known, free := r.Cost("local", "", "unlisted-q4.gguf", model.Usage{Unknown: true}); cost != 0 || !known || !free {
		t.Errorf("free route, no token counts: %v %v %v", cost, known, free)
	}
	// A model the table does price is still free on a free route.
	if cost, known, free := r.Cost("local", "", "claude-sonnet-5-5", u); cost != 0 || !known || !free {
		t.Errorf("free route, listed model: %v %v %v", cost, known, free)
	}
	// The zero never reaches another route.
	if _, known, free := r.Cost("hosted", "", "unlisted-q4.gguf", u); known || free {
		t.Errorf("the same model on another route: known %v, free %v; want unknown", known, free)
	}
	want, _ := Default().Cost("claude-sonnet-5-5", u)
	if cost, known, free := r.Cost("hosted", "", "claude-sonnet-5-5", u); !known || free || cost != want || cost == 0 {
		t.Errorf("a priced model on another route: %v %v %v, want %v", cost, known, free, want)
	}
	if _, known, _ := r.Cost("hosted", "", "claude-sonnet-5-5", model.Usage{Unknown: true}); known {
		t.Error("no token counts on a priced route must stay unknown")
	}
	// Without a rule nothing is free.
	if _, known, free := (Routed{Table: Default()}).Cost("local", "", "unlisted-q4.gguf", u); known || free {
		t.Error("a table with no free routes priced an unlisted model")
	}
}
