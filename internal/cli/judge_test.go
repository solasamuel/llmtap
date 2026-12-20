package cli

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/store"
)

func isJudgeCall(req fakellm.Request) bool {
	return strings.Contains(string(req.Body), `"output_config"`) || strings.Contains(string(req.Body), `"response_format"`)
}

func verdictReply(outcome, score, reason string) *fakellm.Response {
	return &fakellm.Response{Body: fakellm.AnthropicMessage(`{"outcome":"` + outcome + `","score":` + score + `,"reason":"` + reason + `"}`)}
}

// scriptJudge makes the fake answer replayed requests with new text and
// judge calls with a verdict chosen by what the prompt contains.
func (r *replayRig) scriptJudge(regress ...string) { r.up.Respond(judgeScript(regress...)) }

func judgeScript(regress ...string) func(fakellm.Request) *fakellm.Response {
	return func(req fakellm.Request) *fakellm.Response {
		if !isJudgeCall(req) {
			if req.Path == "/v1/chat/completions" {
				return &fakellm.Response{Body: fakellm.OpenAIChat("A new answer.")}
			}
			return &fakellm.Response{Body: fakellm.AnthropicMessage("A new answer.")}
		}
		for _, marker := range regress {
			if strings.Contains(string(req.Body), marker) {
				return verdictReply("regressed", "0.15", "Does not say where the parcel is.")
			}
		}
		return verdictReply("equivalent", "0.9", "Same meaning.")
	}
}

func (r *replayRig) calls() (replays, judgeCalls []fakellm.Request) {
	for _, req := range r.up.Requests() {
		if isJudgeCall(req) {
			judgeCalls = append(judgeCalls, req)
		} else {
			replays = append(replays, req)
		}
	}
	return replays, judgeCalls
}

func (r *replayRig) verdicts(runID string) map[int64]store.Verdict {
	r.t.Helper()
	rs, err := store.OpenRuns(context.Background(), r.state+"/runs.db", store.ReadOnly)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = rs.Close() }()
	list, err := rs.Verdicts(context.Background(), runID)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[int64]store.Verdict{}
	for _, v := range list {
		out[v.CaseID] = v
	}
	return out
}

// TC-115 and TC-105: a judged replay with one regression says which case,
// how badly and why, exits 1, and records the judge it used (AC7.3.4,
// AC7.1.4).
func TestJudgedReplayShowsReasonsAndExits1(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge("Where is my parcel?")
	code, stdout, stderr := r.run("--model", "claude-opus-5-5", "--judge", "--filter", "provider=anthropic")
	if code != exit.Regression {
		t.Fatalf("exit %d, want 1\n%s\n%s", code, stdout, stderr)
	}
	replays, judged := r.calls()
	if len(replays) != 3 || len(judged) != 3 {
		t.Fatalf("%d replays and %d judge calls", len(replays), len(judged))
	}
	// The default judge: the current Haiku, which is not the model under test.
	for _, req := range judged {
		if !strings.Contains(string(req.Body), `"model":"claude-haiku-5-5"`) || req.Header.Get("X-Api-Key") != replayAnthropicKey {
			t.Errorf("judge call: %s", req.Body)
		}
	}
	for _, want := range []string{
		"2 equivalent", "0 improved", "1 regressed", "0 judge errors",
		"anthropic:claude-haiku-5-5",
		"Regressed:",
		"case 1", "0.15", "Does not say where the parcel is.",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "Not judged") || strings.Contains(stdout, "Same meaning.") {
		t.Errorf("stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "1 of 3") || !strings.Contains(stderr, "regressed") || strings.Contains(stderr, "Usage:") {
		t.Errorf("stderr:\n%s", stderr)
	}
	run, _ := r.last()
	if run.JudgeModel != "anthropic:claude-haiku-5-5" || run.JudgePromptHash != judge.PromptHash() || run.Totals.Regressed != 1 || run.Totals.Equivalent != 2 || run.Totals.JudgeCostUSD <= 0 {
		t.Errorf("run: %+v", run)
	}
	v := r.verdicts(run.ID)
	if len(v) != 3 || v[1].Outcome != store.OutcomeRegressed || v[1].Reason != "Does not say where the parcel is." || v[2].Outcome != store.OutcomeEquivalent {
		t.Errorf("verdicts: %+v", v)
	}

	// No regression: exit 0, and the cost line counts the judge.
	r.scriptJudge()
	code, stdout, _ = r.run("--model", "claude-opus-5-5", "--judge", "--ids", "1,2")
	if code != exit.OK || !strings.Contains(stdout, "2 equivalent") || !strings.Contains(stdout, ", judge ") || strings.Contains(stdout, "Regressed:") {
		t.Errorf("clean run: exit %d\n%s", code, stdout)
	}
	// The judge never marks its own model's homework by default.
	r.up = fakellm.New(t)
	r.scriptJudge()
	r.run("--model", "claude-haiku-5-5", "--judge", "--ids", "1")
	if _, judged := r.calls(); len(judged) != 1 || !strings.Contains(string(judged[0].Body), `"model":"claude-sonnet-5-5"`) {
		t.Errorf("judge of a Haiku replay: %d calls", len(judged))
	}
}

// TC-111: the judge and the model under test being the same model is
// allowed with a warning, and refused under --strict-judge (AC7.3.1).
func TestSameModelWarningAndStrictMode(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge()
	code, stdout, stderr := r.run("--model", "claude-x", "--judge", "--judge-model", "anthropic:claude-x", "--ids", "1,2")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	for name, text := range map[string]string{"stderr": stderr, "stdout": stdout} {
		if !strings.Contains(text, "claude-x") || !strings.Contains(strings.ToLower(text), "same model") {
			t.Errorf("%s has no same-model warning:\n%s", name, text)
		}
	}
	sent := len(r.up.Requests())
	code, _, stderr = r.run("--model", "claude-x", "--judge", "--judge-model", "anthropic:claude-x", "--strict-judge", "--ids", "1,2")
	if code != exit.Usage || !strings.Contains(stderr, "--strict-judge") || len(r.up.Requests()) != sent {
		t.Errorf("strict: exit %d, %d new requests\n%s", code, len(r.up.Requests())-sent, stderr)
	}
	// A baseline replay: the captured model is the model under test.
	code, _, stderr = r.run("--baseline", "--judge", "--judge-model", "claude-b", "--strict-judge", "--ids", "1,2")
	if code != exit.Usage || !strings.Contains(stderr, "1 of the 2") {
		t.Errorf("baseline strict: exit %d\n%s", code, stderr)
	}
	// Different models: no warning, strict or not.
	code, stdout, stderr = r.run("--model", "claude-x", "--judge", "--judge-model", "claude-y", "--strict-judge", "--ids", "1")
	if code != exit.OK || strings.Contains(strings.ToLower(stdout+stderr), "same model") {
		t.Errorf("different models: exit %d\n%s\n%s", code, stdout, stderr)
	}
}

func TestJudgeSettingsAreChecked(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge()
	for name, args := range map[string][]string{
		"unknown provider":       {"--judge", "--judge-model", "llama3"},
		"strict without a judge": {"--strict-judge"},
	} {
		if code, _, stderr := r.run(append([]string{"--baseline", "--ids", "1"}, args...)...); code != exit.Usage {
			t.Errorf("%s: exit %d\n%s", name, code, stderr)
		}
	}
	// The judge needs its own provider's key, even if no case does.
	delete(r.env, "ANTHROPIC_API_KEY")
	code, _, stderr := r.run("--baseline", "--judge", "--filter", "provider=openai")
	if code != exit.Usage || !strings.Contains(stderr, "ANTHROPIC_API_KEY") || !strings.Contains(stderr, "judge") || !strings.Contains(stderr, "--judge-model") {
		t.Errorf("judge key: exit %d\n%s", code, stderr)
	}
	r.nothingSent("refused judge settings")

	// An OpenAI judge works with the OpenAI key alone, and from the config.
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if isJudgeCall(req) {
			return &fakellm.Response{Body: fakellm.OpenAIChat(`{"outcome":"equivalent","score":1,"reason":"Same."}`)}
		}
		return &fakellm.Response{Body: fakellm.OpenAIChat("A new answer.")}
	})
	r.env["LLMTAP_JUDGE_MODEL"] = "gpt-4o-mini"
	code, stdout, stderr := r.run("--baseline", "--judge", "--filter", "provider=openai")
	_, judged := r.calls()
	if code != exit.OK || len(judged) != 1 || judged[0].Path != "/v1/chat/completions" || !strings.Contains(string(judged[0].Body), `"temperature":0`) || !strings.Contains(stdout, "openai:gpt-4o-mini") {
		t.Errorf("openai judge: exit %d, %d judge calls\n%s\n%s", code, len(judged), stdout, stderr)
	}
	// A cost cap needs a price for the judge too.
	code, _, stderr = r.run("--baseline", "--judge", "--filter", "provider=openai", "--max-cost", "1", "--config", writeConfig(t, "pricing:\n  gpt-a:\n    input: 1\n    output: 2\n"))
	if code != exit.Usage || !strings.Contains(stderr, "gpt-4o-mini") || !strings.Contains(stderr, "--allow-unknown-cost") {
		t.Errorf("unpriced judge under a cap: exit %d\n%s", code, stderr)
	}
}

// Judge errors make the run untrustworthy (exit 3); a regression found
// all the same wins (exit 1), and the errors are still shown.
func TestJudgeErrorsAndExitCodes(t *testing.T) {
	r := newReplayRig(t)
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		switch {
		case !isJudgeCall(req):
			return &fakellm.Response{Body: fakellm.AnthropicMessage("A new answer.")}
		case strings.Contains(string(req.Body), "Cancel order 7"):
			return &fakellm.Response{Body: fakellm.AnthropicMessage("I cannot decide.")}
		case strings.Contains(string(req.Body), "Say hi"):
			return verdictReply("regressed", "0.9", "Slightly less friendly.")
		}
		return verdictReply("equivalent", "1", "Same.")
	})
	code, stdout, stderr := r.run("--model", "claude-opus-5-5", "--judge", "--ids", "1,2")
	if code != exit.Runtime || !strings.Contains(stdout, "1 judge error") || !strings.Contains(stdout, "Judge errors:") || !strings.Contains(stdout, "case 2") ||
		!strings.Contains(stderr, "could not be judged") {
		t.Errorf("judge error: exit %d\n%s\n%s", code, stdout, stderr)
	}
	code, stdout, _ = r.run("--model", "claude-opus-5-5", "--judge", "--filter", "provider=anthropic")
	if code != exit.Regression || !strings.Contains(stdout, "1 regressed") || !strings.Contains(stdout, "1 judge error") {
		t.Errorf("regression and judge error: exit %d\n%s", code, stdout)
	}
	// A verdict that contradicts itself is shown as doubtful.
	if !strings.Contains(stdout, "inconsistent") {
		t.Errorf("an inconsistent verdict is not marked:\n%s", stdout)
	}
}

// The dry run estimates the judge too (AC6.4.1).
func TestDryRunEstimatesTheJudge(t *testing.T) {
	r := newReplayRig(t)
	r.env = map[string]string{}
	code, stdout, stderr := r.run("--dry-run", "--model", "claude-opus-5-5", "--judge")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, want := range []string{"estimated judge cost: up to $", "anthropic:claude-haiku-5-5", "4 calls"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	_, stdout, _ = r.run("--dry-run", "--baseline", "--judge", "--judge-model", "openai:my-judge")
	if !strings.Contains(stdout, "estimated judge cost: unknown") || !strings.Contains(stdout, "my-judge") {
		t.Errorf("unpriced judge:\n%s", stdout)
	}
	_, stdout, _ = r.run("--dry-run", "--baseline")
	if !strings.Contains(stdout, "no judging") {
		t.Errorf("without --judge:\n%s", stdout)
	}
	r.nothingSent("dry run")
}

// AC6.5.1 in full: resume skips cases with an answer and a verdict,
// judges answers that have none, and replays the rest.
func TestResumeWithAJudge(t *testing.T) {
	r := newReplayRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var judgeCalls atomic.Int32
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if !isJudgeCall(req) {
			return &fakellm.Response{Body: fakellm.AnthropicMessage("A new answer.")}
		}
		if judgeCalls.Add(1) == 2 {
			cancel()
			return &fakellm.Response{Delay: 3e9, Body: fakellm.AnthropicMessage("late")}
		}
		return verdictReply("equivalent", "1", "Same.")
	})
	var out, errb syncBuffer
	args := r.args("--model", "claude-opus-5-5", "--judge", "--judge-model", "claude-sonnet-5-5", "--concurrency", "1", "--filter", "provider=anthropic")
	if code := Run(ctx, args, &out, &errb, envOf(r.env)); code != exit.Runtime {
		t.Fatalf("exit %d\n%s", code, errb.String())
	}
	first, results := r.last()
	if len(results) != 2 || len(r.verdicts(first.ID)) != 1 || first.Status != store.RunIncomplete {
		t.Fatalf("setup: %d results, %d verdicts, %s", len(results), len(r.verdicts(first.ID)), first.Status)
	}

	r.up = fakellm.New(t)
	r.scriptJudge()
	code, stdout, stderr := r.run("--resume", first.ID)
	if code != exit.OK {
		t.Fatalf("resume: exit %d\n%s\n%s", code, stdout, stderr)
	}
	replays, judged := r.calls()
	if len(replays) != 1 || len(judged) != 2 {
		t.Errorf("resume sent %d replays and %d judge calls; want 1 (case 4) and 2 (cases 2 and 4)", len(replays), len(judged))
	}
	for _, req := range judged {
		if !strings.Contains(string(req.Body), `"model":"claude-sonnet-5-5"`) {
			t.Errorf("the resumed run changed judge: %s", req.Body)
		}
	}
	run, _ := r.last()
	if run.Status != store.RunComplete || run.Totals.Equivalent != 3 || len(r.verdicts(run.ID)) != 3 {
		t.Errorf("after resume: %+v", run)
	}
	// A resumed run keeps its judge: another one is refused.
	if code, _, stderr := r.run("--resume", first.ID, "--judge-model", "claude-haiku-5-5"); code != exit.Usage || !strings.Contains(stderr, "claude-sonnet-5-5") {
		t.Errorf("another judge on resume: exit %d\n%s", code, stderr)
	}

	// A run made without a judge can be judged afterwards, from its
	// stored answers: no case is replayed.
	r.up = fakellm.New(t)
	r.scriptJudge("Cancel order 7")
	if code, _, _ := r.run("--model", "claude-opus-5-5", "--ids", "1,2"); code != exit.OK {
		t.Fatal("setup")
	}
	plain, _ := r.last()
	code, stdout, _ = r.run("--resume", plain.ID, "--judge")
	replays, judged = r.calls()
	if code != exit.Regression || len(replays) != 2 || len(judged) != 2 || !strings.Contains(stdout, "1 regressed") {
		t.Errorf("judging afterwards: exit %d, %d replays in all, %d judge calls\n%s", code, len(replays), len(judged), stdout)
	}
	if run, _ := r.last(); run.JudgeModel != "anthropic:claude-haiku-5-5" || run.JudgePromptHash != judge.PromptHash() {
		t.Errorf("run after judging: %+v", run)
	}
}
