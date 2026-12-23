package store

import (
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

const (
	llamaReq     = `{"model":"qwen-local","messages":[{"role":"user","content":"write to someone@example.com"}]}`
	llamaTimed   = `{"choices":[{"index":0,"message":{"role":"assistant","content":"Sent to someone@example.com."},"finish_reason":"stop"}],"usage":{"prompt_tokens":16,"completion_tokens":6},"timings":{"prompt_n":16,"prompt_ms":412.5,"predicted_n":6,"predicted_ms":1200,"cache_n":4}}`
	llamaUntimed = `{"choices":[{"index":0,"message":{"role":"assistant","content":"Done."},"finish_reason":"stop"}],"usage":{"prompt_tokens":16,"completion_tokens":2}}`
)

// TC-239, the record path's half: the redacted case carries the timings,
// derived from the redacted body, and the store keeps them; a case
// without timings stores NULL, not zeros (AC14.2.3).
func TestTimingsAreDerivedAfterRedactionAndStored(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	want := model.Timings{PromptN: 16, PredictedN: 6, CacheN: 4, PromptMs: 412.5, PredictedMs: 1200}
	// What capture hands to redaction is ignored: the redacted body decides.
	wrong := func(c *model.Case) { c.Timings = &model.Timings{PromptN: 999} }
	timed := redactRaw(t, e, "openai", "/v1/chat/completions", []byte(llamaReq), []byte(llamaTimed), wrong)
	if got := timed.Case(); got.Timings == nil || *got.Timings != want {
		t.Fatalf("redacted case: timings %+v, want %+v", got.Timings, want)
	}
	if strings.Contains(string(timed.Case().Response), "someone@example.com") {
		t.Fatal("the response was not redacted")
	}
	untimed := redactRaw(t, e, "openai", "/v1/chat/completions", []byte(strings.Replace(llamaReq, "write to", "reply to", 1)), []byte(llamaUntimed), wrong)
	if got := untimed.Case(); got.Timings != nil {
		t.Fatalf("a response without timings gave %+v", got.Timings)
	}
	if _, err := g.SaveCases(ctx, []redact.Redacted{timed, untimed}, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	cases, err := g.Cases(ctx, Filter{})
	if err != nil || len(cases) != 2 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	if cases[0].Timings == nil || *cases[0].Timings != want || cases[1].Timings != nil {
		t.Errorf("stored timings %+v and %+v", cases[0].Timings, cases[1].Timings)
	}
	if n := count(t, g, "timings IS NULL"); n != 1 {
		t.Errorf("%d rows hold NULL timings, want 1", n)
	}
}

// A replayed answer keeps its timings in the run store.
func TestResultKeepsItsTimings(t *testing.T) {
	r := newRuns(t)
	run, err := r.CreateRun(ctx, sampleRun())
	if err != nil {
		t.Fatal(err)
	}
	timed, plain := sampleResult(run.ID, 1), sampleResult(run.ID, 2)
	timed.Timings = &model.Timings{PromptN: 16, PredictedN: 6, PromptMs: 412.5, PredictedMs: 1200}
	for _, res := range []Result{timed, plain} {
		if err := r.SaveResult(ctx, res); err != nil {
			t.Fatal(err)
		}
	}
	results, err := r.Results(ctx, run.ID)
	if err != nil || len(results) != 2 {
		t.Fatalf("%d results, %v", len(results), err)
	}
	if results[0].Timings == nil || *results[0].Timings != *timed.Timings || results[1].Timings != nil {
		t.Errorf("timings read back as %+v and %+v", results[0].Timings, results[1].Timings)
	}
}
