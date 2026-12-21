package judge

import (
	"slices"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/fakellm"
)

func vote(outcome string, score float64) Verdict {
	return Verdict{Outcome: outcome, Score: score, Reason: "because " + outcome}
}

// TC-117: the majority decides; a tie goes to the more cautious outcome;
// any disagreement is flagged (AC7.4.2).
func TestVoteAggregation(t *testing.T) {
	for _, tt := range []struct {
		votes []Verdict
		want  string
		score float64
		split bool
	}{
		{[]Verdict{vote(Regressed, 0.2), vote(Equivalent, 0.9), vote(Equivalent, 0.8)}, Equivalent, 0.85, true},
		{[]Verdict{vote(Regressed, 0.2), vote(Equivalent, 0.9)}, Regressed, 0.2, true},
		{[]Verdict{vote(Improved, 1), vote(Equivalent, 0.9)}, Equivalent, 0.9, true},
		{[]Verdict{vote(Improved, 1), vote(Regressed, 0.1), vote(Equivalent, 0.9)}, Regressed, 0.1, true},
		{[]Verdict{vote(Improved, 1), vote(Improved, 0.9), vote(Regressed, 0.3)}, Improved, 0.95, true},
		{[]Verdict{vote(Equivalent, 1), vote(Equivalent, 0.8), vote(Equivalent, 0.9)}, Equivalent, 0.9, false},
		{[]Verdict{vote(Regressed, 0.3)}, Regressed, 0.3, false},
	} {
		got, split := Aggregate(tt.votes)
		if got.Outcome != tt.want || got.Score < tt.score-1e-9 || got.Score > tt.score+1e-9 || split != tt.split {
			t.Errorf("Aggregate(%v) = %+v, split %v; want %s at %v, split %v", tt.votes, got, split, tt.want, tt.score, tt.split)
		}
		// The reason is one a winning vote gave.
		if got.Reason != "because "+tt.want && !strings.Contains(got.Reason, "because "+tt.want) {
			t.Errorf("reason %q does not come from a %s vote", got.Reason, tt.want)
		}
		if tt.split != strings.Contains(got.Reason, "votes") {
			t.Errorf("split %v but reason %q", tt.split, got.Reason)
		}
	}
	if got, split := Aggregate(nil); got != (Verdict{}) || split {
		t.Errorf("no votes: %+v, %v", got, split)
	}
	// The flag for a self-contradicting verdict is worked out again for
	// the combined one.
	if got, _ := Aggregate([]Verdict{vote(Regressed, 0.9), vote(Regressed, 0.95)}); !got.Inconsistent {
		t.Errorf("combined verdict: %+v", got)
	}
}

func TestVotesAreSeparateCalls(t *testing.T) {
	j, up := newJudge(t, haiku)
	j.Votes = 3
	replies(up,
		`{"outcome":"regressed","score":0.2,"reason":"Loses the date."}`,
		`{"outcome":"equivalent","score":0.9,"reason":"Same."}`,
		`{"outcome":"equivalent","score":0.8,"reason":"Same again."}`)
	res, err := j.Judge(ctx, fixture())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusOK || res.Outcome != Equivalent || res.Calls != 3 || len(up.Requests()) != 3 ||
		!slices.Equal(res.Votes, []string{Regressed, Equivalent, Equivalent}) || !strings.Contains(res.Reason, "2 of 3 votes") || !strings.Contains(res.Reason, "Same.") {
		t.Errorf("result: %+v", res)
	}
	if res.CostUSD < 0.003-1e-12 || res.CostUSD > 0.003+1e-12 || !res.CostKnown {
		t.Errorf("cost: %v", res.CostUSD)
	}

	// A vote that fails is not a vote. With most of them gone there is
	// no majority to speak of.
	j, up = newJudge(t, haiku)
	j.Votes = 3
	n := 0
	up.Respond(func(fakellm.Request) *fakellm.Response {
		n++
		if n <= 6 { // two votes, three replies each
			return &fakellm.Response{Body: fakellm.AnthropicMessage("no idea")}
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage(okVerdict)}
	})
	res, _ = j.Judge(ctx, fixture())
	if res.Status != StatusError || res.Outcome != "" || res.Calls != 7 || !strings.Contains(res.Error, "1 of 3 votes") {
		t.Errorf("one vote of three: %+v", res)
	}
	// Two of three is a majority of what was asked for.
	j, up = newJudge(t, haiku)
	j.Votes = 3
	n = 0
	up.Respond(func(fakellm.Request) *fakellm.Response {
		n++
		if n <= 3 {
			return &fakellm.Response{Body: fakellm.AnthropicMessage("no idea")}
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage(okVerdict)}
	})
	if res, _ = j.Judge(ctx, fixture()); res.Status != StatusOK || len(res.Votes) != 2 || res.Calls != 5 {
		t.Errorf("two votes of three: %+v", res)
	}
	// The shortcuts need no votes at all.
	j, up = newJudge(t, haiku)
	j.Votes = 5
	if res, _ := j.Compare(ctx, pair(out("same"), out("same"))); res.Calls != 0 || res.Votes != nil || len(up.Requests()) != 0 {
		t.Errorf("identical with votes: %+v", res)
	}
}

// TC-118: judge-check runs the bundled labelled pairs and says how often
// the judge agrees with the labels, naming the pairs where it does not
// (AC7.4.3).
func TestCalibrationCheck(t *testing.T) {
	pairs := Calibration()
	if len(pairs) < 10 {
		t.Fatalf("%d calibration pairs", len(pairs))
	}
	labels := map[string]int{}
	ids := map[string]bool{}
	for _, p := range pairs {
		labels[p.Label]++
		if ids[p.ID] || p.ID == "" || p.User == "" || p.Original == "" || p.New == "" || p.Why == "" {
			t.Errorf("pair %+v is incomplete or repeated", p)
		}
		ids[p.ID] = true
	}
	if labels[Regressed] < 4 || labels[Equivalent] < 3 || labels[Improved] < 2 || len(labels) != 3 {
		t.Errorf("labels: %v", labels)
	}

	// A judge that reads the label off a marker, except for one pair.
	j, up := newJudge(t, haiku)
	const wrong = "number-changed"
	up.Respond(func(req fakellm.Request) *fakellm.Response {
		body := string(req.Body)
		for _, p := range pairs {
			if !strings.Contains(body, jsonEscaped(p.User)) || !strings.Contains(body, jsonEscaped(p.New)) {
				continue
			}
			label := p.Label
			if p.ID == wrong {
				label = Equivalent
			}
			score := "0.9"
			if label == Regressed {
				score = "0.1"
			}
			return &fakellm.Response{Body: fakellm.AnthropicMessage(`{"outcome":"` + label + `","score":` + score + `,"reason":"scripted for ` + p.ID + `"}`)}
		}
		return &fakellm.Response{Status: 500}
	})
	report, err := j.Check(ctx, pairs, 4)
	if err != nil {
		t.Fatal(err)
	}
	if report.Pairs != len(pairs) || report.Agreed != len(pairs)-1 || report.Errors != 0 || len(report.Disagreed) != 1 {
		t.Fatalf("report: %+v", report)
	}
	d := report.Disagreed[0]
	if d.Pair.ID != wrong || d.Pair.Label != Regressed || d.Result.Outcome != Equivalent || !strings.Contains(d.Result.Reason, "scripted") {
		t.Errorf("disagreement: %+v", d)
	}
	// Pairs settled without the judge are checked against their labels too.
	if calls := len(up.Requests()); calls >= len(pairs) || calls != report.Calls {
		t.Errorf("%d judge calls for %d pairs, report says %d", calls, len(pairs), report.Calls)
	}
	if !report.CostKnown || report.CostUSD <= 0 {
		t.Errorf("cost: %+v", report)
	}

	// Equivalent where the label says improved is not a disagreement:
	// what is checked is whether the judge finds the regressions.
	j, up = newJudge(t, haiku)
	up.Respond(func(req fakellm.Request) *fakellm.Response {
		return &fakellm.Response{Body: fakellm.AnthropicMessage(`{"outcome":"equivalent","score":0.9,"reason":"all the same to me"}`)}
	})
	report, _ = j.Check(ctx, pairs, 2)
	if want := labels[Regressed] - 1; len(report.Disagreed) != want { // one regression is found without the judge
		t.Errorf("a judge that never says regressed disagreed on %d pairs, want %d", len(report.Disagreed), want)
	}
	// A judge that fails is reported as failing, not as disagreeing.
	j, up = newJudge(t, haiku)
	up.Respond(func(fakellm.Request) *fakellm.Response { return &fakellm.Response{Status: 400} })
	report, _ = j.Check(ctx, pairs[:3], 1)
	if report.Errors == 0 || report.Agreed+report.Errors+len(report.Disagreed) != 3 {
		t.Errorf("failing judge: %+v", report)
	}
}

// jsonEscaped is how a text appears inside a JSON string.
func jsonEscaped(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return strings.ReplaceAll(s, "\n", `\n`)
}
