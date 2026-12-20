package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/store"
)

// seedMany writes a golden store with n Anthropic cases, "question 1" to
// "question n", and returns its path.
func seedMany(t *testing.T, n int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cases.db")
	g, err := store.OpenGolden(context.Background(), path, store.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine(t)
	for i := range n {
		s := seed{provider: "anthropic", model: "claude-a", system: sysCareful, user: fmt.Sprintf("question %d?", i+1), reply: "An answer.", at: time.Now()}
		if _, err := g.SaveCase(context.Background(), s.redacted(t, e), store.SaveOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// TC-116: with nothing changed, the share of cases judged regressed is
// the noise floor of this judge on this traffic (AC7.4.1).
func TestBaselineReportsTheNoiseFloor(t *testing.T) {
	r := newReplayRig(t)
	r.store = seedMany(t, 20)
	r.scriptJudge("question 7?", "question 13?")
	code, stdout, stderr := r.run("--baseline", "--judge", "--judge-model", "claude-haiku-5-5")
	// A baseline measures; what it finds is not a failed gate.
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"18 equivalent, 0 improved, 2 regressed", "Noise floor: 10% (2 of 20", "nothing was changed"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	// A run that changes something has no noise floor to report, and its
	// regressions do fail the gate.
	code, stdout, _ = r.run("--model", "claude-opus-5-5", "--judge")
	if code != exit.Regression || strings.Contains(stdout, "Noise floor") {
		t.Errorf("changed run: exit %d\n%s", code, stdout)
	}
	// Nothing judged, nothing to divide by.
	_, stdout, _ = r.run("--baseline")
	if strings.Contains(stdout, "Noise floor") {
		t.Errorf("unjudged baseline:\n%s", stdout)
	}
}

// AC7.4.2 at the command.
func TestJudgeVotes(t *testing.T) {
	r := newReplayRig(t)
	n := 0
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if !isJudgeCall(req) {
			return &fakellm.Response{Body: fakellm.AnthropicMessage("A new answer.")}
		}
		n++
		if n == 1 {
			return verdictReply("regressed", "0.2", "Loses the detail.")
		}
		return verdictReply("equivalent", "0.9", "Same meaning.")
	})
	code, stdout, stderr := r.run("--model", "claude-opus-5-5", "--judge", "--judge-votes", "3", "--ids", "1")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if _, judged := r.calls(); len(judged) != 3 {
		t.Errorf("%d judge calls, want 3", len(judged))
	}
	run, _ := r.last()
	v := r.verdicts(run.ID)[1]
	if v.Outcome != store.OutcomeEquivalent || len(v.Votes) != 3 || v.Votes[0] != store.OutcomeRegressed || !strings.Contains(v.Reason, "2 of 3 votes") {
		t.Errorf("verdict: %+v", v)
	}
	// A split is shown even when the majority passed the case.
	for _, want := range []string{"Split votes:", "case 1", "regressed, equivalent, equivalent"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	// The estimate counts every vote; the setting also comes from the
	// environment.
	r.env["LLMTAP_JUDGE_VOTES"] = "5"
	_, stdout, _ = r.run("--dry-run", "--model", "claude-opus-5-5", "--judge")
	if !strings.Contains(stdout, "20 calls") {
		t.Errorf("dry run:\n%s", stdout)
	}
	delete(r.env, "LLMTAP_JUDGE_VOTES")
	for _, bad := range []string{"0", "-1", "two", "100"} {
		if code, _, _ := r.run("--baseline", "--judge", "--judge-votes", bad); code != exit.Usage {
			t.Errorf("--judge-votes %s: exit %d", bad, code)
		}
	}
}

// TC-118 at the command: llmtap judge-check.
func TestJudgeCheckCommand(t *testing.T) {
	pairs := judge.Calibration()
	up := fakellm.New(t)
	wrong := "detail-dropped"
	up.Respond(func(req fakellm.Request) *fakellm.Response {
		body := string(req.Body)
		for _, p := range pairs {
			if !strings.Contains(body, strings.ReplaceAll(strings.ReplaceAll(p.New, `"`, `\"`), "\n", `\n`)) || !strings.Contains(body, p.User) {
				continue
			}
			label := p.Label
			if p.ID == wrong {
				label = "improved"
			}
			score := "0.9"
			if label == "regressed" {
				score = "0.1"
			}
			return verdictReply(label, score, "scripted for "+p.ID)
		}
		return &fakellm.Response{Status: 500}
	})
	env := map[string]string{"ANTHROPIC_API_KEY": replayAnthropicKey}
	check := func(args ...string) (int, string, string) {
		return run(t, envOf(env), append([]string{"judge-check", "--replay-upstream", up.URL, "--state-dir", t.TempDir()}, args...)...)
	}
	code, stdout, stderr := check()
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	n := len(pairs)
	for _, want := range []string{
		fmt.Sprintf("Agreement: %d of %d", n-1, n),
		"anthropic:claude-haiku-5-5",
		"Disagreed:", wrong, "labelled regressed", "judged improved", "scripted for " + wrong,
		"The closing time was asked for and is gone.",
		"cost:",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, replayAnthropicKey) || strings.Contains(stderr, replayAnthropicKey) {
		t.Error("the key was printed")
	}
	for _, req := range up.Requests() {
		if !strings.Contains(string(req.Body), `"model":"claude-haiku-5-5"`) {
			t.Errorf("judge-check used another model: %s", req.Body)
		}
	}

	// Another judge, by flag.
	before := len(up.Requests())
	if code, stdout, _ := check("--judge-model", "claude-sonnet-5-5"); code != exit.OK || !strings.Contains(stdout, "anthropic:claude-sonnet-5-5") ||
		!strings.Contains(string(up.Requests()[before].Body), `"model":"claude-sonnet-5-5"`) {
		t.Errorf("--judge-model: exit %d\n%s", code, stdout)
	}
	// A judge that cannot be reached is a failed check, not a low score.
	up.Respond(func(fakellm.Request) *fakellm.Response { return &fakellm.Response{Status: 401} })
	code, stdout, stderr = check()
	if code != exit.Runtime || !strings.Contains(stdout, "no verdict") || !strings.Contains(stderr, "could not be judged") {
		t.Errorf("failing judge: exit %d\n%s\n%s", code, stdout, stderr)
	}
	// No key: refused before anything is sent.
	before = len(up.Requests())
	env = map[string]string{}
	if code, _, stderr := check(); code != exit.Usage || !strings.Contains(stderr, "ANTHROPIC_API_KEY") || len(up.Requests()) != before {
		t.Errorf("no key: exit %d\n%s", code, stderr)
	}
	if code, _, _ := check("--judge-model", "llama"); code != exit.Usage {
		t.Errorf("bad judge model: exit %d", code)
	}
}
