package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/judge"
)

func (a *app) judgeCheckCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "judge-check",
		Short: "Check a judge against pairs of answers with known verdicts",
		Long: `Judge-check runs the judge over a small set of answer pairs that ship with
llmtap, each labelled by hand, and reports how often the judge agrees with
the label on the question that matters: is this a regression?

It shows whether a judge model can be trusted with the obvious. It does not
show how the judge does on your own traffic: replay --baseline --judge
measures that.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			jm := judge.DefaultModel(nil)
			if a.cfg.Judge.Model != "" {
				var err error
				if jm, err = judge.ParseModel(a.cfg.Judge.Model); err != nil {
					return exit.WithKind(exit.KindUsage, err)
				}
			}
			client, _, err := a.client(cmd.Context(), nil, &jm)
			if err != nil {
				return err
			}
			prices := a.prices()
			j := &judge.Judge{Client: client, Adapters: adapters(), Model: jm,
				PinTemperature: a.cfg.Judge.TemperatureZero, Votes: a.cfg.Judge.Votes, Price: prices.Cost}
			pairs := judge.Calibration()
			report, err := j.Check(cmd.Context(), pairs, a.cfg.Replay.Concurrency)
			if err != nil {
				return err
			}

			w := a.stdout
			fmt.Fprintf(w, "Judge %s, prompt %s, on %d labelled pairs\n", jm, judge.PromptHash(), report.Pairs)
			judged := report.Pairs - report.Errors
			if judged > 0 {
				fmt.Fprintf(w, "Agreement: %d of %d (%.0f%%) on whether a pair is a regression\n", report.Agreed, judged, 100*float64(report.Agreed)/float64(judged))
			}
			cost := formatUSD(report.CostUSD)
			if !report.CostKnown {
				cost = fmt.Sprintf("unknown (no price for %s; %s)", jm.Name, pricingHint)
			}
			fmt.Fprintf(w, "  %s, cost: %s\n", plural(report.Calls, "judge call"), cost)
			if len(report.Disagreed) > 0 {
				fmt.Fprintln(w, "\nDisagreed:")
				for _, d := range report.Disagreed {
					fmt.Fprintf(w, "  %s: labelled %s, judged %s\n", d.Pair.ID, d.Pair.Label, d.Result.Outcome)
					fmt.Fprintf(w, "      label: %s\n      judge: %s\n", d.Pair.Why, d.Result.Reason)
				}
			}
			if len(report.Failed) > 0 {
				fmt.Fprintln(w, "\nNo verdict:")
				for _, d := range report.Failed {
					fmt.Fprintf(w, "  %s: no verdict: %s\n", d.Pair.ID, d.Result.Error)
				}
				return exit.Runtimef("%d of %d pairs could not be judged", report.Errors, report.Pairs)
			}
			return nil
		}),
	}
	fs := cmd.Flags()
	bind(fs, "judge-model", "judge.model", "the judge to check: `provider:model`, or a model id (default: the default judge)")
	bind(fs, "judge-votes", "judge.votes", "ask the judge this many times per pair and take the majority (default 1)")
	bind(fs, "concurrency", "replay.concurrency", "judge calls in flight at once (default 4)")
	bind(fs, "timeout", "replay.timeout", "give up on a judge call after this long (default 2m)")
	bind(fs, "replay-upstream", "replay.upstream", "send judge calls to this gateway or test server instead of the provider")
	return cmd
}
