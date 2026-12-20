package judge

import (
	"strings"
	"testing"
)

// TC-107: what the judge says is read strictly, wherever in its reply the
// JSON is (AC7.2.1).
func TestParseVerdict(t *testing.T) {
	for name, tt := range map[string]struct {
		in   string
		want Verdict
	}{
		"clean":                   {`{"outcome":"equivalent","score":0.9,"reason":"Same facts, shorter."}`, Verdict{Outcome: "equivalent", Score: 0.9, Reason: "Same facts, shorter."}},
		"fenced":                  {"```json\n{\"outcome\": \"regressed\", \"score\": 0.2, \"reason\": \"Drops the refund amount.\"}\n```", Verdict{Outcome: "regressed", Score: 0.2, Reason: "Drops the refund amount."}},
		"in prose":                {"Here is my verdict:\n\n{\"outcome\":\"improved\",\"score\":1,\"reason\":\"Adds the tracking link.\"}\n\nLet me know if you need more.", Verdict{Outcome: "improved", Score: 1, Reason: "Adds the tracking link."}},
		"capitals and spaces":     {` {"outcome":" Regressed ","score":0,"reason":"  Wrong language.  "} `, Verdict{Outcome: "regressed", Score: 0, Reason: "Wrong language."}},
		"braces in the reason":    {`{"outcome":"equivalent","score":1,"reason":"Both return {\"ok\": true}."}`, Verdict{Outcome: "equivalent", Score: 1, Reason: `Both return {"ok": true}.`}},
		"an object before it":     {`The outputs were {"a":1} and {"a":2}. Verdict: {"outcome":"regressed","score":0.3,"reason":"The value changed."}`, Verdict{Outcome: "regressed", Score: 0.3, Reason: "The value changed."}},
		"wrapped in an array":     {`[{"outcome":"equivalent","score":0.9,"reason":"x"}]`, Verdict{Outcome: "equivalent", Score: 0.9, Reason: "x"}},
		"prose with a lone brace": {`Compare } with {. {"outcome":"equivalent","score":0.8,"reason":"Fine."}`, Verdict{Outcome: "equivalent", Score: 0.8, Reason: "Fine."}},
	} {
		got, err := Parse(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("%s: Parse = %+v, %v; want %+v", name, got, err, tt.want)
		}
	}

	for name, in := range map[string]string{
		"bad enum":           `{"outcome":"better","score":0.9,"reason":"x"}`,
		"score above 1":      `{"outcome":"equivalent","score":1.2,"reason":"x"}`,
		"score below 0":      `{"outcome":"equivalent","score":-0.1,"reason":"x"}`,
		"empty reason":       `{"outcome":"equivalent","score":0.9,"reason":"  "}`,
		"no reason":          `{"outcome":"equivalent","score":0.9}`,
		"no score":           `{"outcome":"equivalent","reason":"x"}`,
		"score as text":      `{"outcome":"equivalent","score":"0.9","reason":"x"}`,
		"score null":         `{"outcome":"equivalent","score":null,"reason":"x"}`,
		"outcome as number":  `{"outcome":1,"score":0.9,"reason":"x"}`,
		"no JSON":            `NEW is equivalent to ORIGINAL.`,
		"empty":              ``,
		"cut off":            `{"outcome":"equivalent","score":0.9,"reason":"x`,
		"another object":     `{"verdict":"equivalent"}`,
		"two verdicts":       `{"outcome":"equivalent","score":1,"reason":"a"} {"outcome":"regressed","score":0,"reason":"b"}`,
		"score not a number": `{"outcome":"equivalent","score":NaN,"reason":"x"}`,
	} {
		if got, err := Parse(in); err == nil {
			t.Errorf("%s: Parse = %+v, want an error", name, got)
		}
	}
	// Errors say what was wrong, for the retry log and the raw record.
	if _, err := Parse(`{"outcome":"better","score":0.9,"reason":"x"}`); err == nil || !strings.Contains(err.Error(), "better") {
		t.Errorf("error: %v", err)
	}
	// A very long reason is cut, not refused.
	got, err := Parse(`{"outcome":"equivalent","score":1,"reason":"` + strings.Repeat("long ", 400) + `"}`)
	if err != nil || len([]rune(got.Reason)) > maxReason+1 || !strings.HasSuffix(got.Reason, "…") {
		t.Errorf("long reason: %d runes, %v", len([]rune(got.Reason)), err)
	}
}

// TC-109: a verdict whose outcome and score tell different stories is
// kept, and flagged (AC7.2.3).
func TestInconsistentVerdicts(t *testing.T) {
	for in, want := range map[string]bool{
		`{"outcome":"regressed","score":0.95,"reason":"x"}`:  true,
		`{"outcome":"equivalent","score":0.1,"reason":"x"}`:  true,
		`{"outcome":"improved","score":0.3,"reason":"x"}`:    true,
		`{"outcome":"regressed","score":0.4,"reason":"x"}`:   false,
		`{"outcome":"regressed","score":0.7,"reason":"x"}`:   false,
		`{"outcome":"equivalent","score":0.85,"reason":"x"}`: false,
		`{"outcome":"equivalent","score":0.5,"reason":"x"}`:  false,
		`{"outcome":"improved","score":1,"reason":"x"}`:      false,
	} {
		got, err := Parse(in)
		if err != nil || got.Inconsistent != want {
			t.Errorf("%s: inconsistent = %v, %v; want %v", in, got.Inconsistent, err, want)
		}
	}
}

// TC-110: the parser reads model output, which can be anything.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		`{"outcome":"equivalent","score":0.9,"reason":"x"}`, "```json\n{}\n```", `{{{{`, `}{`, `{"outcome":`, "\x00{\"outcome\":\"regressed\"}",
		`{"outcome":"regressed","score":1e400,"reason":"x"}`, `{"outcome":"equivalent","score":0.5,"reason":"\ud800"}`, strings.Repeat("{", 5000),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		v, err := Parse(in)
		if err != nil {
			return
		}
		if (v.Outcome != "equivalent" && v.Outcome != "improved" && v.Outcome != "regressed") || v.Score < 0 || v.Score > 1 || strings.TrimSpace(v.Reason) == "" {
			t.Errorf("Parse(%q) accepted %+v", in, v)
		}
	})
}
