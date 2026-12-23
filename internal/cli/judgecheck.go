package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/statedir"
	"github.com/solasamuel/llmtap/internal/store"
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
measures that.

The result is recorded in the run store, by judge and version of the judge
prompt. For a judge on a route the judge is the route together with the
model it is serving; a run with such a judge prints the last agreement
recorded for it, and --strict-judge requires judge.min_agreement.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			jm := judge.DefaultModel(nil)
			if a.cfg.Judge.Model != "" {
				var err error
				if jm, err = judge.ParseModel(a.cfg.Judge.Model); err != nil {
					return exit.WithKind(exit.KindUsage, err)
				}
			}
			jd, err := a.judging(jm)
			if err != nil {
				return err
			}
			client, _, err := a.client(cmd.Context(), nil, &jm)
			if err != nil {
				return err
			}
			pairs := judge.Calibration()
			inputs := make([]judge.Input, len(pairs))
			for i, p := range pairs {
				inputs[i] = p.Input()
			}
			if err := a.settle(cmd.Context(), jd, inputs); err != nil {
				return err
			}
			report, err := jd.build(a, client).Check(cmd.Context(), pairs, a.cfg.Replay.Concurrency)
			if err != nil {
				return err
			}
			// What was found is kept, by judge and prompt version: a run
			// with this judge can then say how far it is to be trusted.
			if err := a.recordJudgeCheck(cmd.Context(), jd, report); err != nil {
				return err
			}

			w := a.stdout
			fmt.Fprintf(w, "Judge %s, prompt %s, on %d labelled pairs\n", jd.identity, judge.PromptHash(), report.Pairs)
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
	bind(fs, "judge-model", "judge.model", "the judge to check: `provider:model`, a model id, or route:NAME[/MODEL] for a judge on a configured route (default: the default judge)")
	bind(fs, "judge-votes", "judge.votes", "ask the judge this many times per pair and take the majority (default 1)")
	bind(fs, "concurrency", "replay.concurrency", "judge calls in flight at once (default 4)")
	bind(fs, "timeout", "replay.timeout", "give up on a judge call after this long (default 2m)")
	bind(fs, "replay-upstream", "replay.upstream", "send judge calls to this gateway or test server instead of the provider")
	return cmd
}

// recordJudgeCheck stores what a judge-check found.
func (a *app) recordJudgeCheck(ctx context.Context, jd *judgeUse, report judge.Report) error {
	if err := statedir.Ensure(a.cfg.StateDir); err != nil {
		return err
	}
	runs, err := store.OpenRuns(ctx, a.runsPath(), store.ReadWrite)
	if err != nil {
		return err
	}
	err = runs.SaveCalibration(context.WithoutCancel(ctx), store.Calibration{Kind: store.CalibrationJudgeCheck, JudgeIdentity: jd.identity,
		JudgePromptHash: judge.PromptHash(), LabelsSHA256: judge.CalibrationSHA256(), N: report.Pairs, Agreement: report.Agreed})
	if cerr := runs.Close(); err == nil {
		err = cerr
	}
	return err
}
