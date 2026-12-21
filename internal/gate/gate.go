// Package gate turns the figures of a run into an exit code. It is a pure
// function: no store, no clock, no flags, so that every row of its truth
// table can be tested and the same decision is reached when a run ends
// and when its report is looked at again.
package gate

import (
	"fmt"
	"strings"

	"github.com/solasamuel/llmtap/internal/exit"
)

// What a run may fail on.
const (
	FailOnRegressed = "regressed" // the default
	FailOnNone      = "none"      // report regressions, never exit 1
)

// Policy is what the user will tolerate.
type Policy struct {
	FailOn         string   `json:"fail_on"`
	MinScore       *float64 `json:"min_score,omitempty"` // fail when any verdict scores lower; nil: no floor
	MaxRegressions int      `json:"max_regressions"`     // regressed cases tolerated
	MaxErrors      int      `json:"max_errors"`          // replay errors and judge errors tolerated, together
}

// Default is the gate of a plain `replay --judge`: any regression fails,
// and so does any error.
func Default() Policy { return Policy{FailOn: FailOnRegressed} }

// Validate rejects a policy that cannot be meant.
func (p Policy) Validate() error {
	switch {
	case p.FailOn != FailOnRegressed && p.FailOn != FailOnNone:
		return fmt.Errorf("--fail-on: %q is not %s or %s", p.FailOn, FailOnRegressed, FailOnNone)
	case p.MaxRegressions < 0:
		return fmt.Errorf("--max-regressions: %d is negative", p.MaxRegressions)
	case p.MaxErrors < 0:
		return fmt.Errorf("--max-errors: %d is negative", p.MaxErrors)
	case p.MinScore != nil && (*p.MinScore < 0 || *p.MinScore > 1):
		return fmt.Errorf("--min-score: %v is not between 0 and 1", *p.MinScore)
	case p.FailOn == FailOnNone && (p.MinScore != nil || p.MaxRegressions != 0):
		return fmt.Errorf("--fail-on none turns the regression gate off and cannot be combined with --min-score or --max-regressions")
	}
	return nil
}

// Input is a run in the figures the gate needs.
type Input struct {
	Judged   bool // the run has a judge
	Baseline bool // nothing was changed: regressions are the judge's noise

	Cases        int
	Replayed     int
	ReplayErrors int
	NotAttempted int

	Verdicts    int      // valid verdicts
	Regressed   int      // of those
	LowestScore *float64 // over the valid verdicts; nil when there are none
	JudgeErrors int
	NotJudged   int

	Incomplete bool // the run stopped before it was done
}

// Decision is the gate's answer. Reasons says everything that is wrong,
// the cause of the exit code first; it is empty when the gate passes.
type Decision struct {
	Exit    int
	Reasons []string
	judged  bool
}

// Passed reports whether the run exits 0.
func (d Decision) Passed() bool { return d.Exit == exit.OK }

// Summary is the decision in one line.
func (d Decision) Summary() string {
	switch {
	case !d.Passed():
		return fmt.Sprintf("failed, exit %d: %s", d.Exit, strings.Join(d.Reasons, "; "))
	case !d.judged:
		return "not applied: nothing was judged"
	}
	return "passed"
}

// Evaluate applies a policy to a run.
//
//	exit 1  more regressions than allowed, or a score under the floor
//	exit 3  more errors than allowed, or the run is incomplete
//	exit 0  otherwise
//
// Exit 1 wins over exit 3: a regression that was found is real, whatever
// else could not be established. A baseline run never exits 1, because
// what it finds is noise and it exists to measure that.
func Evaluate(p Policy, in Input) Decision {
	d := Decision{judged: in.Judged}
	var regression, trouble []string

	if in.Judged && !in.Baseline && p.FailOn == FailOnRegressed {
		if in.Regressed > p.MaxRegressions {
			reason := fmt.Sprintf("%d of %d judged cases regressed", in.Regressed, in.Verdicts)
			if p.MaxRegressions > 0 {
				reason += fmt.Sprintf(" (%d allowed)", p.MaxRegressions)
			}
			regression = append(regression, reason)
		}
		if p.MinScore != nil && in.LowestScore != nil && *in.LowestScore < *p.MinScore {
			regression = append(regression, fmt.Sprintf("the lowest score is %.2f, below --min-score %.2f", *in.LowestScore, *p.MinScore))
		}
	}

	if errs := in.ReplayErrors + in.JudgeErrors; errs > p.MaxErrors {
		if in.ReplayErrors > 0 {
			trouble = append(trouble, fmt.Sprintf("%d of %d cases could not be replayed", in.ReplayErrors, in.Cases))
		}
		if in.JudgeErrors > 0 {
			trouble = append(trouble, fmt.Sprintf("%d of %d answers could not be judged", in.JudgeErrors, in.Replayed))
		}
		if p.MaxErrors > 0 {
			trouble = append(trouble, fmt.Sprintf("that is %d errors (%d allowed)", errs, p.MaxErrors))
		}
	}
	// An incomplete run is never excused: what is missing is not an
	// error that was looked at and tolerated, it is not known at all.
	if in.Incomplete {
		var missing []string
		if in.NotAttempted > 0 {
			missing = append(missing, fmt.Sprintf("%d of %d cases not attempted", in.NotAttempted, in.Cases))
		}
		if in.Judged && in.NotJudged > 0 {
			answers := "answers"
			if in.NotJudged == 1 {
				answers = "answer"
			}
			missing = append(missing, fmt.Sprintf("%d %s not judged", in.NotJudged, answers))
		}
		reason := "the run is incomplete"
		if len(missing) > 0 {
			reason += ": " + strings.Join(missing, ", ")
		}
		trouble = append(trouble, reason)
	}

	switch {
	case len(regression) > 0:
		d.Exit = exit.Regression
	case len(trouble) > 0:
		d.Exit = exit.Runtime
	}
	d.Reasons = append(d.Reasons, regression...)
	d.Reasons = append(d.Reasons, trouble...)
	return d
}
