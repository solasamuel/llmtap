package store

import (
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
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

// TC-254, the store's half: the figures of a case include the timings
// the server reported and the identity it was captured under, and are
// still read without any request or response column: they are returned
// unchanged when those columns hold nothing readable (AC14.5.1).
func TestMetricsCarryTimingsAndIdentityWithoutBodies(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	a := servedA()
	want := model.Timings{PromptN: 120, PromptMs: 600, PredictedN: 30, PredictedMs: 1500, CacheN: 40}
	timed := redactRaw(t, e, "openai", "/v1/chat/completions", []byte(strings.Replace(llamaReq, "write to someone@example.com", "one", 1)), []byte(llamaUntimed),
		func(c *model.Case) { c.ServedModel, c.Timings = &a, &want })
	if _, err := g.SaveCases(ctx, []redact.Redacted{timed, servedCase(t, e, "two", nil)}, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.w.ExecContext(ctx, `UPDATE cases SET request = 'gone', canonical = 'gone', response = 'gone', output = 'gone'`); err != nil {
		t.Fatal(err)
	}
	got, err := g.Metrics(ctx, Filter{})
	if err != nil || len(got) != 2 {
		t.Fatalf("%d metrics, %v", len(got), err)
	}
	if m := got[0]; m.Timings == nil || *m.Timings != want || m.Served == nil || !m.Served.Equal(a) {
		t.Errorf("first: timings %+v, identity %+v", m.Timings, m.Served)
	}
	if m := got[1]; m.Timings != nil || m.Served != nil {
		t.Errorf("second: timings %+v, identity %+v", m.Timings, m.Served)
	}
}
