package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
)

// AC8.3.1 and AC8.3.2: what the gate flags do to a run with one
// regression (score 0.15) among three cases.
func TestGateFlags(t *testing.T) {
	for _, c := range []struct {
		flags []string
		code  int
		gate  string
	}{
		{nil, exit.Regression, "Gate: failed, exit 1: 1 of 3 judged cases regressed"},
		{[]string{"--fail-on", "regressed"}, exit.Regression, "Gate: failed"},
		{[]string{"--fail-on", "none"}, exit.OK, "Gate: passed"},
		{[]string{"--max-regressions", "1"}, exit.OK, "Gate: passed"},
		{[]string{"--max-regressions", "1", "--min-score", "0.5"}, exit.Regression, "the lowest score is 0.15, below --min-score 0.50"},
		{[]string{"--max-regressions", "1", "--min-score", "0.1"}, exit.OK, "Gate: passed"},
	} {
		r := newReplayRig(t)
		r.scriptJudge("Where is my parcel?")
		args := append([]string{"--model", "claude-opus-5-5", "--judge", "--filter", "provider=anthropic"}, c.flags...)
		code, stdout, stderr := r.run(args...)
		if code != c.code || !strings.Contains(stdout, c.gate) {
			t.Errorf("%v: exit %d, want %d, and %q in:\n%s\n%s", c.flags, code, c.code, c.gate, stdout, stderr)
		}
		// The regression is reported whether or not it fails the gate.
		if !strings.Contains(stdout, "Regressed:") || !strings.Contains(stdout, "Does not say where the parcel is.") {
			t.Errorf("%v: the regression is not listed:\n%s", c.flags, stdout)
		}
	}
}

func TestGateFlagsAreChecked(t *testing.T) {
	r := newReplayRig(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--model", "m", "--judge", "--fail-on", "improved"}, "--fail-on"},
		{[]string{"--model", "m", "--judge", "--min-score", "2"}, "--min-score"},
		{[]string{"--model", "m", "--judge", "--max-regressions", "-1"}, "--max-regressions"},
		{[]string{"--model", "m", "--judge", "--max-errors", "-1"}, "--max-errors"},
		{[]string{"--model", "m", "--judge", "--fail-on", "none", "--min-score", "0.5"}, "cannot be combined"},
		{[]string{"--model", "m", "--min-score", "0.5"}, "needs --judge"},
		{[]string{"--model", "m", "--fail-on", "none"}, "needs --judge"},
		{[]string{"--baseline", "--judge", "--max-regressions", "2"}, "baseline"},
	} {
		code, _, stderr := r.run(c.args...)
		if code != exit.Usage || !strings.Contains(stderr, c.want) {
			t.Errorf("%v: exit %d, want 2 and %q:\n%s", c.args, code, c.want, stderr)
		}
	}
	r.nothingSent("a refused gate setting")
}

// TC-127 and AC8.3.3: errors alone exit 3 unless --max-errors allows
// them; with a regression as well, exit 1 wins and the errors are still
// reported.
func TestGateErrors(t *testing.T) {
	failing := func(r *replayRig, regress ...string) {
		judge := judgeScript(regress...)
		r.up.Respond(func(req fakellm.Request) *fakellm.Response {
			if !isJudgeCall(req) && strings.Contains(string(req.Body), "Say hi") {
				return &fakellm.Response{Status: 400, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no such model"}}`)}
			}
			return judge(req)
		})
	}
	args := []string{"--model", "claude-opus-5-5", "--judge", "--filter", "provider=anthropic"}

	r := newReplayRig(t)
	failing(r)
	code, stdout, stderr := r.run(args...)
	if code != exit.Runtime || !strings.Contains(stdout, "Gate: failed, exit 3: 1 of 3 cases could not be replayed") || !strings.Contains(stdout, "Failed cases:") {
		t.Errorf("errors only: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "1 of 3 cases could not be replayed") {
		t.Errorf("stderr:\n%s", stderr)
	}

	r = newReplayRig(t)
	failing(r)
	if code, stdout, _ := r.run(append(args, "--max-errors", "1")...); code != exit.OK || !strings.Contains(stdout, "Gate: passed") || !strings.Contains(stdout, "Failed cases:") {
		t.Errorf("--max-errors 1: exit %d\n%s", code, stdout)
	}

	r = newReplayRig(t)
	failing(r, "Where is my parcel?")
	code, stdout, stderr = r.run(args...)
	if code != exit.Regression || !strings.Contains(stdout, "Failed cases:") || !strings.Contains(stderr, "regressed") || !strings.Contains(stderr, "could not be replayed") {
		t.Errorf("regression and error: exit %d\n%s\n%s", code, stdout, stderr)
	}
}

// TC-128 and AC8.3.4: without a judge, replay collects the answers, says
// that nothing was judged, and exits 0.
func TestGateWithoutAJudge(t *testing.T) {
	r := newReplayRig(t)
	code, stdout, _ := r.run("--model", "m-next")
	if code != exit.OK || !strings.Contains(stdout, "Not judged") || !strings.Contains(stdout, "Gate: not applied: nothing was judged") {
		t.Errorf("exit %d\n%s", code, stdout)
	}
}

// The gate is applied again when a run is looked at again, with whatever
// policy is asked for then.
func TestReportAppliesTheGate(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge("Where is my parcel?")
	r.run("--model", "claude-opus-5-5", "--judge", "--filter", "provider=anthropic")
	if code, stdout, stderr := r.report(); code != exit.Regression || !strings.Contains(stdout, "Gate: failed, exit 1") || !strings.Contains(stderr, "regressed") {
		t.Errorf("report: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if code, stdout, _ := r.report("--fail-on", "none"); code != exit.OK || !strings.Contains(stdout, "Gate: passed") {
		t.Errorf("report --fail-on none: exit %d\n%s", code, stdout)
	}
	if code, _, stderr := r.report("--min-score", "7"); code != exit.Usage {
		t.Errorf("report --min-score 7: exit %d\n%s", code, stderr)
	}
	r.up.Respond(nil)
	r.run("--model", "m-next", "--ids", "1")
	if code, _, stderr := r.report("--min-score", "0.5"); code != exit.Usage || !strings.Contains(stderr, "not judged") {
		t.Errorf("gate flag on an unjudged run: exit %d\n%s", code, stderr)
	}
}

// TC-126: the scenario in the spec. 214 cases replayed against a new
// prompt; the judge finds 198 equivalent, 12 improved and 4 regressed.
func TestSpecScenario(t *testing.T) {
	r := newReplayRig(t)
	r.store = seedMany(t, 214)
	regressed := map[int]bool{83: true, 121: true, 150: true, 201: true}
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if !isJudgeCall(req) {
			return &fakellm.Response{Body: fakellm.AnthropicMessage("A new answer.")}
		}
		body := string(req.Body)
		for n := 1; n <= 214; n++ {
			if !strings.Contains(body, fmt.Sprintf("question %d?", n)) {
				continue
			}
			switch {
			case regressed[n]:
				return verdictReply("regressed", fmt.Sprintf("0.%d", 10+n%50), fmt.Sprintf("Drops the refund clause in %d.", n))
			case n <= 12:
				return verdictReply("improved", "1", "Clearer.")
			}
		}
		return verdictReply("equivalent", "0.95", "Same meaning.")
	})
	prompt := filepath.Join(t.TempDir(), "v2.md")
	if err := os.WriteFile(prompt, []byte("You are a careful assistant. Be brief."), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := r.run("--prompt", prompt, "--judge", "--concurrency", "8")
	if code != exit.Regression {
		t.Fatalf("exit %d, want 1\n%s\n%s", code, stdout, stderr)
	}
	for _, want := range []string{
		"214 cases: 214 replayed, 0 failed",
		"198 equivalent, 12 improved, 4 regressed, 0 judge errors",
		"Drops the refund clause in 83.", "Drops the refund clause in 121.", "Drops the refund clause in 150.", "Drops the refund clause in 201.",
		"Gate: failed, exit 1: 4 of 214 judged cases regressed",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}
