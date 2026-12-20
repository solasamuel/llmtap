package store

import (
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

// Metrics reads the figures of each case without its bodies.
func TestMetrics(t *testing.T) {
	e := testEngine(t)
	g := newGolden(t)
	price := 0.25
	for i, change := range []func(c *model.Case){
		func(c *model.Case) { c.LatencyMs, c.TTFBMs, c.Stream = 400, 40, true },
		func(c *model.Case) { c.LatencyMs, c.CostUSD = 900, &price },
	} {
		req := []byte(`{"model":"m-` + string(rune('1'+i)) + `","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`)
		resp := []byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":3,"cache_read_input_tokens":2}}`)
		if _, err := g.SaveCase(ctx, redactRaw(t, e, "anthropic", "/v1/messages", req, resp, change), SaveOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := g.Metrics(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("%d metrics", len(got))
	}
	if m := got[0]; m.ID != 1 || m.Model != "m-1" || !m.Stream || m.LatencyMs != 400 || m.TTFBMs != 40 ||
		m.Usage.InputTokens != 11 || m.Usage.OutputTokens != 3 || m.Usage.CacheReadTokens != 2 || m.CostUSD != nil {
		t.Errorf("first: %+v", m)
	}
	if m := got[1]; m.Model != "m-2" || m.Stream || m.LatencyMs != 900 || m.CostUSD == nil || *m.CostUSD != 0.25 {
		t.Errorf("second: %+v", m)
	}
	only, err := g.Metrics(ctx, Filter{Model: "m-2"})
	if err != nil || len(only) != 1 || only[0].ID != 2 {
		t.Errorf("filtered: %+v, %v", only, err)
	}
	if _, err := g.Metrics(ctx, Filter{Limit: -1}); err == nil {
		t.Error("a negative limit was accepted")
	}
}
