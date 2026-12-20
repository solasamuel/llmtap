package gate

import (
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
)

func score(v float64) *float64 { return &v }

// TC-125: the gate's truth table. Every row is one line of the table in
// the architecture document (AC8.3.1 to AC8.3.4).
func TestTruthTable(t *testing.T) {
	judged := Input{Judged: true, Cases: 10, Replayed: 10, Verdicts: 10, LowestScore: score(0.9)}
	with := func(change func(*Input)) Input {
		in := judged
		change(&in)
		return in
	}
	regressed := func(n int, lowest float64) Input {
		return with(func(in *Input) { in.Regressed, in.LowestScore = n, score(lowest) })
	}
	for _, c := range []struct {
		name   string
		policy Policy
		in     Input
		exit   int
		reason string // a fragment the reasons must contain; "" for none
	}{
		{"clean judged run", Default(), judged, exit.OK, ""},
		{"one regression", Default(), regressed(1, 0.2), exit.Regression, "1 of 10 judged cases regressed"},
		{"fail-on none ignores regressions", Policy{FailOn: FailOnNone}, regressed(4, 0.1), exit.OK, ""},
		{"regressions within the allowance", Policy{FailOn: FailOnRegressed, MaxRegressions: 2}, regressed(2, 0.2), exit.OK, ""},
		{"regressions over the allowance", Policy{FailOn: FailOnRegressed, MaxRegressions: 2}, regressed(3, 0.2), exit.Regression, "3 of 10 judged cases regressed (2 allowed)"},
		{"a score under the floor", Policy{FailOn: FailOnRegressed, MinScore: score(0.5), MaxRegressions: 5}, regressed(1, 0.3), exit.Regression, "lowest score is 0.30, below --min-score 0.50"},
		{"a score at the floor", Policy{FailOn: FailOnRegressed, MinScore: score(0.5)}, with(func(in *Input) { in.LowestScore = score(0.5) }), exit.OK, ""},
		{"a low score on a pass still fails the floor", Policy{FailOn: FailOnRegressed, MinScore: score(0.95)}, judged, exit.Regression, "below --min-score"},
		{"min-score with no verdicts", Policy{FailOn: FailOnRegressed, MinScore: score(0.5)}, with(func(in *Input) { in.Verdicts, in.LowestScore = 0, nil }), exit.OK, ""},

		{"a replay error", Default(), with(func(in *Input) { in.Replayed, in.ReplayErrors, in.Verdicts = 9, 1, 9 }), exit.Runtime, "1 of 10 cases could not be replayed"},
		{"a judge error", Default(), with(func(in *Input) { in.JudgeErrors, in.Verdicts = 1, 9 }), exit.Runtime, "1 of 10 answers could not be judged"},
		{"errors within the allowance", Policy{FailOn: FailOnRegressed, MaxErrors: 2}, with(func(in *Input) { in.Replayed, in.ReplayErrors, in.JudgeErrors, in.Verdicts = 9, 1, 1, 8 }), exit.OK, ""},
		{"errors over the allowance", Policy{FailOn: FailOnRegressed, MaxErrors: 1}, with(func(in *Input) { in.Replayed, in.ReplayErrors, in.JudgeErrors, in.Verdicts = 9, 1, 1, 8 }), exit.Runtime, "2 errors (1 allowed)"},
		{"regression and error: 1 wins, both said", Default(), with(func(in *Input) { in.Regressed, in.JudgeErrors, in.Verdicts = 1, 1, 9 }), exit.Regression, "could not be judged"},
		{"fail-on none still fails on errors", Policy{FailOn: FailOnNone}, with(func(in *Input) { in.JudgeErrors = 1 }), exit.Runtime, "could not be judged"},

		{"incomplete: cases not attempted", Default(), with(func(in *Input) { in.Incomplete, in.Replayed, in.NotAttempted, in.Verdicts = true, 6, 4, 6 }), exit.Runtime, "4 of 10 cases were not attempted"},
		{"incomplete is not excused by max-errors", Policy{FailOn: FailOnRegressed, MaxErrors: 100}, with(func(in *Input) { in.Incomplete, in.NotJudged, in.Verdicts = true, 3, 7 }), exit.Runtime, "3 answers were not judged"},
		{"incomplete with a regression: 1 wins", Default(), with(func(in *Input) {
			in.Incomplete, in.NotAttempted, in.Replayed, in.Verdicts, in.Regressed = true, 4, 6, 6, 1
		}), exit.Regression, "not attempted"},

		{"no judge: answers collected", Default(), Input{Cases: 10, Replayed: 10, NotJudged: 10}, exit.OK, ""},
		{"no judge: replay errors", Default(), Input{Cases: 10, Replayed: 8, ReplayErrors: 2, NotJudged: 8}, exit.Runtime, "2 of 10 cases could not be replayed"},
		{"no judge: incomplete", Default(), Input{Cases: 10, Replayed: 5, NotAttempted: 5, NotJudged: 5, Incomplete: true}, exit.Runtime, "not attempted"},

		{"baseline: regressions are noise", Default(), with(func(in *Input) { in.Baseline, in.Regressed, in.LowestScore = true, 3, score(0.1) }), exit.OK, ""},
		{"baseline: errors still count", Default(), with(func(in *Input) { in.Baseline, in.Regressed, in.JudgeErrors = true, 3, 1 }), exit.Runtime, "could not be judged"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := Evaluate(c.policy, c.in)
			if d.Exit != c.exit {
				t.Errorf("exit %d, want %d (reasons %q)", d.Exit, c.exit, d.Reasons)
			}
			all := strings.Join(d.Reasons, "; ")
			if c.reason == "" && c.exit == exit.OK && len(d.Reasons) != 0 {
				t.Errorf("a passing gate gives reasons: %q", d.Reasons)
			}
			if !strings.Contains(all, c.reason) {
				t.Errorf("reasons %q lack %q", all, c.reason)
			}
			if d.Passed() != (c.exit == exit.OK) {
				t.Errorf("Passed() = %v at exit %d", d.Passed(), d.Exit)
			}
		})
	}
}

// When exit 1 wins over exit 3, the regression is named first.
func TestRegressionIsNamedFirst(t *testing.T) {
	d := Evaluate(Default(), Input{Judged: true, Cases: 10, Replayed: 9, ReplayErrors: 1, Verdicts: 9, Regressed: 2, LowestScore: score(0.1)})
	if len(d.Reasons) != 2 || !strings.Contains(d.Reasons[0], "regressed") || !strings.Contains(d.Reasons[1], "replayed") {
		t.Errorf("reasons: %q", d.Reasons)
	}
}

func TestPolicyValidate(t *testing.T) {
	for name, p := range map[string]Policy{
		"unknown fail-on":        {FailOn: "improved"},
		"empty fail-on":          {},
		"negative regressions":   {FailOn: FailOnRegressed, MaxRegressions: -1},
		"negative errors":        {FailOn: FailOnRegressed, MaxErrors: -1},
		"score over one":         {FailOn: FailOnRegressed, MinScore: score(1.5)},
		"score under zero":       {FailOn: FailOnRegressed, MinScore: score(-0.1)},
		"none with a floor":      {FailOn: FailOnNone, MinScore: score(0.5)},
		"none with an allowance": {FailOn: FailOnNone, MaxRegressions: 2},
	} {
		if err := p.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, p := range map[string]Policy{
		"default":   Default(),
		"none":      {FailOn: FailOnNone, MaxErrors: 3},
		"with both": {FailOn: FailOnRegressed, MinScore: score(0), MaxRegressions: 4, MaxErrors: 2},
	} {
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSummary(t *testing.T) {
	pass := Evaluate(Default(), Input{Judged: true, Cases: 3, Replayed: 3, Verdicts: 3})
	if got := pass.Summary(); got != "passed" {
		t.Errorf("summary = %q", got)
	}
	fail := Evaluate(Default(), Input{Judged: true, Cases: 3, Replayed: 3, Verdicts: 3, Regressed: 1})
	if got := fail.Summary(); got != "failed, exit 1: 1 of 3 judged cases regressed" {
		t.Errorf("summary = %q", got)
	}
	none := Evaluate(Default(), Input{Cases: 3, Replayed: 3, NotJudged: 3})
	if got := none.Summary(); got != "not applied: nothing was judged" {
		t.Errorf("summary = %q", got)
	}
}
