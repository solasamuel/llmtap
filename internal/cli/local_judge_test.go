package cli

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/store"
)

// chatVerdict is a verdict as a Chat Completions reply, with the usage a
// call is priced by.
func chatVerdict(outcome, score, reason string) *fakellm.Response {
	return &fakellm.Response{Body: fakellm.OpenAIChat(`{"outcome":"` + outcome + `","score":` + score + `,"reason":"` + reason + `"}`)}
}

// judgePrompt is the prompt of a judge call.
func judgePrompt(t testing.TB, req fakellm.Request) string {
	var body struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil || len(body.Messages) != 1 {
		t.Errorf("judge request: %v\n%s", err, req.Body)
		return ""
	}
	return body.Messages[0].Content
}

func judgeCalls(s *fakellm.Server) (calls []fakellm.Request) {
	for _, req := range s.Requests() {
		if isJudgeCall(req) {
			calls = append(calls, req)
		}
	}
	return calls
}

// serve makes the fake serve l with another answer than the cases were
// captured with, so that a replay has something for a judge to compare.
func serve(local *fakellm.Server, l fakellm.Llama, reply string) {
	l.Reply = reply
	local.ServeLlama(l)
}

// TC-256: a judge on a route. No API key is in the environment and none
// is sent; the verdict is asked for through response_format with the
// verdict schema; a score out of range in the reply is a judge error and
// not a verdict. On a free route the judge's calls cost exactly zero, so
// a cost cap needs no --allow-unknown-cost (AC14.6.1, AC14.4.1).
func TestRouteJudgeNeedsNoKeyAndAsksForTheSchema(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := captured(t, local, 2, "    price: free\n")
	serve(local, llamaA(), "A different answer this time.")
	local.Respond(func(req fakellm.Request) *fakellm.Response {
		switch {
		case !isJudgeCall(req):
			return nil
		case strings.Contains(judgePrompt(t, req), "question number 2"):
			return chatVerdict("equivalent", "1.5", "Out of range.")
		}
		return chatVerdict("equivalent", "0.9", "Same meaning.")
	})
	code, stdout, stderr := s.replay("--baseline", "--judge", "--judge-model", "route:local", "--max-cost", "1")
	if code == exit.Usage {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	calls := judgeCalls(local)
	if len(calls) != 4 { // one for the first case; three tries for the second
		t.Fatalf("%d judge calls, want 4\n%s\n%s", len(calls), stdout, stderr)
	}
	for _, req := range calls {
		if req.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "" || req.Header.Get("X-Api-Key") != "" {
			t.Errorf("judge call to %s with credentials %q %q", req.Path, req.Header.Get("Authorization"), req.Header.Get("X-Api-Key"))
		}
		var body struct {
			ResponseFormat struct {
				Type       string `json:"type"`
				JSONSchema struct {
					Schema struct {
						Required   []string                   `json:"required"`
						Properties map[string]json.RawMessage `json:"properties"`
					} `json:"schema"`
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			t.Fatal(err)
		}
		schema := body.ResponseFormat.JSONSchema.Schema
		if body.ResponseFormat.Type != "json_schema" || len(schema.Required) != 3 || schema.Properties["outcome"] == nil || schema.Properties["score"] == nil || schema.Properties["reason"] == nil {
			t.Errorf("the judge request does not ask for the verdict schema: %s", req.Body)
		}
	}
	rig := &replayRig{t: t, state: s.state}
	run, _ := rig.last()
	if run.JudgeModel != "route:local" || run.JudgePromptHash != judge.PromptHash() {
		t.Errorf("run judged by %q, prompt %q", run.JudgeModel, run.JudgePromptHash)
	}
	verdicts := rig.verdicts(run.ID)
	if v := verdicts[1]; v.Status != store.VerdictOK || v.Outcome != store.OutcomeEquivalent || v.JudgeCostUSD == nil || *v.JudgeCostUSD != 0 {
		t.Errorf("case 1: %+v", v)
	}
	if v := verdicts[2]; v.Status != store.VerdictJudgeError || !strings.Contains(v.Reason, "score") || v.JudgeCostUSD == nil || *v.JudgeCostUSD != 0 {
		t.Errorf("case 2: an out-of-range score should be a judge error: %+v", v)
	}
	if !strings.Contains(stdout, "1 judge error") || !strings.Contains(stdout, "route:local") {
		t.Errorf("stdout:\n%s", stdout)
	}

	// A route that is not configured cannot judge.
	code, _, stderr = s.replay("--baseline", "--judge", "--judge-model", "route:elsewhere")
	if code != exit.Usage || !strings.Contains(stderr, "elsewhere") {
		t.Errorf("an unknown route as judge: exit %d\n%s", code, stderr)
	}
}

// TC-257: `llmtap judge RUN_ID` judges the stored answers of a run that
// have no verdict. Interrupted after two verdicts, it judges only the
// other three the next time; another judge is refused; nothing is ever
// replayed again (AC14.6.2).
func TestJudgeCommandJudgesAStoredRun(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := captured(t, local, 5, "")
	serve(local, llamaA(), "A different answer this time.")
	if code, _, stderr := s.replay("--baseline"); code != exit.OK {
		t.Fatalf("replay: exit %d\n%s", code, stderr)
	}
	rig := &replayRig{t: t, state: s.state}
	target, results := rig.last()
	if len(results) != 5 || target.JudgeModel != "" {
		t.Fatalf("%d results, judge %q", len(results), target.JudgeModel)
	}
	answered := chats(local)
	args := func(more ...string) []string {
		return append([]string{"judge", target.ID, "--config", s.config, "--store", s.store, "--state-dir", s.state, "--judge-model", "route:local", "--concurrency", "1"}, more...)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var asked atomic.Int32
	local.Respond(func(req fakellm.Request) *fakellm.Response {
		if !isJudgeCall(req) {
			return nil
		}
		if asked.Add(1) == 3 {
			cancel()
			return &fakellm.Response{Delay: 3e9, Body: fakellm.OpenAIChat("too late")}
		}
		return chatVerdict("equivalent", "0.9", "Same meaning.")
	})
	var out, errb syncBuffer
	if code := Run(ctx, args(), &out, &errb, noEnv); code != exit.Runtime {
		t.Fatalf("interrupted judge: exit %d, want 3\n%s\n%s", code, out.String(), errb.String())
	}
	if n := len(rig.verdicts(target.ID)); n != 2 {
		t.Fatalf("%d verdicts after the interrupt, want 2", n)
	}
	if again, _ := rig.last(); again.ID != target.ID || again.JudgeModel != "route:local" || again.Status != store.RunIncomplete {
		t.Errorf("after the interrupt: run %s judged by %q, %s", again.ID, again.JudgeModel, again.Status)
	}

	local.Respond(func(req fakellm.Request) *fakellm.Response {
		if !isJudgeCall(req) {
			return nil
		}
		return chatVerdict("equivalent", "0.9", "Same meaning.")
	})
	before := len(judgeCalls(local))
	code, stdout, stderr := run(t, noEnv, args()...)
	if code != exit.OK {
		t.Fatalf("second judge: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if n := len(judgeCalls(local)) - before; n != 3 {
		t.Errorf("the second invocation made %d judge calls, want 3", n)
	}
	if n := len(rig.verdicts(target.ID)); n != 5 {
		t.Errorf("%d verdicts, want 5", n)
	}
	if done, _ := rig.last(); done.Status != store.RunComplete || !strings.Contains(stdout, "5 equivalent") {
		t.Errorf("run %s\n%s", done.Status, stdout)
	}
	// Nothing left: it says so, sends nothing and reports the run.
	before = len(judgeCalls(local))
	if code, stdout, _ := run(t, noEnv, args()...); code != exit.OK || len(judgeCalls(local)) != before || !strings.Contains(stdout, "nothing left to judge") {
		t.Errorf("a judged run: exit %d, %d more judge calls\n%s", code, len(judgeCalls(local))-before, stdout)
	}

	// One judge per run.
	code, _, stderr = run(t, noEnv, "judge", target.ID, "--config", s.config, "--store", s.store, "--state-dir", s.state, "--judge-model", "route:local/another")
	if code != exit.Usage || !strings.Contains(stderr, "route:local") || !strings.Contains(stderr, "judged by") {
		t.Errorf("another judge: exit %d\n%s", code, stderr)
	}
	if chats(local)-len(judgeCalls(local)) != answered-0 {
		t.Errorf("judging replayed something: %d answers asked for, was %d", chats(local)-len(judgeCalls(local)), answered)
	}

	// A run that does not exist.
	if code, _, stderr := run(t, noEnv, "judge", "20260101-000000-nosuch", "--config", s.config, "--store", s.store, "--state-dir", s.state); code != exit.Usage || !strings.Contains(stderr, "no run") {
		t.Errorf("no such run: exit %d\n%s", code, stderr)
	}
}

// TC-257, the rest: a dry run estimates and calls no judge; a cost cap
// stops the judging and leaves the run incomplete (exit 3); a regression
// found by the judge exits 1 (AC14.6.2).
func TestJudgeCommandDryRunCostCapAndGate(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := captured(t, local, 5, "")
	// The judge is priced: 12 prompt and 6 completion tokens a call, at
	// $1 a token, is $18 a call.
	config := writeConfig(t, llamaConfig(local, "pricing:\n  judge-m: {input: 1000000, output: 1000000}\n"))
	serve(local, llamaA(), "A different answer this time.")
	rig := &replayRig{t: t, state: s.state}
	replayed := func() store.Run {
		t.Helper()
		if code, _, stderr := s.replay("--model", "another-model"); code != exit.OK {
			t.Fatalf("replay: exit %d\n%s", code, stderr)
		}
		run, _ := rig.last()
		return run
	}
	judgeRun := func(id string, more ...string) (int, string, string) {
		return run(t, noEnv, append([]string{"judge", id, "--config", config, "--store", s.store, "--state-dir", s.state, "--judge-model", "route:local/judge-m", "--concurrency", "1"}, more...)...)
	}
	var regress atomic.Bool
	local.Respond(func(req fakellm.Request) *fakellm.Response {
		switch {
		case !isJudgeCall(req):
			return nil
		case regress.Load() && strings.Contains(judgePrompt(t, req), "question number 4"):
			return chatVerdict("regressed", "0.2", "Drops the answer.")
		}
		return chatVerdict("equivalent", "0.9", "Same meaning.")
	})

	first := replayed()
	code, stdout, stderr := judgeRun(first.ID, "--dry-run")
	if code != exit.OK || len(judgeCalls(local)) != 0 {
		t.Fatalf("dry run: exit %d, %d judge calls\n%s\n%s", code, len(judgeCalls(local)), stdout, stderr)
	}
	for _, want := range []string{"5 answers", "route:local/judge-m", "estimated judge cost", "nothing was sent"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("dry run lacks %q:\n%s", want, stdout)
		}
	}
	if again, _ := rig.last(); again.JudgeModel != "" || len(rig.verdicts(first.ID)) != 0 {
		t.Errorf("the dry run left a mark: judge %q", again.JudgeModel)
	}

	// $18 a call: the second verdict reaches a cap of $30.
	code, stdout, stderr = judgeRun(first.ID, "--max-cost", "30")
	if code != exit.Runtime || !strings.Contains(stderr, "cost cap") {
		t.Fatalf("cost cap: exit %d, want 3\n%s\n%s", code, stdout, stderr)
	}
	if capped, _ := rig.last(); capped.Status != store.RunIncomplete || len(rig.verdicts(first.ID)) != 2 {
		t.Errorf("after the cap: run %s with %d verdicts, want incomplete with 2", capped.Status, len(rig.verdicts(first.ID)))
	}
	// Without the cap it judges the other three and the run is complete.
	if code, stdout, stderr := judgeRun(first.ID); code != exit.OK || len(rig.verdicts(first.ID)) != 5 || !strings.Contains(stdout, "5 equivalent") {
		t.Errorf("after the cap, the rest: exit %d\n%s\n%s", code, stdout, stderr)
	}

	// A regression found by the judge exits 1, unless the gate allows it:
	// the gate flags are the ones replay takes.
	regress.Store(true)
	second := replayed()
	code, stdout, stderr = judgeRun(second.ID)
	if code != exit.Regression || !strings.Contains(stdout, "1 regressed") || !strings.Contains(stdout, "Drops the answer.") {
		t.Fatalf("regression: exit %d, want 1\n%s\n%s", code, stdout, stderr)
	}
	third := replayed()
	if code, stdout, stderr := judgeRun(third.ID, "--max-regressions", "1"); code != exit.OK {
		t.Errorf("one regression allowed: exit %d\n%s\n%s", code, stdout, stderr)
	}
}

// TC-258, end to end: before the first judge call the largest judge
// prompt is compared with the context size the judge's server reports.
// A prompt that cannot fit is refused (exit 2) with both numbers and
// nothing is sent; with judge.budget_tokens the budgets are scaled down
// and judging starts (AC14.6.3).
func TestJudgeContextPreflightRefusesBeforeAnythingIsSent(t *testing.T) {
	local := fakellm.New(t)
	serving := llamaA()
	serving.Context = 4096
	local.ServeLlama(serving)
	s := recordLlama(t, local, "")
	s.ask(strings.Repeat("a long question about parcels ", 1200)) // about 9,000 tokens at four bytes each
	s.stop()
	serve(local, serving, "A different answer this time.")
	local.Respond(func(req fakellm.Request) *fakellm.Response {
		if !isJudgeCall(req) {
			return nil
		}
		return chatVerdict("equivalent", "0.9", "Same meaning.")
	})
	before := chats(local)
	code, stdout, stderr := s.replay("--baseline", "--judge", "--judge-model", "route:local")
	if code != exit.Usage || !strings.Contains(stderr, "4096") || !strings.Contains(stderr, "judge.budget_tokens") {
		t.Fatalf("a judge prompt past the context: exit %d, want 2\n%s\n%s", code, stdout, stderr)
	}
	if chats(local) != before {
		t.Errorf("%d requests were sent before the refusal", chats(local)-before)
	}
	if runs, _ := (&replayRig{t: t, state: s.state}).runs(); len(runs) != 0 {
		t.Errorf("the refusal left %d runs behind", len(runs))
	}

	budgeted := writeConfig(t, llamaConfig(local, "judge:\n  budget_tokens: 3000\n"))
	code, stdout, stderr = run(t, noEnv, "replay", "--config", budgeted, "--store", s.store, "--state-dir", s.state, "--baseline", "--judge", "--judge-model", "route:local")
	if code != exit.OK || len(judgeCalls(local)) != 1 {
		t.Fatalf("with a budget: exit %d, %d judge calls\n%s\n%s", code, len(judgeCalls(local)), stdout, stderr)
	}
	if n := judge.Tokens(judgePrompt(t, judgeCalls(local)[0])); n > 4096-judge.VerdictRoom {
		t.Errorf("the judge prompt sent is %d tokens", n)
	}
}

// TC-259: judge-check records its result in the run store, keyed by the
// judge's identity and the prompt version. A run with a route judge says
// what the last check of that identity found, or that it was never
// measured; --strict-judge refuses a judge that was never checked or
// that agreed on fewer pairs than judge.min_agreement (AC14.6.4).
func TestJudgeCheckRecordAndStrictJudge(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := captured(t, local, 2, "")

	// The judge is wrong about the first three pairs it is asked about
	// and right about the rest: 11 of 14.
	pairs := judge.Calibration()
	var mu sync.Mutex
	wrong := map[string]bool{}
	local.Respond(func(req fakellm.Request) *fakellm.Response {
		if !isJudgeCall(req) {
			return nil
		}
		prompt := judgePrompt(t, req)
		for _, p := range pairs {
			in := p.Input()
			if !strings.Contains(prompt, judge.RenderOutput(in.New)) || !strings.Contains(prompt, judge.RenderOutput(in.Original)) {
				continue
			}
			mu.Lock()
			if _, seen := wrong[p.ID]; !seen {
				wrong[p.ID] = len(wrong) < 3
			}
			flip := wrong[p.ID]
			mu.Unlock()
			if (p.Label == judge.Regressed) != flip {
				return chatVerdict("regressed", "0.2", "Worse.")
			}
			return chatVerdict("equivalent", "0.9", "Same meaning.")
		}
		return chatVerdict("equivalent", "0.9", "Same meaning.") // a replayed case
	})
	check := func() (int, string, string) {
		return run(t, noEnv, "judge-check", "--config", s.config, "--state-dir", s.state, "--judge-model", "route:local")
	}
	code, stdout, stderr := check()
	if code != exit.OK || !strings.Contains(stdout, "Agreement: 11 of 14") {
		t.Fatalf("judge-check: exit %d\n%s\n%s", code, stdout, stderr)
	}
	rs, err := store.OpenRuns(context.Background(), s.state+"/runs.db", store.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	identity := "route:local serving " + "qwen3.5-4b"
	list, err := rs.Calibrations(context.Background())
	_ = rs.Close()
	if err != nil || len(list) != 1 {
		t.Fatalf("%d calibrations, %v", len(list), err)
	}
	kept := list[0]
	if kept.Kind != store.CalibrationJudgeCheck || !strings.HasPrefix(kept.JudgeIdentity, identity) || !strings.Contains(kept.JudgeIdentity, "q4.gguf") ||
		kept.JudgePromptHash != judge.PromptHash() || kept.LabelsSHA256 != judge.CalibrationSHA256() || kept.N != 14 || kept.Agreement != 11 {
		t.Errorf("the record: %+v", kept)
	}

	serve(local, llamaA(), "A different answer this time.")
	judged := func(config string, more ...string) (int, string, string) {
		return run(t, noEnv, append([]string{"replay", "--config", config, "--store", s.store, "--state-dir", s.state, "--baseline", "--judge", "--judge-model", "route:local"}, more...)...)
	}
	code, stdout, stderr = judged(s.config)
	if code != exit.OK || !strings.Contains(stdout, "11/14") {
		t.Errorf("a run with a measured judge: exit %d\n%s\n%s", code, stdout, stderr)
	}
	rig := &replayRig{t: t, state: s.state}
	measured, _ := rig.last()
	// The report rendered later says the same.
	if code, later, _ := run(t, noEnv, "report", measured.ID, "--config", s.config, "--store", s.store, "--state-dir", s.state); code != exit.OK || !strings.Contains(later, "11/14") {
		t.Errorf("report: exit %d\n%s", code, later)
	}
	sent := chats(local)
	code, _, stderr = judged(s.config, "--strict-judge")
	if code != exit.Usage || !strings.Contains(stderr, "11") || !strings.Contains(stderr, "12") || !strings.Contains(stderr, "judge.min_agreement") || chats(local) != sent {
		t.Errorf("--strict-judge with 11 of 14: exit %d, %d requests sent\n%s", code, chats(local)-sent, stderr)
	}

	// Another model behind the same route is another judge: never measured.
	serve(local, llamaB(), "A different answer this time.")
	code, stdout, stderr = run(t, noEnv, "replay", "--config", s.config, "--store", s.store, "--state-dir", s.state, "--expect-served", "q8.gguf", "--judge", "--judge-model", "route:local")
	if code == exit.Usage || !strings.Contains(stdout, "never measured") {
		t.Errorf("a run with an unmeasured judge: exit %d\n%s\n%s", code, stdout, stderr)
	}
	sent = chats(local)
	code, _, stderr = run(t, noEnv, "replay", "--config", s.config, "--store", s.store, "--state-dir", s.state, "--expect-served", "q8.gguf", "--judge", "--judge-model", "route:local", "--strict-judge")
	if code != exit.Usage || !strings.Contains(stderr, "never measured") || chats(local) != sent {
		t.Errorf("--strict-judge with an unmeasured judge: exit %d\n%s", code, stderr)
	}

	// The threshold is judge.min_agreement. With 11 required, the measured
	// judge passes --strict-judge when it is not also the model under
	// test: the answers of a run replayed against q8 are judged by q4.
	serve(local, llamaB(), "Another answer again.")
	if code, _, stderr := run(t, noEnv, "replay", "--config", s.config, "--store", s.store, "--state-dir", s.state, "--expect-served", "q8.gguf"); code != exit.OK {
		t.Fatalf("replay against q8: exit %d\n%s", code, stderr)
	}
	unjudged, _ := rig.last()
	serve(local, llamaA(), "A different answer this time.")
	lenient := writeConfig(t, llamaConfig(local, "judge:\n  min_agreement: 11\n"))
	judgeRun := func(config string) (int, string, string) {
		return run(t, noEnv, "judge", unjudged.ID, "--config", config, "--store", s.store, "--state-dir", s.state, "--judge-model", "route:local", "--strict-judge")
	}
	if code, _, stderr := judgeRun(s.config); code != exit.Usage || !strings.Contains(stderr, "judge.min_agreement") {
		t.Errorf("judge --strict-judge at the default threshold: exit %d\n%s", code, stderr)
	}
	if code, stdout, stderr := judgeRun(lenient); code != exit.OK || !strings.Contains(stdout, "11/14") || len(rig.verdicts(unjudged.ID)) != 2 {
		t.Errorf("judge --strict-judge with 11 required: exit %d\n%s\n%s", code, stdout, stderr)
	}
}
