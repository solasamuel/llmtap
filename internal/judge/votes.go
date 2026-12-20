package judge

import (
	"context"
	"fmt"
)

// caution orders the outcomes for a tie: the one that asks for a human's
// attention wins, so a split never hides a possible regression.
var caution = map[string]int{Regressed: 2, Equivalent: 1, Improved: 0}

// Aggregate combines several verdicts on one pair into one. The outcome
// with the most votes wins, and a tie goes to the more cautious outcome:
// regressed over equivalent over improved. The score is the mean of the
// winning votes and the reason is the first of theirs. split reports that
// the votes were not unanimous.
func Aggregate(votes []Verdict) (v Verdict, split bool) {
	if len(votes) == 0 {
		return Verdict{}, false
	}
	count := map[string]int{}
	for _, vote := range votes {
		count[vote.Outcome]++
	}
	for outcome, n := range count {
		if v.Outcome == "" || n > count[v.Outcome] || (n == count[v.Outcome] && caution[outcome] > caution[v.Outcome]) {
			v.Outcome = outcome
		}
	}
	for _, vote := range votes {
		if vote.Outcome != v.Outcome {
			continue
		}
		if v.Reason == "" {
			v.Reason = vote.Reason
		}
		v.Score += vote.Score / float64(count[v.Outcome])
	}
	split = len(count) > 1
	if split {
		v.Reason = fmt.Sprintf("%d of %d votes: %s", count[v.Outcome], len(votes), v.Reason)
	}
	v.Inconsistent = inconsistent(v.Outcome, v.Score)
	return v, split
}

// decide gets the verdict on a rendered prompt: one call, or the majority
// of several.
func (j *Judge) decide(ctx context.Context, prompt string) (Result, error) {
	if j.Votes < 2 {
		return j.ask(ctx, prompt)
	}
	total := Result{Status: StatusError, CostKnown: true}
	var valid []Verdict
	lastError := ""
	for range j.Votes {
		res, err := j.ask(ctx, prompt)
		if err != nil {
			return total, err
		}
		total.Calls += res.Calls
		total.CostUSD += res.CostUSD
		total.CostKnown = total.CostKnown && res.CostKnown
		total.Raw = res.Raw
		if res.Status != StatusOK {
			lastError = res.Error
			continue
		}
		valid = append(valid, res.Verdict)
		total.Votes = append(total.Votes, res.Outcome)
	}
	if !total.CostKnown {
		total.CostUSD = 0
	}
	// A majority of what was asked for, not of what happened to come back:
	// one surviving vote of three is one opinion, not a vote.
	if len(valid)*2 <= j.Votes {
		total.Votes = nil
		total.Error = fmt.Sprintf("only %d of %d votes produced a verdict; the last failure: %s", len(valid), j.Votes, lastError)
		return total, nil
	}
	total.Status, total.Source = StatusOK, SourceJudge
	total.Verdict, _ = Aggregate(valid)
	return total, nil
}
