package report

import (
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"time"
)

//go:embed report.schema.json
var schema []byte

// Schema is the JSON Schema of the JSON report.
func Schema() []byte { return append([]byte(nil), schema...) }

// JSON writes the report as indented JSON. Text is not HTML-escaped.
func JSON(w io.Writer, r Report) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

type junitSuites struct {
	XMLName  xml.Name `xml:"testsuites"`
	Name     string   `xml:"name,attr"`
	Tests    int      `xml:"tests,attr"`
	Failures int      `xml:"failures,attr"`
	Errors   int      `xml:"errors,attr"`
	Skipped  int      `xml:"skipped,attr"`
	Time     string   `xml:"time,attr"`
	Suite    junitSuite
}

type junitSuite struct {
	XMLName    xml.Name        `xml:"testsuite"`
	Name       string          `xml:"name,attr"`
	Tests      int             `xml:"tests,attr"`
	Failures   int             `xml:"failures,attr"`
	Errors     int             `xml:"errors,attr"`
	Skipped    int             `xml:"skipped,attr"`
	Time       string          `xml:"time,attr"`
	Timestamp  string          `xml:"timestamp,attr"`
	Properties []junitProperty `xml:"properties>property"`
	Cases      []junitCase     `xml:"testcase"`
}

type junitProperty struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

type junitCase struct {
	Name      string       `xml:"name,attr"`
	Classname string       `xml:"classname,attr"`
	Time      string       `xml:"time,attr"`
	Failure   *junitDetail `xml:"failure,omitempty"`
	Error     *junitDetail `xml:"error,omitempty"`
	Skipped   *junitDetail `xml:"skipped,omitempty"`
}

type junitDetail struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr,omitempty"`
	Body    string `xml:",chardata"`
}

func seconds(ms int64) string { return fmt.Sprintf("%.3f", float64(ms)/1000) }

// JUnit writes the report as JUnit XML, one testcase per case. A
// regressed case is a failure. A case that could not be replayed or
// judged is an error. A case with no answer or no verdict is skipped: it
// did not pass. This follows the verdicts and not the gate, so a
// tolerated regression is still a failure here.
func JUnit(w io.Writer, r Report) error {
	n := r.Counts
	s := junitSuite{
		Name: "llmtap replay " + r.Run.ID, Tests: n.Cases, Failures: n.Regressed, Errors: n.ReplayErrors + n.JudgeErrors,
		Skipped: n.NotAttempted + n.NotJudged, Time: seconds(r.Run.DurationMs), Timestamp: r.Run.StartedAt.UTC().Format(time.RFC3339),
		Properties: []junitProperty{
			{"run_id", r.Run.ID}, {"status", r.Run.Status}, {"llmtap_version", r.Run.Version},
			{"judge_model", r.Run.JudgeModel}, {"judge_prompt_hash", r.Run.JudgePromptHash},
			{"changes", strings.Join(r.Changes, "; ")}, {"gate", r.Gate.Summary},
		},
	}
	for _, c := range r.Cases {
		class := c.ReplayModel
		if class == "" {
			class = "unknown"
		}
		tc := junitCase{Name: fmt.Sprintf("case %d", c.ID), Classname: "llmtap." + class, Time: seconds(c.LatencyMs)}
		switch c.Status {
		case Regressed:
			body := fmt.Sprintf("score %.2f", *c.Score)
			if c.Inconsistent {
				body += " (inconsistent: the outcome and the score disagree)"
			}
			if c.Original != "" {
				body += "\noriginal: " + c.Original
			}
			if c.New != "" {
				body += "\nnew: " + c.New
			}
			tc.Failure = &junitDetail{Message: c.Reason, Type: Regressed, Body: body}
		case ReplayError:
			tc.Error = &junitDetail{Message: c.Error, Type: c.ErrorKind}
		case JudgeError:
			tc.Error = &junitDetail{Message: c.Reason, Type: JudgeError}
		case NotAttempted:
			tc.Skipped = &junitDetail{Message: "not attempted: the run stopped first"}
		case NotJudged:
			tc.Skipped = &junitDetail{Message: "answered, and not judged"}
		}
		s.Cases = append(s.Cases, tc)
	}
	doc := junitSuites{Name: "llmtap", Tests: s.Tests, Failures: s.Failures, Errors: s.Errors, Skipped: s.Skipped, Time: s.Time, Suite: s}
	if _, err := io.WriteString(w, xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

// markdownRows is how many cases a Markdown table names: a pull-request
// comment has a size limit and a reader has less patience than that.
const markdownRows = 25

// cell makes text safe inside a Markdown table cell.
func cell(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return strings.ReplaceAll(s, "|", `\|`)
}

// Markdown writes a summary fit for a pull-request comment.
func Markdown(w io.Writer, r Report) {
	n := r.Counts
	title := fmt.Sprintf("%s collected, not judged", Plural(n.Replayed, "answer"))
	switch {
	case !r.Run.Judged:
	case r.NoiseFloor != nil:
		title = fmt.Sprintf("baseline, noise floor %.0f%%", 100**r.NoiseFloor)
	case n.Regressed > 0:
		title = fmt.Sprintf("%d regressed of %d judged", n.Regressed, n.Judged())
	default:
		title = fmt.Sprintf("no regressions in %s", Plural(n.Judged(), "judged case"))
	}
	fmt.Fprintf(w, "## llmtap replay: %s\n\n", title)
	mark := "✅"
	if !r.Gate.Passed {
		mark = "❌"
	}
	fmt.Fprintf(w, "%s **Gate: %s**\n\n", mark, cell(r.Gate.Summary))

	if r.Run.Judged {
		fmt.Fprintln(w, "| Cases | Replayed | Equivalent | Improved | Regressed | Errors |")
		fmt.Fprintln(w, "|---:|---:|---:|---:|---:|---:|")
		fmt.Fprintf(w, "| %d | %d | %d | %d | %d | %d |\n\n", n.Cases, n.Replayed, n.Equivalent, n.Improved, n.Regressed, n.ReplayErrors+n.JudgeErrors)
	} else {
		fmt.Fprintln(w, "| Cases | Replayed | Errors |")
		fmt.Fprintln(w, "|---:|---:|---:|")
		fmt.Fprintf(w, "| %d | %d | %d |\n\n", n.Cases, n.Replayed, n.ReplayErrors)
	}

	if len(r.Agents) > 0 {
		fmt.Fprintln(w, "By agent:")
		fmt.Fprintln(w)
		if r.Run.Judged {
			fmt.Fprintln(w, "| Agent | Cases | Replayed | Equivalent | Improved | Regressed | Errors |")
			fmt.Fprintln(w, "|---|---:|---:|---:|---:|---:|---:|")
		} else {
			fmt.Fprintln(w, "| Agent | Cases | Replayed | Errors |")
			fmt.Fprintln(w, "|---|---:|---:|---:|")
		}
		for _, a := range r.Agents {
			c, name := a.Counts, cell(AgentName(a.Agent))
			if r.Run.Judged {
				// The same words as the text report, so that a search for
				// "1 regressed" finds the agent in either.
				fmt.Fprintf(w, "| %s | %d | %d | %d equivalent | %d improved | %d regressed | %d |\n", name, c.Cases, c.Replayed, c.Equivalent, c.Improved, c.Regressed, c.ReplayErrors+c.JudgeErrors)
			} else {
				fmt.Fprintf(w, "| %s | %d | %d | %d |\n", name, c.Cases, c.Replayed, c.ReplayErrors)
			}
		}
		fmt.Fprintln(w)
	}

	facts := []string{fmt.Sprintf("Run `%s` (%s)", r.Run.ID, r.Run.Status)}
	if r.Run.Judged {
		facts = append(facts, fmt.Sprintf("judge `%s`", r.Run.JudgeModel))
	}
	if cost := r.ReplayCost(); cost != "" {
		if r.Run.Judged {
			cost = fmt.Sprintf("replay %s, judge %s", cost, r.JudgeCost())
		}
		facts = append(facts, "cost: "+cost)
	}
	if d := r.Duration(); d != "" {
		facts = append(facts, "took "+d)
	}
	fmt.Fprintf(w, "%s\n", strings.Join(facts, " · "))
	servedLines(r.Served, func(line string, warn bool) {
		if warn {
			line = "⚠️ " + line
		}
		fmt.Fprintf(w, "\n%s\n", cell(strings.ToUpper(line[:1])+line[1:]))
	})
	for _, line := range throughputLines(r.Throughput) {
		fmt.Fprintf(w, "\n%s\n", cell(strings.ToUpper(line[:1])+line[1:]))
	}
	if left := n.NotAttempted; left > 0 {
		fmt.Fprintf(w, "\n%s not attempted.", Plural(left, "case"))
		if r.Run.Judged && n.NotJudged > 0 {
			fmt.Fprintf(w, " %s not judged.", Plural(n.NotJudged, "answer"))
		}
		fmt.Fprintln(w)
	} else if r.Run.Judged && n.NotJudged > 0 {
		fmt.Fprintf(w, "\n%s not judged.\n", Plural(n.NotJudged, "answer"))
	}

	if len(r.Changes) == 0 {
		fmt.Fprintln(w, "\nSent as captured: nothing was changed.")
	} else {
		fmt.Fprintln(w, "\n**Changed from the captured requests**")
		fmt.Fprintln(w)
		for _, c := range r.Changes {
			fmt.Fprintf(w, "- %s\n", strings.Join(strings.Fields(c), " "))
		}
	}
	for _, warning := range r.Warnings {
		fmt.Fprintf(w, "\n> **Warning:** %s.\n", warning)
	}
	for _, note := range r.Notes {
		fmt.Fprintf(w, "\n> **Note:** %s.\n", note)
	}
	for _, g := range r.adaptedByModel() {
		fmt.Fprintf(w, "\n**Adapted to %s** (%s, rewritten before sending)\n\n", cell(g.model), Plural(len(g.cases), "case"))
		for i, c := range g.cases {
			if i == markdownRows {
				fmt.Fprintf(w, "- … and %d more.\n", len(g.cases)-i)
				break
			}
			fmt.Fprintf(w, "- case %d: %s\n", c.ID, cell(strings.Join(c.Adapted, "; ")))
		}
	}
	for _, g := range r.skippedByModel() {
		fmt.Fprintf(w, "\n**Skipped as incompatible with %s** (%s, not sent, not counted)\n\n", cell(g.model), Plural(g.cases, "case"))
		for _, reason := range g.reasons {
			fmt.Fprintf(w, "- %s: the request %s\n", Plural(len(reason.ids), "case"), cell(reason.text))
		}
	}
	if r.NoiseFloor != nil {
		fmt.Fprintf(w, "\n%d of %d judged cases were called regressed although nothing was changed. That share is how often this judge, on this traffic, reports a regression that is only the model answering differently twice.\n", n.Regressed, n.Judged())
	}

	table := func(title, head string, cases []Case, row func(Case) string) {
		if len(cases) == 0 {
			return
		}
		fmt.Fprintf(w, "\n### %s\n\n%s\n", title, head)
		fmt.Fprintln(w, "|"+strings.Repeat("---|", strings.Count(head, "|")-1))
		for i, c := range cases {
			if i == markdownRows {
				fmt.Fprintf(w, "\n… and %d more.\n", len(cases)-i)
				break
			}
			fmt.Fprintln(w, row(c))
		}
	}
	var plain, live, stops []Case
	for _, c := range r.pick(Regressed) {
		if c.ServerTools {
			live = append(live, c)
		} else {
			plain = append(plain, c)
		}
	}
	for _, c := range r.Cases {
		if c.StopChange != "" {
			stops = append(stops, c)
		}
	}
	regressed := func(c Case) string {
		reason := cell(c.Reason)
		if c.Inconsistent {
			reason += " *(inconsistent: the outcome and the score disagree)*"
		}
		return fmt.Sprintf("| %d | %.2f | %s |", c.ID, *c.Score, reason)
	}
	table("Regressed", "| Case | Score | Reason |", plain, regressed)
	table(ServerToolsHeading, "| Case | Score | Reason |", live, regressed)
	table("Stopped for another reason than when captured", "| Case | Stop reason |", stops, func(c Case) string {
		return fmt.Sprintf("| %d | %s |", c.ID, cell(c.StopChange))
	})
	table("Errors", "| Case | Kind | Error |", r.pick(ReplayError, JudgeError), func(c Case) string {
		kind, text := c.ErrorKind, c.Error
		if c.Status == JudgeError {
			kind, text = "judge", c.Reason
		}
		return fmt.Sprintf("| %d | %s | %s |", c.ID, cell(kind), cell(text))
	})
	if !r.Run.Judged {
		fmt.Fprintln(w, "\nThese answers have not been compared with the captured ones, so this run says nothing yet about regressions.")
	}
}
