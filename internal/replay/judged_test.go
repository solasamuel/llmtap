package replay

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// isJudge tells a judge call from a replayed request at the fake.
func isJudge(req fakellm.Request) bool {
	return strings.Contains(string(req.Body), `"output_config"`)
}

func verdictJSON(outcome string, score, reason string) []byte {
	return fakellm.AnthropicMessage(`{"outcome":"` + outcome + `","score":` + score + `,"reason":"` + reason + `"}`)
}

// judged adds a judge that calls the rig's fake provider.
func (r *rig) judged(o model.Override) Options {
	opts := r.options(o)
	opts.Judge = &judge.Judge{Client: r.client, Adapters: registry, Model: judge.Model{Provider: "anthropic", Name: "judge-model"},
		Price: func(string, model.Usage) (float64, bool) { return 0.002, true }}
	return opts
}

func (r *rig) verdicts() map[int64]store.Verdict {
	r.t.Helper()
	list, err := r.runs.Verdicts(ctx, r.run.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[int64]store.Verdict{}
	for _, v := range list {
		out[v.CaseID] = v
	}
	return out
}

func count(reqs []fakellm.Request, judgeCalls bool) int {
	n := 0
	for _, req := range reqs {
		if isJudge(req) == judgeCalls {
			n++
		}
	}
	return n
}

// Each replayed answer is judged as it arrives and the verdict is stored
// beside it. An answer that is the same as the captured one costs no
// judge call.
func TestJudgedRun(t *testing.T) {
	r := newRig(t, numbered(5, nil)...) // every captured reply is "ok"
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		switch {
		case isJudge(req) && strings.Contains(string(req.Body), "question 3"):
			return &fakellm.Response{Body: verdictJSON("regressed", "0.2", "Drops the answer.")}
		case isJudge(req) && strings.Contains(string(req.Body), "question 4"):
			return &fakellm.Response{Body: fakellm.AnthropicMessage("no verdict here")}
		case isJudge(req):
			return &fakellm.Response{Body: verdictJSON("improved", "1", "Clearer.")}
		case asks(req, "question 1"):
			return &fakellm.Response{Body: fakellm.AnthropicMessage(" ok\n")} // the captured answer, but for whitespace
		case asks(req, "question 5"):
			return &fakellm.Response{Status: 400}
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage("a different answer")}
	})
	out, err := Execute(ctx, r.judged(model.Override{}))
	if err != nil {
		t.Fatal(err)
	}
	want := store.Totals{Cases: 5, Replayed: 4, ReplayErrors: 1, Equivalent: 1, Improved: 1, Regressed: 1, JudgeErrors: 1, UnknownCost: 4}
	got := out.Totals
	// One call each for cases 2 and 3, three for case 4, none for case 1.
	if cost := got.JudgeCostUSD; cost < 0.010-1e-9 || cost > 0.010+1e-9 {
		t.Errorf("judge cost %v, want 5 calls at 0.002", cost)
	}
	got.JudgeCostUSD = 0
	if got != want || out.Status != store.RunComplete {
		t.Errorf("totals %+v (%s), want %+v", got, out.Status, want)
	}
	reqs := r.up.Requests()
	if count(reqs, false) != 5 || count(reqs, true) != 5 {
		t.Errorf("%d replay requests and %d judge calls, want 5 and 5", count(reqs, false), count(reqs, true))
	}

	v := r.verdicts()
	if len(v) != 4 {
		t.Fatalf("%d verdicts, want one per replayed case", len(v))
	}
	if got := v[1]; got.Status != store.VerdictOK || got.Outcome != store.OutcomeEquivalent || got.Score != 1 || got.Reason != "identical" || got.Source != store.SourceIdentical || got.JudgeCostUSD != nil {
		t.Errorf("case 1: %+v", got)
	}
	if got := v[2]; got.Outcome != store.OutcomeImproved || got.Source != store.SourceJudge || got.JudgeCostUSD == nil || *got.JudgeCostUSD != 0.002 {
		t.Errorf("case 2: %+v", got)
	}
	if got := v[3]; got.Outcome != store.OutcomeRegressed || got.Score != 0.2 || got.Reason != "Drops the answer." || !strings.Contains(got.Raw, "Drops the answer.") {
		t.Errorf("case 3: %+v", got)
	}
	if got := v[4]; got.Status != store.VerdictJudgeError || got.Outcome != "" || !strings.Contains(got.Reason, "no verdict") || got.Raw != "no verdict here" {
		t.Errorf("case 4: %+v", got)
	}
	if _, has := v[5]; has {
		t.Error("a case with no answer was judged")
	}

	// What the judge was shown: the captured request, the captured answer
	// and the new one.
	for _, req := range reqs {
		if isJudge(req) && strings.Contains(string(req.Body), "question 2") {
			body := string(req.Body)
			for _, want := range []string{"Be brief.", `<original>\nok\n</original>`, `<new>\na different answer\n</new>`, `"model":"judge-model"`} {
				if !strings.Contains(body, want) {
					t.Errorf("the judge call lacks %q:\n%s", want, body)
				}
			}
		}
	}
	run, _ := r.runs.Run(ctx, r.run.ID)
	if run.Totals != out.Totals {
		t.Errorf("stored totals %+v differ from %+v", run.Totals, out.Totals)
	}
}

// TC-112: when every answer comes back as it was captured, everything is
// equivalent with score 1 and the judge is never called (AC7.3.2).
func TestIdenticalOutputsNeverReachTheJudge(t *testing.T) {
	r := newRig(t, numbered(8, nil)...)
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		return &fakellm.Response{Body: fakellm.AnthropicMessage("ok")}
	})
	out, err := Execute(ctx, r.judged(model.Override{}))
	if err != nil || out.Totals.Equivalent != 8 || out.Totals.JudgeCostUSD != 0 || out.Totals.UnknownJudgeCost != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if n := count(r.up.Requests(), true); n != 0 {
		t.Errorf("the judge received %d requests", n)
	}
	for id, v := range r.verdicts() {
		if v.Score != 1 || v.Outcome != store.OutcomeEquivalent {
			t.Errorf("case %d: %+v", id, v)
		}
	}
}

// AC6.5.1 with a judge: a case with an answer but no verdict is judged
// from the stored answer, without being replayed again.
func TestStoredAnswersAreJudgedWithoutReplaying(t *testing.T) {
	r := newRig(t, numbered(4, nil)...)
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if isJudge(req) {
			return &fakellm.Response{Body: verdictJSON("equivalent", "0.9", "Same.")}
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage("a different answer")}
	})
	// First, a run without a judge.
	if _, err := Execute(ctx, r.options(model.Override{})); err != nil {
		t.Fatal(err)
	}
	// Case 2 already has a verdict; case 3 had a judge error.
	for _, v := range []store.Verdict{
		{RunID: r.run.ID, CaseID: 2, Status: store.VerdictOK, Outcome: store.OutcomeRegressed, Score: 0.1, Reason: "kept", Source: store.SourceJudge},
		{RunID: r.run.ID, CaseID: 3, Status: store.VerdictJudgeError, Reason: "earlier failure"},
	} {
		if err := r.runs.SaveVerdict(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	opts := r.judged(model.Override{})
	opts.Done = map[int64]bool{1: true, 2: true, 3: true, 4: true}
	opts.Judged = map[int64]bool{2: true}
	out, err := Execute(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	reqs := r.up.Requests()
	if count(reqs, false) != 4 || count(reqs, true) != 3 {
		t.Errorf("%d replay requests in all and %d judge calls; want 4 (none new) and 3", count(reqs, false), count(reqs, true))
	}
	v := r.verdicts()
	if len(v) != 4 || v[2].Reason != "kept" || v[3].Status != store.VerdictOK || v[1].Outcome != store.OutcomeEquivalent {
		t.Errorf("verdicts: %+v", v)
	}
	if out.Status != store.RunComplete || out.Totals.Equivalent != 3 || out.Totals.Regressed != 1 || out.Totals.JudgeErrors != 0 {
		t.Errorf("outcome: %+v", out)
	}
}

// Interrupted while the judge is thinking: the answer is kept, there is
// no verdict and no judge error, and the run is incomplete.
func TestCancelledWhileJudging(t *testing.T) {
	r := newRig(t, numbered(3, nil)...)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if isJudge(req) {
			cancel()
			return &fakellm.Response{Delay: 3 * time.Second, Body: verdictJSON("equivalent", "1", "late")}
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage("a different answer")}
	})
	opts := r.judged(model.Override{})
	opts.Concurrency = 1
	out, err := Execute(cctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.RunIncomplete || out.Stopped != StoppedInterrupted || len(r.results()) != 1 || len(r.verdicts()) != 0 {
		t.Errorf("outcome %+v, %d results, %d verdicts", out, len(r.results()), len(r.verdicts()))
	}

	// Every case answered but one not judged is still incomplete.
	r2 := newRig(t, numbered(2, nil)...)
	r2.up.Respond(func(req fakellm.Request) *fakellm.Response {
		return &fakellm.Response{Body: fakellm.AnthropicMessage("a different answer")}
	})
	if _, err := Execute(ctx, r2.options(model.Override{})); err != nil {
		t.Fatal(err)
	}
	done, stop := context.WithCancel(ctx)
	stop()
	opts = r2.judged(model.Override{})
	opts.Done = map[int64]bool{1: true, 2: true}
	if out, err := Execute(done, opts); err != nil || out.Status != store.RunIncomplete {
		t.Errorf("answered but unjudged: %+v, %v", out, err)
	}
}

// The cost cap counts what the judge costs too.
func TestBudgetCountsJudgeCalls(t *testing.T) {
	r := newRig(t, numbered(20, nil)...)
	var judgeCalls atomic.Int32
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if isJudge(req) {
			judgeCalls.Add(1)
			return &fakellm.Response{Body: verdictJSON("equivalent", "1", "Same.")}
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage("a different answer")}
	})
	opts := r.judged(model.Override{})
	opts.Concurrency = 1
	opts.Price = func(string, model.Usage) (float64, bool) { return 0.001, true }
	opts.MaxCostUSD = 0.009 // three cases at 0.001 + 0.002 each
	out, err := Execute(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.RunIncomplete || out.Stopped != StoppedBudget || out.Totals.Replayed != 3 || judgeCalls.Load() != 3 {
		t.Errorf("outcome %+v with %d judge calls; want 3 cases", out, judgeCalls.Load())
	}
	if out.Totals.ReplayCostUSD < 0.003-1e-9 || out.Totals.JudgeCostUSD < 0.006-1e-9 {
		t.Errorf("costs: %+v", out.Totals)
	}

	// A judge with no price: its verdicts are counted as of unknown cost.
	u := newRig(t, numbered(2, nil)...)
	u.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if isJudge(req) {
			return &fakellm.Response{Body: verdictJSON("equivalent", "1", "Same.")}
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage("a different answer")}
	})
	opts = u.judged(model.Override{})
	opts.Judge.Price = nil
	if out, _ := Execute(ctx, opts); out.Totals.UnknownJudgeCost != 2 || out.Totals.JudgeCostUSD != 0 {
		t.Errorf("unknown judge cost: %+v", out.Totals)
	}
}
