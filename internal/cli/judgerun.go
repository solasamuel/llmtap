package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/store"
)

type judgeRunFlags struct {
	dryRun           bool
	strictJudge      bool
	allowUnknownCost bool
	report           reportFlags
}

func (a *app) judgeCmd() *cobra.Command {
	var f judgeRunFlags
	cmd := &cobra.Command{
		Use:   "judge RUN_ID",
		Short: "Judge the stored answers of a run",
		Long: `Judge compares the stored answers of a run with the captured ones, for the
answers that have no verdict yet, and reports the run as replay --judge
would: a regression exits 1, and a judge error is never a pass. Nothing is
replayed: a case the run has no answer for stays as it is.

It is for a machine that cannot hold the model under test and the judge at
once: replay with one model loaded, load the other, then judge. It can be
run again after an interrupt or a cost cap and carries on where it stopped.

A run has one judge and one version of the judge prompt: a run already
judged by another judge is refused.`,
		Args: cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			if err := f.report.read(cmd); err != nil {
				return err
			}
			return a.judgeRun(cmd.Context(), args[0], f)
		}),
	}
	fs := cmd.Flags()
	bind(fs, "store", "store", "golden store the run's cases are in")
	bind(fs, "judge-model", "judge.model", "the judge: `provider:model`, a model id, or route:NAME[/MODEL] for a judge on a configured route (default: the run's judge, or a current Claude model that is not under test)")
	bind(fs, "judge-votes", "judge.votes", "ask the judge this many times per case and take the majority (default 1)")
	fs.BoolVar(&f.strictJudge, "strict-judge", false, "refuse when the judge is the same model as the one under test, or is a judge on a route that judge-check never measured or found below judge.min_agreement")
	bind(fs, "concurrency", "replay.concurrency", "judge calls in flight at once (default 4)")
	bind(fs, "timeout", "replay.timeout", "give up on a judge call after this long (default 2m)")
	fs.BoolVar(&f.dryRun, "dry-run", false, "say what would be judged and what it would cost, and send nothing")
	bind(fs, "max-cost", "replay.max_cost_usd", "stop judging once the judge calls of this invocation have cost this many `USD` (default: no cap)")
	fs.BoolVar(&f.allowUnknownCost, "allow-unknown-cost", false, "with --max-cost, use a judge that has no price; its calls do not count towards the cap")
	bind(fs, "replay-upstream", "replay.upstream", "send judge calls to this gateway or test server instead of the provider")
	f.report.register(cmd)
	return cmd
}

// judgeRun judges the answers of a stored run that have no verdict.
func (a *app) judgeRun(ctx context.Context, id string, f judgeRunFlags) error {
	if a.cfg.Store == "" {
		return errRequired("store")
	}
	if _, err := os.Stat(a.runsPath()); errors.Is(err, os.ErrNotExist) {
		return exit.Usagef("no run %s: there is no run store at %s", id, a.runsPath())
	}
	runs, err := store.OpenRuns(ctx, a.runsPath(), store.ReadWrite)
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
	results, err := runs.Results(ctx, run.ID)
	if err != nil {
		return err
	}
	done := map[int64]bool{}
	answers := map[int64]store.Result{}
	for _, res := range results {
		if res.Status == store.ResultOK {
			done[res.CaseID], answers[res.CaseID] = true, res
		}
	}

	golden, err := a.readGolden(ctx)
	if err != nil {
		return err
	}
	var cases []model.Case
	if len(run.CaseIDs) > 0 {
		cases, err = golden.Cases(ctx, store.Filter{IDs: run.CaseIDs})
		cases = replay.MapModels(cases, run.Compat.ModelMap)
	}
	if cerr := golden.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if len(cases) != len(run.CaseIDs) {
		return exit.Runtimef("run %s covers %d cases, but only %d of them are in %s: it cannot be judged against this store",
			run.ID, len(run.CaseIDs), len(cases), a.cfg.Store)
	}

	// One judge and one prompt version per run: verdicts from two judges
	// do not add up.
	var jm *judge.Model
	sameWarning := ""
	if run.JudgeModel != "" {
		kept, err := judge.ParseModel(run.JudgeModel)
		if err != nil {
			return err
		}
		if a.cfg.Judge.Model != "" {
			if asked, err := judge.ParseModel(a.cfg.Judge.Model); err != nil || asked != kept {
				return exit.Usagef("run %s is judged by %s, and a run keeps its judge: %s cannot add to its verdicts. Leave --judge-model out to carry on with %s, or replay again for a run to judge with another",
					run.ID, kept, a.cfg.Judge.Model, kept)
			}
		}
		if run.JudgePromptHash != judge.PromptHash() {
			return exit.Usagef("run %s was judged with another version of the judge prompt (%s; this llmtap uses %s); its verdicts cannot be added to. Start a new run",
				run.ID, run.JudgePromptHash, judge.PromptHash())
		}
		jm = &kept
	} else if jm, sameWarning, err = a.chooseJudge(cases, run.Override, f.strictJudge); err != nil {
		return err
	}
	if flag := f.report.gateFlag; flag != "" && run.Override.IsZero() {
		return errBaselineGate(flag)
	}

	judged := map[int64]bool{}
	verdicts, err := runs.Verdicts(ctx, run.ID)
	if err != nil {
		return err
	}
	for _, v := range verdicts {
		if v.Status == store.VerdictOK {
			judged[v.CaseID] = true
		}
	}
	var unjudged []model.Case
	for _, c := range cases {
		if done[c.ID] && !judged[c.ID] {
			unjudged = append(unjudged, c)
		}
	}
	se := session{runs: runs, run: run, cases: cases, done: done, judged: judged, prices: a.prices(), judge: jm, judgeOnly: true, report: f.report,
		maxCost: a.cfg.Replay.MaxCostUSD, progress: nil}
	estimate := estimateJudge(unjudged, jm, a.judgePrice(jm), a.cfg.Judge.Votes)
	if f.dryRun {
		fmt.Fprintf(a.stdout, "Run %s: %s to judge with %s (%s in the run, %d with an answer, %d already judged)\n",
			run.ID, plural(len(unjudged), "answer"), jm, plural(len(cases), "case"), len(done), len(judged))
		switch {
		case len(unjudged) == 0:
		case !estimate.priced:
			fmt.Fprintf(a.stdout, "  estimated judge cost: unknown; no price for %s (%s); %s\n", jm.Name, plural(estimate.calls, "call"), pricingHint)
		default:
			fmt.Fprintf(a.stdout, "  estimated judge cost: up to %s (%s; answers identical to the captured ones are not sent)\n", formatUSD(estimate.costUSD), plural(estimate.calls, "call"))
		}
		if sameWarning != "" {
			fmt.Fprintf(a.stdout, "  Warning: %s.\n", sameWarning)
		}
		fmt.Fprintln(a.stdout, "  dry run: nothing was sent")
		return nil
	}
	if len(unjudged) == 0 {
		if run.JudgeModel == "" {
			se.judge = nil // nothing was judged: the run stays without a judge
		}
		fmt.Fprintf(a.stdout, "Run %s has nothing left to judge.\n\n", run.ID)
		return a.execute(ctx, se)
	}
	if err := a.checkCap(replay.Estimated{Unknown: map[string]int{}}, estimate, f.allowUnknownCost); err != nil {
		return err
	}
	// The judge is shown the cases: the private ones only on a local host.
	if err := a.checkEgress(ctx, nil, unjudged, jm); err != nil {
		return err
	}
	if se.client, _, err = a.client(ctx, nil, jm); err != nil {
		return err
	}
	if se.jd, err = a.judging(*jm); err != nil {
		return err
	}
	// The pre-flight has the answers to hand: they are parsed as the
	// judge will read them.
	newAnswers := map[int64]model.Output{}
	for _, c := range unjudged {
		if ad, ok := adapters().ByName(c.Provider); ok {
			if answer, _, err := ad.ParseResponse(answers[c.ID].Response); err == nil {
				newAnswers[c.ID] = answer
			}
		}
	}
	if err := a.settle(ctx, se.jd, judgeInputs(unjudged, newAnswers)); err != nil {
		return err
	}
	if run.JudgeModel == "" {
		// A judge on a route may be the model the run was replayed
		// against, or another one loaded since: what the route serves
		// now is compared with what the run recorded.
		if jm.Route != "" {
			sameWarning = a.sameRouteWarning(*jm, cases, func() bool {
				return run.TargetIdentity != nil && se.jd.served != nil && !se.jd.served.Equal(*run.TargetIdentity)
			})
		}
		if err := a.adoptJudge(ctx, &se, f.strictJudge, sameWarning); err != nil {
			return err
		}
	}
	a.log.Info("judging", "run", run.ID, "to_judge", len(unjudged), "judge", se.jd.identity)
	return a.execute(ctx, se)
}
