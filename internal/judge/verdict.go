package judge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Outcomes of a verdict.
const (
	Equivalent = "equivalent"
	Improved   = "improved"
	Regressed  = "regressed"
)

// Verdict is the judge's answer, checked.
type Verdict struct {
	Outcome string
	// Score is how well NEW serves the request relative to ORIGINAL: 1 is
	// equivalent or better, 0 a severe regression.
	Score  float64
	Reason string
	// Inconsistent marks a verdict whose outcome and score disagree, such
	// as "regressed" with a score of 0.95. It is kept, because either half
	// may be the right one, and shown as doubtful.
	Inconsistent bool
}

// Above this score a "regressed" is doubtful; below the other, an
// "equivalent" or "improved" is.
const (
	regressedAtMost = 0.7
	passingAtLeast  = 0.5
)

// maxReason is how many characters of a reason are kept, and maxReply how
// much of a reply is searched for a verdict.
const (
	maxReason   = 500
	maxReply    = 64 << 10
	maxAttempts = 512
)

// Parse reads a verdict out of a judge's reply. The reply is model
// output: the JSON may be alone, in a code fence or in the middle of a
// sentence, and it may be wrong in any way. Exactly one verdict must be
// there, with an outcome from the three, a score from 0 to 1 and a reason.
func Parse(reply string) (Verdict, error) {
	if len(reply) > maxReply {
		reply = reply[:maxReply]
	}
	var found []map[string]json.RawMessage
	attempts := 0
	for i := 0; i < len(reply) && attempts < maxAttempts; i++ {
		if reply[i] != '{' {
			continue
		}
		attempts++
		dec := json.NewDecoder(strings.NewReader(reply[i:]))
		var obj map[string]json.RawMessage
		if dec.Decode(&obj) != nil {
			continue
		}
		// Whatever is inside this object is part of it, not another answer.
		i += int(dec.InputOffset()) - 1
		if _, ok := obj["outcome"]; ok {
			found = append(found, obj)
		}
	}
	switch len(found) {
	case 0:
		return Verdict{}, errors.New("the reply holds no verdict: no JSON object with an outcome")
	case 1:
	default:
		return Verdict{}, fmt.Errorf("the reply holds %d verdicts, and only one can be meant", len(found))
	}
	obj := found[0]

	var v Verdict
	if json.Unmarshal(obj["outcome"], &v.Outcome) != nil {
		return Verdict{}, fmt.Errorf("outcome is %s, not a string", brief(obj["outcome"]))
	}
	v.Outcome = strings.ToLower(strings.TrimSpace(v.Outcome))
	if v.Outcome != Equivalent && v.Outcome != Improved && v.Outcome != Regressed {
		return Verdict{}, fmt.Errorf("outcome is %q, not equivalent, improved or regressed", v.Outcome)
	}
	raw := bytes.TrimSpace(obj["score"])
	isNumber := len(raw) > 0 && (raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9'))
	if !isNumber || json.Unmarshal(raw, &v.Score) != nil || math.IsNaN(v.Score) {
		return Verdict{}, fmt.Errorf("score is %s, not a number", brief(obj["score"]))
	}
	if v.Score < 0 || v.Score > 1 {
		return Verdict{}, fmt.Errorf("score %v is outside 0 to 1", v.Score)
	}
	if json.Unmarshal(obj["reason"], &v.Reason) != nil {
		return Verdict{}, fmt.Errorf("reason is %s, not a string", brief(obj["reason"]))
	}
	v.Reason = strings.Join(strings.Fields(strings.ToValidUTF8(v.Reason, "")), " ")
	if v.Reason == "" {
		return Verdict{}, errors.New("the verdict gives no reason")
	}
	if r := []rune(v.Reason); len(r) > maxReason {
		v.Reason = string(r[:maxReason]) + "…"
	}
	v.Inconsistent = inconsistent(v.Outcome, v.Score)
	return v, nil
}

func inconsistent(outcome string, score float64) bool {
	if outcome == Regressed {
		return score > regressedAtMost
	}
	return score < passingAtLeast
}

// brief shows a JSON value in an error without letting it run on.
func brief(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "missing"
	}
	if len(raw) > 40 {
		return string(raw[:40]) + "…"
	}
	return string(raw)
}
