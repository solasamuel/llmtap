package report

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/solasamuel/llmtap/internal/stats"
)

// PricingHint says how to give a model a price.
const PricingHint = "add prices under pricing: in llmtap.yaml"

// TextOptions shape the terminal report.
type TextOptions struct {
	Color     bool
	Verbose   bool // quote the two answers under each regression
	MaxListed int  // cases named per list; 0: ten, negative: all
}

// UseColor decides whether a report may be coloured: only on a terminal,
// and not when NO_COLOR is set to anything or the terminal is a dumb one.
func UseColor(terminal bool, env func(string) (string, bool)) bool {
	if !terminal {
		return false
	}
	if v, ok := env("NO_COLOR"); ok && v != "" {
		return false
	}
	if v, _ := env("TERM"); v == "dumb" {
		return false
	}
	return true
}

const (
	red    = "\x1b[1;31m"
	green  = "\x1b[32m"
	yellow = "\x1b[33m"
	dim    = "\x1b[2m"
	reset  = "\x1b[0m"
)

// USD shows an amount with enough digits to mean something: replay costs
// are often fractions of a cent.
func USD(v float64) string {
	switch {
	case v == 0:
		return "$0"
	case v >= 1:
		return fmt.Sprintf("$%.2f", v)
	case v < 0.0001:
		return "under $0.0001"
	}
	return fmt.Sprintf("$%.4f", v)
}

// Plural is "1 case" or "3 cases".
func Plural(n int, word string) string {
	switch {
	case n == 1:
		return "1 " + word
	case strings.HasSuffix(word, "y"):
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(word, "y"))
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// counted renders a count by name as "a (2), b (1)", sorted by name.
func counted(counts map[string]int) string {
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		names[i] = fmt.Sprintf("%s (%d)", name, counts[name])
	}
	return strings.Join(names, ", ")
}

// FreeCost is how a cost reads when it is zero because the route is free:
// a statement about the route, not a price that came to nothing.
const FreeCost = "$0.00 (free route)"

// ReplayCost says what the replies cost, or "" if there were none. A
// reply with no price is said to be of unknown cost, with the model
// named.
func (r Report) ReplayCost() string {
	c, n := r.Cost, r.Counts.Replayed
	if n == 0 {
		return ""
	}
	priced := USD(c.ReplayUSD)
	switch {
	case c.FreeReplies == n:
		return FreeCost
	case c.FreeReplies > 0:
		priced += fmt.Sprintf(" (%s on a free route)", Plural(c.FreeReplies, "reply"))
	}
	if c.UnknownReplies == 0 {
		return priced
	}
	why := fmt.Sprintf("no complete price for %s; %s", counted(c.UnknownModels), PricingHint)
	if c.UnknownReplies == n {
		return "unknown (" + why + ")"
	}
	return fmt.Sprintf("%s for %s; unknown for the other %d (%s)", priced, Plural(n-c.UnknownReplies, "reply"), c.UnknownReplies, why)
}

// JudgeCost says what the judge calls cost.
func (r Report) JudgeCost() string {
	c := r.Cost
	switch {
	case c.UnknownVerdicts == 0:
		return USD(c.JudgeUSD)
	case c.JudgeUSD == 0:
		return fmt.Sprintf("unknown (no price for %s; %s)", r.Run.JudgeModel, PricingHint)
	}
	return fmt.Sprintf("%s, plus %s of unknown cost", USD(c.JudgeUSD), Plural(c.UnknownVerdicts, "verdict"))
}

// Duration is how long the run took, or "" while it has not finished.
func (r Report) Duration() string {
	if r.Run.FinishedAt == nil {
		return ""
	}
	d := time.Duration(r.Run.DurationMs) * time.Millisecond
	if d < time.Second {
		return "under 1s"
	}
	return d.Round(time.Second).String()
}

// pick returns the cases with one of the statuses, the lowest score
// first; cases without a score keep their order.
func (r Report) pick(statuses ...string) []Case {
	var list []Case
	for _, c := range r.Cases {
		for _, s := range statuses {
			if c.Status == s {
				list = append(list, c)
			}
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		return list[i].Score != nil && list[j].Score != nil && *list[i].Score < *list[j].Score
	})
	return list
}

// ServerToolsHeading titles the regressed cases whose request offers
// tools the provider runs.
const ServerToolsHeading = "Regressed, with tools the provider runs (their results are live: a search or a code run can come back different with no change of yours)"

// adaptedGroup is the adapted cases replayed on one model.
type adaptedGroup struct {
	model string
	cases []Case
}

func (r Report) adaptedByModel() []adaptedGroup {
	var out []adaptedGroup
	at := map[string]int{}
	for _, c := range r.Cases {
		if len(c.Adapted) == 0 {
			continue
		}
		i, ok := at[c.ReplayModel]
		if !ok {
			i, at[c.ReplayModel] = len(out), len(out)
			out = append(out, adaptedGroup{model: c.ReplayModel})
		}
		out[i].cases = append(out[i].cases, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].model < out[j].model })
	return out
}

// skippedGroup is the cases left out for one model, by reason.
type skippedGroup struct {
	model   string
	cases   int
	reasons []skippedReason
}

type skippedReason struct {
	text string
	ids  []int64
}

func (r Report) skippedByModel() []skippedGroup {
	var out []skippedGroup
	at := map[string]int{}
	for _, s := range r.Skipped {
		i, ok := at[s.Model]
		if !ok {
			i, at[s.Model] = len(out), len(out)
			out = append(out, skippedGroup{model: s.Model})
		}
		g := &out[i]
		g.cases++
		for _, issue := range s.Issues {
			j := slices.IndexFunc(g.reasons, func(sr skippedReason) bool { return sr.text == issue.Reason })
			if j < 0 {
				j = len(g.reasons)
				g.reasons = append(g.reasons, skippedReason{text: issue.Reason})
			}
			g.reasons[j].ids = append(g.reasons[j].ids, s.ID)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].model < out[j].model })
	return out
}

// Text writes the report for a terminal.
func Text(w io.Writer, r Report, o TextOptions) {
	paint := func(colour, s string) string {
		if !o.Color || colour == "" {
			return s
		}
		return colour + s + reset
	}
	limit := o.MaxListed
	if limit == 0 {
		limit = 10
	}
	list := func(title, colour string, cases []Case, line func(Case)) {
		if len(cases) == 0 {
			return
		}
		fmt.Fprintf(w, "\n%s\n", paint(colour, title+":"))
		for i, c := range cases {
			if limit > 0 && i == limit {
				fmt.Fprintf(w, "  ... and %d more\n", len(cases)-i)
				break
			}
			line(c)
		}
	}

	n := r.Counts
	fmt.Fprintf(w, "Run %s: %s\n", r.Run.ID, r.Run.Status)
	fmt.Fprintf(w, "  %d cases: %d replayed, %d failed", n.Cases, n.Replayed, n.ReplayErrors)
	if n.NotAttempted > 0 {
		fmt.Fprintf(w, ", %d not attempted", n.NotAttempted)
	}
	fmt.Fprintln(w)
	if r.Run.Judged {
		improved, regressed, errs := fmt.Sprintf("%d improved", n.Improved), fmt.Sprintf("%d regressed", n.Regressed), Plural(n.JudgeErrors, "judge error")
		if n.Improved > 0 {
			improved = paint(green, improved)
		}
		if n.Regressed > 0 {
			regressed = paint(red, regressed)
		}
		if n.JudgeErrors > 0 {
			errs = paint(yellow, errs)
		}
		fmt.Fprintf(w, "  verdicts: %d equivalent, %s, %s, %s", n.Equivalent, improved, regressed, errs)
		if n.NotJudged > 0 {
			fmt.Fprintf(w, ", %d not judged yet", n.NotJudged)
		}
		fmt.Fprintf(w, " (judge %s, prompt %s)\n", r.Run.JudgeModel, r.Run.JudgePromptHash)
	}
	if len(r.Agents) > 0 {
		fmt.Fprintln(w, "  by agent:")
		for _, a := range r.Agents {
			fmt.Fprintf(w, "    %s: %s\n", printable(AgentName(a.Agent)), agentLine(a.Counts, r.Run.Judged))
		}
	}
	if cost := r.ReplayCost(); cost != "" {
		if r.Run.Judged {
			fmt.Fprintf(w, "  cost: replay %s, judge %s\n", cost, r.JudgeCost())
		} else {
			fmt.Fprintf(w, "  cost: %s\n", cost)
		}
	}
	if d := r.Duration(); d != "" {
		fmt.Fprintf(w, "  took %s\n", d)
	}
	servedLines(r.Served, func(line string, warn bool) {
		if warn {
			line = paint(yellow, "Warning: "+line+".")
		}
		fmt.Fprintf(w, "  %s\n", line)
	})
	for _, line := range throughputLines(r.Throughput) {
		fmt.Fprintf(w, "  %s\n", line)
	}
	for _, warning := range r.Warnings {
		fmt.Fprintf(w, "  %s\n", paint(yellow, "Warning: "+warning+"."))
	}
	for _, note := range r.Notes {
		fmt.Fprintf(w, "  Note: %s.\n", note)
	}

	if len(r.Changes) == 0 {
		fmt.Fprintln(w, "\nSent as captured: nothing was changed.")
	} else {
		fmt.Fprintln(w, "\nChanged from the captured requests:")
		for _, c := range r.Changes {
			fmt.Fprintf(w, "  %s\n", c)
		}
	}

	for _, g := range r.adaptedByModel() {
		fmt.Fprintf(w, "\nAdapted to %s (%s, rewritten before sending):\n", g.model, Plural(len(g.cases), "case"))
		for _, c := range g.cases {
			fmt.Fprintf(w, "  case %-6d %s\n", c.ID, strings.Join(c.Adapted, "; "))
		}
	}
	for _, g := range r.skippedByModel() {
		fmt.Fprintf(w, "\n%s\n", paint(yellow, fmt.Sprintf("Skipped as incompatible with %s (%s, not sent, not counted):", g.model, Plural(g.cases, "case"))))
		for _, reason := range g.reasons {
			ids := make([]string, len(reason.ids))
			for i, id := range reason.ids {
				ids[i] = fmt.Sprintf("case %d", id)
			}
			fmt.Fprintf(w, "  the request %s:\n    %s\n", reason.text, strings.Join(ids, ", "))
		}
	}

	if failed := r.pick(ReplayError); len(failed) > 0 {
		kinds := map[string]int{}
		for _, c := range failed {
			kinds[c.ErrorKind]++
		}
		names := make([]string, 0, len(kinds))
		for kind := range kinds {
			names = append(names, kind)
		}
		sort.Slice(names, func(i, j int) bool {
			if kinds[names[i]] != kinds[names[j]] {
				return kinds[names[i]] > kinds[names[j]]
			}
			return names[i] < names[j]
		})
		fmt.Fprintf(w, "\n%s\n", paint(yellow, "Failed, by kind:"))
		for _, kind := range names {
			fmt.Fprintf(w, "  %-16s %d\n", kind, kinds[kind])
		}
		list("Failed cases", yellow, failed, func(c Case) { fmt.Fprintf(w, "  case %-6d %s\n", c.ID, c.Error) })
	}

	gateLine := func() {
		colour := green
		if !r.Gate.Passed {
			colour = red
		}
		fmt.Fprintf(w, "\n%s\n", paint(colour, "Gate: "+r.Gate.Summary))
	}
	if !r.Run.Judged {
		fmt.Fprintln(w, "\nNot judged: these answers have not been compared with the captured ones, so this run says nothing yet about regressions. Pass --judge to compare them.")
		gateLine()
		return
	}
	if r.NoiseFloor != nil {
		fmt.Fprintf(w, "\nNoise floor: %.0f%% (%d of %d judged cases regressed although nothing was changed). This is how often this judge, on this traffic, reports a regression that is only the model answering differently twice.\n",
			100**r.NoiseFloor, n.Regressed, n.Judged())
	}
	// Every regression comes with the reason it was given: a verdict
	// nobody can check is not worth much.
	var plain, live []Case
	for _, c := range r.pick(Regressed) {
		if c.ServerTools {
			live = append(live, c)
		} else {
			plain = append(plain, c)
		}
	}
	regressed := func(c Case) {
		line := fmt.Sprintf("  case %-6d score %.2f  %s", c.ID, *c.Score, c.Reason)
		if c.Inconsistent {
			line += " (inconsistent: the outcome and the score disagree)"
		}
		fmt.Fprintln(w, line)
		if o.Verbose {
			if c.Original != "" {
				fmt.Fprintln(w, paint(dim, "      original: "+c.Original))
			}
			if c.New != "" {
				fmt.Fprintln(w, paint(dim, "      new:      "+c.New))
			}
		}
	}
	list("Regressed", red, plain, regressed)
	list(ServerToolsHeading, red, live, regressed)
	var stops []Case
	for _, c := range r.Cases {
		if c.StopChange != "" {
			stops = append(stops, c)
		}
	}
	list("Stopped for another reason than when captured", yellow, stops, func(c Case) {
		fmt.Fprintf(w, "  case %-6d stop reason %s\n", c.ID, c.StopChange)
	})
	list("Judge errors", yellow, r.pick(JudgeError), func(c Case) { fmt.Fprintf(w, "  case %-6d %s\n", c.ID, c.Reason) })

	// A split vote is shown whichever way it went: the majority passing a
	// case does not make the dissent uninteresting.
	var split []Case
	for _, c := range r.Cases {
		for _, v := range c.Votes {
			if v != c.Votes[0] {
				split = append(split, c)
				break
			}
		}
	}
	list("Split votes", "", split, func(c Case) {
		fmt.Fprintf(w, "  case %-6d %-10s  %s\n", c.ID, c.Status, strings.Join(c.Votes, ", "))
	})
	gateLine()
}

// printable is text from outside made safe for a terminal: control
// characters, which could move the cursor or hide what follows, are
// dropped.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// maxIdentities is how many captured identities a report lists.
const maxIdentities = 5

// servedLines gives the lines that say which model the cases were
// captured under and which one the run replayed against.
func servedLines(s *Served, line func(text string, warn bool)) {
	if s == nil {
		return
	}
	if s.Same {
		line("served model: "+printable(s.Target.String())+", the same as the cases were captured under", false)
	} else {
		for i, c := range s.Captured {
			if i == maxIdentities {
				line(fmt.Sprintf("served model, captured: ... and %d more", len(s.Captured)-i), false)
				break
			}
			line(fmt.Sprintf("served model, captured: %s, %s", printable(c.Identity.String()), Plural(c.Cases, "case")), false)
		}
		if s.Unknown > 0 && (len(s.Captured) > 0 || s.Target != nil) {
			line(fmt.Sprintf("served model, captured: not known for %s", Plural(s.Unknown, "case")), false)
		}
		if s.Target != nil {
			line("served model, replayed: "+printable(s.Target.String()), false)
		}
	}
	if s.ChangedTo != nil {
		line("the served model changed during the run to "+printable(s.ChangedTo.String())+": its answers were not kept and no further case was started", true)
	}
}

// throughputLine says one side's rates in words.
func throughputLine(t *stats.Throughput) string {
	var parts []string
	if t.PrefillTimed > 0 {
		parts = append(parts, fmt.Sprintf("prefill %.1f tokens/s (slowest 5%%: %.1f)", t.PrefillP50, t.PrefillP95))
	}
	if t.DecodeTimed > 0 {
		parts = append(parts, fmt.Sprintf("decode %.1f tokens/s (slowest 5%%: %.1f)", t.DecodeP50, t.DecodeP95))
	}
	if t.PromptTokens > 0 {
		parts = append(parts, fmt.Sprintf("%.0f%% of prompt tokens from the cache", 100*t.CacheShare))
	}
	return strings.Join(append(parts, Plural(t.Timed, "timed call")), ", ")
}

// throughputLines gives the lines that set the captured speed beside the
// replayed speed. They inform; no exit code depends on them.
func throughputLines(t *stats.ThroughputComparison) []string {
	if t == nil {
		return nil
	}
	var lines []string
	if t.Captured != nil {
		lines = append(lines, "throughput, captured: "+throughputLine(t.Captured))
	}
	if t.Replayed != nil {
		lines = append(lines, "throughput, replayed: "+throughputLine(t.Replayed))
	}
	var ratios []string
	if t.PrefillRatio != nil {
		ratios = append(ratios, fmt.Sprintf("prefill %.2fx", *t.PrefillRatio))
	}
	if t.DecodeRatio != nil {
		ratios = append(ratios, fmt.Sprintf("decode %.2fx", *t.DecodeRatio))
	}
	if len(ratios) > 0 {
		lines = append(lines, "throughput, replayed against captured: "+strings.Join(ratios, ", ")+" (not gated)")
	}
	return lines
}

// agentLine is one agent's counts on one line.
func agentLine(n Counts, judged bool) string {
	line := fmt.Sprintf("%s, %d replayed, %d failed", Plural(n.Cases, "case"), n.Replayed, n.ReplayErrors)
	if n.NotAttempted > 0 {
		line += fmt.Sprintf(", %d not attempted", n.NotAttempted)
	}
	if !judged {
		return line
	}
	line += fmt.Sprintf("; %d equivalent, %d improved, %d regressed, %s", n.Equivalent, n.Improved, n.Regressed, Plural(n.JudgeErrors, "judge error"))
	if n.NotJudged > 0 {
		line += fmt.Sprintf(", %d not judged yet", n.NotJudged)
	}
	return line
}
