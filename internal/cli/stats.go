package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/pricing"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/report"
	"github.com/solasamuel/llmtap/internal/stats"
	"github.com/solasamuel/llmtap/internal/store"
)

// costNote says where the cost figures come from. A captured case stores
// token counts, not what was paid.
const costNote = "Cost is worked out from the token counts at the prices llmtap has today, not what was billed at the time."

func (a *app) statsCmd() *cobra.Command {
	var (
		asJSON  bool
		runID   string
		filters []string
		by      string
	)
	cmd := &cobra.Command{
		Use:   "stats",
		Short: "Show cost and latency statistics",
		Long: `Stats shows, for each model in the golden store: how many cases, their
tokens, what they cost, and how long the calls took (median and 95th
percentile; for streamed calls also the time to the first byte). Where a
server reported timings, as llama-server does, it also shows for each
model and served identity how fast prompts were read and answers written.

With --run it sets the cases of a run beside their replayed answers: what
they cost and took when captured, and what they cost and took in the run.
Only cases the run has an answer for are compared. Throughput is shown
for both where there are timings; nothing is gated on it.

` + costNote,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			var f store.Filter
			if err := applyFilters(&f, filters, time.Now()); err != nil {
				return err
			}
			if by != "" && by != "agent" {
				return exit.Usagef("--by: %q is not a grouping; use agent", by)
			}
			if runID != "" && by != "" {
				return exit.Usagef("--by groups the cases of the store; --run compares the cases of a run")
			}
			if runID != "" {
				if len(filters) > 0 {
					return exit.Usagef("--filter selects cases of the store; --run compares the cases of a run, all of them")
				}
				return a.runStats(cmd.Context(), runID, asJSON)
			}
			return a.storeStats(cmd.Context(), f, len(filters) > 0, by == "agent", asJSON)
		}),
	}
	bind(cmd.Flags(), "store", "store", "golden store to read")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	filterFlag(cmd.Flags(), &filters)
	cmd.Flags().StringVar(&by, "by", "", "group the statistics: `agent` prints the per-model rows once for each agent")
	cmd.Flags().StringVar(&runID, "run", "", "compare the cases of run `RUN_ID` with their replayed answers")
	return cmd
}

// priced fills in what a call cost when nothing was stored with it.
func priced(prices pricing.Table, name string, u model.Usage, stored *float64) *float64 {
	if u.Unknown {
		return nil // no token counts: not $0, whatever was stored or the price
	}
	if stored != nil {
		return stored
	}
	if cost, ok := prices.Cost(name, u); ok {
		return &cost
	}
	return nil
}

// storeSummary is the statistics of a set of cases: a row per model, a
// total, and throughput where the cases carry timings.
type storeSummary struct {
	Models     []stats.Group      `json:"models"`
	Total      stats.Group        `json:"total"`
	Throughput []servedThroughput `json:"throughput"`
}

// agentSummary is storeSummary for one agent's cases.
type agentSummary struct {
	Agent string `json:"agent"` // "" for the cases without a label
	storeSummary
}

func (a *app) summarise(metrics []store.Metric) storeSummary {
	prices, routed := a.prices(), a.routed()
	samples := make([]stats.Sample, len(metrics))
	for i, m := range metrics {
		samples[i] = stats.Sample{Model: m.Model, Stream: m.Stream, LatencyMs: m.LatencyMs, TTFBMs: m.TTFBMs, Usage: m.Usage,
			CostUSD: priced(prices, m.Model, m.Usage, m.CostUSD), Free: routed.Free(m.Route)}
	}
	return storeSummary{Models: stats.Summarise(samples), Total: stats.Total(samples), Throughput: throughputByServed(metrics)}
}

// print writes the summary as the table of `llmtap stats`.
func (s storeSummary) print(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tCASES\tINPUT\tOUTPUT\tCOST\tP50\tP95\tSTREAMS\tTTFB P50\tTTFB P95")
	row := func(name string, g stats.Group) {
		ttfb50, ttfb95 := "-", "-"
		if g.Streams > 0 {
			ttfb50, ttfb95 = ms(g.TTFBP50Ms), ms(g.TTFBP95Ms)
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", name, g.Cases, groupTokens(g, g.InputTokens), groupTokens(g, g.OutputTokens),
			groupCost(g), ms(g.LatencyP50Ms), ms(g.LatencyP95Ms), g.Streams, ttfb50, ttfb95)
	}
	for _, g := range s.Models {
		row(g.Model, g)
	}
	row("total", s.Total)
	return tw.Flush()
}

// byAgent splits metrics by agent: labelled agents by name, then the
// cases without a label.
func (a *app) byAgent(metrics []store.Metric) []agentSummary {
	grouped := map[string][]store.Metric{}
	for _, m := range metrics {
		grouped[m.Agent] = append(grouped[m.Agent], m)
	}
	names := make([]string, 0, len(grouped))
	for name := range grouped {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if (names[i] == "") != (names[j] == "") {
			return names[j] == ""
		}
		return names[i] < names[j]
	})
	out := make([]agentSummary, len(names))
	for i, name := range names {
		out[i] = agentSummary{Agent: name, storeSummary: a.summarise(grouped[name])}
	}
	return out
}

func (a *app) storeStats(ctx context.Context, f store.Filter, filtered, byAgent, asJSON bool) error {
	golden, err := a.readGolden(ctx)
	if err != nil {
		return err
	}
	metrics, err := golden.Metrics(ctx, f)
	if cerr := golden.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	all := a.summarise(metrics)
	var agents []agentSummary
	if byAgent {
		agents = a.byAgent(metrics)
	}
	switch {
	case asJSON && byAgent:
		return printJSON(a.stdout, struct {
			storeSummary
			Agents []agentSummary `json:"agents"`
		}{all, agents})
	case asJSON:
		return printJSON(a.stdout, all)
	case len(metrics) == 0 && filtered:
		fmt.Fprintf(a.stdout, "No cases in %s match.\n", a.cfg.Store)
		return nil
	case len(metrics) == 0:
		fmt.Fprintf(a.stdout, "No cases in %s.\n", a.cfg.Store)
		return nil
	}
	if byAgent {
		// Each agent's block is the whole of stats for its cases: the
		// table, then throughput where its cases carry timings.
		for _, s := range agents {
			fmt.Fprintf(a.stdout, "Agent %s\n", report.AgentName(s.Agent))
			if err := s.print(a.stdout); err != nil {
				return err
			}
			if err := printThroughput(a.stdout, s.Throughput); err != nil {
				return err
			}
			fmt.Fprintln(a.stdout)
		}
	} else if err := all.print(a.stdout); err != nil {
		return err
	}
	total := all.Total
	a.statsNotes(a.stdout, total.UnknownCost > total.UnknownUsage)
	usageNote(a.stdout, total.UnknownUsage)
	if total.Free > 0 && total.Free < total.Cases {
		fmt.Fprintf(a.stdout, "%s through a free route: counted at exactly $0.00, with or without token counts.\n", verbPlural(total.Free, "call went", "calls went"))
	}
	if byAgent {
		return nil
	}
	return printThroughput(a.stdout, all.Throughput)
}

// usageNote explains the marks left by calls that carried no usage.
func usageNote(w io.Writer, n int) {
	if n > 0 {
		fmt.Fprintf(w, "%s no token counts (the response carried no usage): not in the token sums, and of unknown cost. A Chat Completions stream reports usage only when the request sets stream_options.include_usage.\n",
			verbPlural(n, "call has", "calls have"))
	}
}

// groupTokens is a token sum for a table: "unknown" when no call in the
// group carried counts, and marked "+?" when only some did.
func groupTokens(g stats.Group, n int64) string {
	switch {
	case g.Cases > 0 && g.UnknownUsage == g.Cases:
		return "unknown"
	case g.UnknownUsage > 0:
		return fmt.Sprintf("%d +?", n)
	}
	return strconv.FormatInt(n, 10)
}

func (a *app) statsNotes(w io.Writer, unknown bool) {
	fmt.Fprintf(w, "\nINPUT and OUTPUT are tokens. P50 and P95 are the median and the 95th percentile of how long a call took.\n%s\n", costNote)
	if unknown {
		fmt.Fprintf(w, "Where a cost is unknown or has \"+?\", some calls are on a model with no price; %s.\n", pricingHint)
	}
}

// groupCost is a group's cost for a table. What is unknown is shown as
// unknown: "+?" after a sum says some calls are not in it.
func groupCost(g stats.Group) string {
	switch {
	case g.Cases == 0:
		return "-"
	case g.Free == g.Cases:
		return report.FreeCost
	case g.UnknownCost == g.Cases:
		return "unknown"
	case g.UnknownCost > 0:
		return formatUSD(g.CostUSD) + " +?"
	}
	return formatUSD(g.CostUSD)
}

// ms shows a duration given in milliseconds.
func ms(v int64) string {
	d := time.Duration(v) * time.Millisecond
	if d < time.Second {
		return fmt.Sprintf("%dms", v)
	}
	return d.Round(10 * time.Millisecond).String()
}

// comparison is one captured model and what it was replayed as.
type comparison struct {
	Model       string      `json:"model"`
	ReplayModel string      `json:"replay_model"`
	Captured    stats.Group `json:"captured"`
	Replayed    stats.Group `json:"replayed"`
}

func (a *app) runStats(ctx context.Context, id string, asJSON bool) error {
	if a.cfg.Store == "" {
		return errRequired("store")
	}
	if _, err := os.Stat(a.runsPath()); errors.Is(err, os.ErrNotExist) {
		return exit.Usagef("no run %s: there is no run store at %s; llmtap runs lists the runs", id, a.runsPath())
	}
	runs, err := store.OpenRuns(ctx, a.runsPath(), store.ReadOnly)
	if err != nil {
		return err
	}
	defer func() { _ = runs.Close() }()
	run, err := runs.Run(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return exit.Usagef("no run %s in %s; llmtap runs lists them", id, a.runsPath())
	}
	if err != nil {
		return err
	}
	results, err := runs.Results(ctx, id)
	if err != nil {
		return err
	}
	golden, err := a.readGolden(ctx)
	if err != nil {
		return err
	}
	var metrics []store.Metric
	if len(run.CaseIDs) > 0 {
		metrics, err = golden.Metrics(ctx, store.Filter{IDs: run.CaseIDs})
	}
	if cerr := golden.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	captured := make(map[int64]store.Metric, len(metrics))
	for _, m := range metrics {
		captured[m.ID] = m
	}

	// A case is compared only if the run has an answer for it and it is
	// still in the golden store: both columns then cover the same cases.
	prices, routed := a.prices(), a.routed()
	type pair struct{ model, replayed string }
	before, after := map[pair][]stats.Sample{}, map[pair][]stats.Sample{}
	var order []pair
	compared := 0
	var capturedTimings, replayedTimings []model.Timings
	for _, res := range results {
		m, ok := captured[res.CaseID]
		if !ok || res.Status != store.ResultOK {
			continue
		}
		compared++
		if m.Timings != nil {
			capturedTimings = append(capturedTimings, *m.Timings)
		}
		if res.Timings != nil {
			replayedTimings = append(replayedTimings, *res.Timings)
		}
		key := pair{m.Model, replay.ReplayModel(model.Case{Model: m.Model}, run.Override)}
		if _, seen := before[key]; !seen {
			order = append(order, key)
		}
		before[key] = append(before[key], stats.Sample{Model: m.Model, Stream: m.Stream, LatencyMs: m.LatencyMs, TTFBMs: m.TTFBMs, Usage: m.Usage,
			CostUSD: priced(prices, m.Model, m.Usage, m.CostUSD), Free: routed.Free(m.Route)})
		after[key] = append(after[key], stats.Sample{Model: key.replayed, LatencyMs: res.LatencyMs, Usage: res.Usage, CostUSD: res.CostUSD, Free: res.Free})
	}
	rows := []comparison{}
	var allBefore, allAfter []stats.Sample
	throughput := stats.CompareThroughput(capturedTimings, replayedTimings)
	for _, key := range order {
		rows = append(rows, comparison{Model: key.model, ReplayModel: key.replayed,
			Captured: stats.Total(before[key]), Replayed: stats.Total(after[key])})
		allBefore, allAfter = append(allBefore, before[key]...), append(allAfter, after[key]...)
	}
	total := comparison{Captured: stats.Total(allBefore), Replayed: stats.Total(allAfter)}
	if asJSON {
		return printJSON(a.stdout, struct {
			RunID    string       `json:"run_id"`
			Cases    int          `json:"cases"`
			Compared int          `json:"compared"`
			Models   []comparison `json:"models"`
			Total    comparison   `json:"total"`
			// Throughput is absent when no compared call carries timings.
			Throughput *stats.ThroughputComparison `json:"throughput,omitempty"`
		}{run.ID, len(run.CaseIDs), compared, rows, total, throughput})
	}
	fmt.Fprintf(a.stdout, "Run %s (%s): %d of %s compared; a case is compared when the run has an answer for it.\n\n",
		run.ID, describeOverride(run.Override), compared, plural(len(run.CaseIDs), "case"))
	if compared == 0 {
		return nil
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tCASES\t\tCOST\tOUTPUT\tP50\tP95")
	row := func(name string, c comparison) {
		fmt.Fprintf(tw, "%s\t%d\tCAPTURED\t%s\t%s\t%s\t%s\n", name, c.Captured.Cases, groupCost(c.Captured), groupTokens(c.Captured, c.Captured.OutputTokens), ms(c.Captured.LatencyP50Ms), ms(c.Captured.LatencyP95Ms))
		fmt.Fprintf(tw, "\t\tREPLAYED\t%s\t%s\t%s\t%s\n", groupCost(c.Replayed), groupTokens(c.Replayed, c.Replayed.OutputTokens), ms(c.Replayed.LatencyP50Ms), ms(c.Replayed.LatencyP95Ms))
	}
	for _, c := range rows {
		name := c.Model
		if c.ReplayModel != c.Model {
			name += " → " + c.ReplayModel
		}
		row(name, c)
	}
	row("total", total)
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "\nOUTPUT is output tokens. P50 and P95 are the median and the 95th percentile of how long a call took.\n%s\n", costNote)
	fmt.Fprintln(a.stdout, "Latency is not like for like when the captured calls were streamed or made from another network: read it as a rough guide.")
	if total.Captured.UnknownCost+total.Replayed.UnknownCost > 0 {
		fmt.Fprintf(a.stdout, "Where a cost is unknown or has \"+?\", some calls are on a model with no price; %s.\n", pricingHint)
	}
	return printComparedThroughput(a.stdout, throughput)
}
