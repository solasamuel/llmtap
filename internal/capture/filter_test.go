package capture

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

// TC-177: only the named models are kept, and of those about the asked
// share; the rest are skipped with the filter reason (AC11.7.2).
func TestFilterByModelAndRate(t *testing.T) {
	kept := map[string]int{}
	next := func(_ context.Context, ex *Exchange) error { kept[ex.Case.Model]++; return nil }
	h := Filtered(Filter{Models: []string{"claude-a", "claude-opus-*"}, Rate: 0.1}, next)
	skipped := 0
	for i := range 3000 {
		for _, name := range []string{"claude-a", "claude-b", "claude-opus-5-5"} {
			ex := &Exchange{RequestBody: fmt.Appendf(nil, `{"model":%q,"n":%d}`, name, i), Case: &model.Case{Model: name}}
			err := h(context.Background(), ex)
			var skip *SkipError
			switch {
			case errors.As(err, &skip) && skip.Reason == SkipFiltered:
				skipped++
			case err != nil:
				t.Fatal(err)
			}
		}
	}
	if kept["claude-b"] != 0 {
		t.Errorf("%d cases of a model that was not asked for", kept["claude-b"])
	}
	for _, name := range []string{"claude-a", "claude-opus-5-5"} {
		if n := kept[name]; n < 220 || n > 380 {
			t.Errorf("%s: kept %d of 3000 at a rate of 0.1", name, n)
		}
	}
	if skipped+kept["claude-a"]+kept["claude-opus-5-5"] != 9000 {
		t.Errorf("skipped %d, kept %v: they do not add up", skipped, kept)
	}
	// The same request is always decided the same way, so a retry of a
	// dropped request does not slip in.
	ex := func() *Exchange {
		return &Exchange{RequestBody: []byte(`{"model":"claude-a","n":"same"}`), Case: &model.Case{Model: "claude-a"}}
	}
	first := h(context.Background(), ex())
	for range 20 {
		if again := h(context.Background(), ex()); (again == nil) != (first == nil) {
			t.Fatal("the same request was kept once and dropped once")
		}
	}
	// No filter keeps everything.
	all := 0
	open := Filtered(Filter{}, func(context.Context, *Exchange) error { all++; return nil })
	for i := range 50 {
		_ = open(context.Background(), &Exchange{RequestBody: fmt.Appendf(nil, `{"n":%d}`, i), Case: &model.Case{Model: "anything"}})
	}
	if all != 50 || SkipFiltered.String() != "filter" {
		t.Errorf("kept %d of 50 with no filter; reason %q", all, SkipFiltered)
	}
}
