package report

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func usd(v float64) *float64 { return &v }

// fixture is a run with every kind of outcome: three regressions out of
// score order, an improvement, equivalents, a split vote, a judge error,
// a failed replay, an answer nobody has judged and a case never tried.
func fixture() Input {
	prompt := "You are terse."
	start := time.Date(2026, 12, 20, 10, 15, 0, 0, time.UTC)
	in := Input{
		Run: store.Run{
			ID: "20261220-101500-ab12cd", StartedAt: start, FinishedAt: start.Add(72 * time.Second),
			Status: store.RunIncomplete, Override: model.Override{Prompt: &prompt},
			JudgeModel: "anthropic:claude-haiku-5-5", JudgePromptHash: "792ded6a5b30d3cc", Version: "test",
		},
		Changes:  []string{"system prompt replaced (10 cases, was aaaa, now bbbb)"},
		Warnings: []string{"the judge is slow today"},
		Original: func(c model.Case) string { return c.Output.Text() },
		Answer:   func(c model.Case, _ store.Result) string { return "new answer   for case " + string(rune('0'+c.ID%10)) },
	}
	for id := int64(1); id <= 10; id++ {
		in.Run.CaseIDs = append(in.Run.CaseIDs, id)
		in.Cases = append(in.Cases, model.Case{ID: id, Model: "claude-sonnet-5-5",
			Output: model.Output{Blocks: []model.Block{{Type: "text", Text: "original answer"}}}})
	}
	ok := func(id int64, cost *float64) store.Result {
		return store.Result{CaseID: id, Status: store.ResultOK, LatencyMs: 100 * id, CostUSD: cost}
	}
	for id := int64(1); id <= 8; id++ {
		in.Results = append(in.Results, ok(id, usd(0.25)))
	}
	in.Results[7].CostUSD = nil
	in.Results = append(in.Results, store.Result{CaseID: 9, Status: store.ResultReplayError, ErrorKind: "timeout", Error: "no answer within 2m0s"})
	verdict := func(id int64, outcome string, score float64, reason string) store.Verdict {
		return store.Verdict{CaseID: id, Status: store.VerdictOK, Outcome: outcome, Score: score, Reason: reason,
			Source: store.SourceJudge, JudgeCostUSD: usd(0.01)}
	}
	in.Verdicts = []store.Verdict{
		verdict(1, store.OutcomeRegressed, 0.4, "drops the refund clause"),
		verdict(2, store.OutcomeRegressed, 0.1, "answers a different question"),
		verdict(3, store.OutcomeRegressed, 0.3, "loses the second step"),
		verdict(4, store.OutcomeImproved, 1, "adds the missing unit"),
		verdict(5, store.OutcomeEquivalent, 1, "same content"),
		{CaseID: 6, Status: store.VerdictOK, Outcome: store.OutcomeEquivalent, Score: 1, Reason: "identical", Source: store.SourceIdentical},
		{CaseID: 7, Status: store.VerdictJudgeError, Reason: "the judge refused"},
	}
	in.Verdicts[2].Inconsistent = true
	in.Verdicts[4].Votes = []string{"equivalent", "regressed", "equivalent"}
	return in
}

func render(r Report, o TextOptions) string {
	var b bytes.Buffer
	Text(&b, r, o)
	return b.String()
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs; rerun with -update if the change is meant.\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

func TestBuildCounts(t *testing.T) {
	r := Build(fixture())
	want := Counts{Cases: 10, Replayed: 8, ReplayErrors: 1, Equivalent: 2, Improved: 1, Regressed: 3, JudgeErrors: 1, NotAttempted: 1, NotJudged: 1}
	if r.Counts != want {
		t.Errorf("counts = %+v, want %+v", r.Counts, want)
	}
	if r.SchemaVersion != SchemaVersion || !r.Run.Judged || r.Run.Baseline {
		t.Errorf("run = %+v, schema %d", r.Run, r.SchemaVersion)
	}
	if r.Run.DurationMs != 72000 {
		t.Errorf("duration = %d ms", r.Run.DurationMs)
	}
	c := r.Cost
	if c.ReplayUSD != 1.75 || c.UnknownReplies != 1 || c.UnknownModels["claude-sonnet-5-5"] != 1 {
		t.Errorf("replay cost = %+v", c)
	}
	if c.JudgeUSD < 0.0499 || c.JudgeUSD > 0.0501 || c.UnknownVerdicts != 1 {
		t.Errorf("judge cost = %+v", c)
	}
	status := map[int64]string{}
	for _, cs := range r.Cases {
		status[cs.ID] = cs.Status
	}
	for id, want := range map[int64]string{1: Regressed, 4: Improved, 6: Equivalent, 7: JudgeError, 8: NotJudged, 9: ReplayError, 10: NotAttempted} {
		if status[id] != want {
			t.Errorf("case %d is %q, want %q", id, status[id], want)
		}
	}
	if len(r.Cases) != 10 {
		t.Errorf("%d cases in the report", len(r.Cases))
	}
}

func TestExcerptsOnlyWhereTheyExplain(t *testing.T) {
	r := Build(fixture())
	for _, c := range r.Cases {
		has := c.Original != "" || c.New != ""
		if want := c.Status == Regressed; has != want {
			t.Errorf("case %d (%s): excerpt present = %v", c.ID, c.Status, has)
		}
	}
	if got := r.Cases[0].New; got != "new answer for case 1" {
		t.Errorf("excerpt = %q, want it on one line", got)
	}
}

func TestScrubAppliesToEverythingQuoted(t *testing.T) {
	in := fixture()
	in.Verdicts[0].Reason = "mentions SECRET"
	in.Results[8].Error = "upstream said SECRET"
	in.Answer = func(model.Case, store.Result) string { return "the SECRET answer" }
	in.Cases[0].Output.Blocks[0].Text = "SECRET original"
	in.Scrub = func(s string) string { return strings.ReplaceAll(s, "SECRET", "[x]") }
	r := Build(in)
	if out := render(r, TextOptions{Verbose: true}); strings.Contains(out, "SECRET") {
		t.Errorf("unscrubbed text in the report:\n%s", out)
	}
}

func TestTextGolden(t *testing.T) {
	r := Build(fixture())
	golden(t, "report.golden", render(r, TextOptions{}))
	golden(t, "report-verbose.golden", render(r, TextOptions{Verbose: true}))
}

func TestRegressionsWorstFirst(t *testing.T) {
	out := render(Build(fixture()), TextOptions{})
	a, b, c := strings.Index(out, "score 0.10"), strings.Index(out, "score 0.30"), strings.Index(out, "score 0.40")
	if a < 0 || a >= b || b >= c {
		t.Errorf("order of scores 0.10, 0.30, 0.40 is %d, %d, %d in:\n%s", a, b, c, out)
	}
}

func TestColour(t *testing.T) {
	r := Build(fixture())
	if plain := render(r, TextOptions{Verbose: true}); strings.Contains(plain, "\x1b") {
		t.Error("escape sequences without colour")
	}
	coloured := render(r, TextOptions{Color: true})
	if !strings.Contains(coloured, "\x1b[") {
		t.Error("no escape sequences with colour on")
	}
	if strip(coloured) != render(r, TextOptions{}) {
		t.Error("colour changes more than the escape sequences")
	}
	for _, c := range []struct {
		tty        bool
		noColor    string
		noColorSet bool
		term       string
		want       bool
	}{
		{tty: true, want: true},
		{tty: false, want: false},
		{tty: true, noColor: "1", noColorSet: true, want: false},
		{tty: true, noColor: "", noColorSet: true, want: true}, // NO_COLOR counts only when not empty
		{tty: true, term: "dumb", want: false},
	} {
		env := func(k string) (string, bool) {
			switch k {
			case "NO_COLOR":
				return c.noColor, c.noColorSet
			case "TERM":
				return c.term, c.term != ""
			}
			return "", false
		}
		if got := UseColor(c.tty, env); got != c.want {
			t.Errorf("UseColor(%+v) = %v", c, got)
		}
	}
}

func strip(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			for i < len(s) && s[i] != 'm' {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func TestUnjudgedRunSaysSo(t *testing.T) {
	in := fixture()
	in.Run.JudgeModel, in.Run.JudgePromptHash, in.Verdicts = "", "", nil
	r := Build(in)
	out := render(r, TextOptions{})
	if !strings.Contains(out, "Not judged") || strings.Contains(out, "verdicts:") {
		t.Errorf("unjudged run:\n%s", out)
	}
	if r.Counts.NotJudged != 8 {
		t.Errorf("not judged = %d", r.Counts.NotJudged)
	}
}

func TestBaselineNoiseFloor(t *testing.T) {
	in := fixture()
	in.Run.Override = model.Override{}
	r := Build(in)
	if r.NoiseFloor == nil || *r.NoiseFloor != 0.5 {
		t.Fatalf("noise floor = %v, want 0.5 (3 of 6)", r.NoiseFloor)
	}
	if out := render(r, TextOptions{}); !strings.Contains(out, "Noise floor: 50% (3 of 6") {
		t.Errorf("no noise floor line:\n%s", out)
	}
}

func TestLongListsAreCut(t *testing.T) {
	in := fixture()
	in.Verdicts = nil
	in.Results = nil
	for id := int64(1); id <= 10; id++ {
		in.Results = append(in.Results, store.Result{CaseID: id, Status: store.ResultOK})
		in.Verdicts = append(in.Verdicts, store.Verdict{CaseID: id, Status: store.VerdictOK, Outcome: store.OutcomeRegressed, Score: 0.2, Reason: "worse", Source: store.SourceJudge})
	}
	out := render(Build(in), TextOptions{MaxListed: 4})
	if !strings.Contains(out, "... and 6 more") {
		t.Errorf("list not cut:\n%s", out)
	}
	if all := render(Build(in), TextOptions{MaxListed: -1}); strings.Contains(all, "more") {
		t.Errorf("list cut although the limit is off:\n%s", all)
	}
}

func TestUSD(t *testing.T) {
	for v, want := range map[float64]string{0: "$0", 1.5: "$1.50", 0.0123: "$0.0123", 0.00001: "under $0.0001"} {
		if got := USD(v); got != want {
			t.Errorf("USD(%v) = %q, want %q", v, got, want)
		}
	}
}
