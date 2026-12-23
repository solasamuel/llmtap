package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/gate"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/report"
	"github.com/solasamuel/llmtap/internal/store"
)

// reportFlags are the flags that shape a report. `llmtap replay` and
// `llmtap report` share them, so that a run is reported the same way
// when it finishes and when it is looked at again.
type reportFlags struct {
	verbose bool

	failOn         string
	minScore       float64
	maxRegressions int
	maxErrors      int

	jsonFile, junitFile, mdFile string

	minScoreSet bool
	gateFlag    string // the first flag given that gates on regressions; "" if none was
}

func (f *reportFlags) register(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(&f.verbose, "verbose", false, "quote the captured and the new answer under each regression")
	fs.StringVar(&f.failOn, "fail-on", gate.FailOnRegressed, "what exits 1: `regressed` or none")
	fs.Float64Var(&f.minScore, "min-score", 0, "exit 1 when any verdict scores below `X` (0 to 1)")
	fs.IntVar(&f.maxRegressions, "max-regressions", 0, "tolerate up to `N` regressed cases")
	fs.IntVar(&f.maxErrors, "max-errors", 0, "tolerate up to `N` cases that could not be replayed or judged")
	fs.StringVar(&f.jsonFile, "report-json", "", "also write the report to `FILE` as JSON (schema: llmtap report --schema)")
	fs.StringVar(&f.junitFile, "report-junit", "", "also write the report to `FILE` as JUnit XML: a regression is a failure")
	fs.StringVar(&f.mdFile, "report-md", "", "also write a Markdown summary to `FILE`, for a pull-request comment")
}

// read notes which gate flags were given, and refuses a policy that
// cannot be meant. It is called before anything is sent.
func (f *reportFlags) read(cmd *cobra.Command) error {
	f.minScoreSet = cmd.Flags().Changed("min-score")
	for _, name := range []string{"fail-on", "min-score", "max-regressions"} {
		if cmd.Flags().Changed(name) {
			f.gateFlag = name
			break
		}
	}
	if err := f.policy().Validate(); err != nil {
		return exit.WithKind(exit.KindUsage, err)
	}
	return nil
}

func (f reportFlags) policy() gate.Policy {
	p := gate.Policy{FailOn: f.failOn, MaxRegressions: f.maxRegressions, MaxErrors: f.maxErrors}
	if f.minScoreSet {
		p.MinScore = &f.minScore
	}
	return p
}

// errBaselineGate refuses a regression gate on a baseline run.
func errBaselineGate(flag string) error {
	return exit.Usagef("--%s cannot be used on a baseline run: nothing was changed, so what the judge calls a regression there is its noise, which the run measures and does not gate on", flag)
}

func (a *app) reportCmd() *cobra.Command {
	var f reportFlags
	printSchema := false
	cmd := &cobra.Command{
		Use:   "report [RUN_ID]",
		Short: "Show the report of a past run again",
		Long: `Report renders a run from the run store again: the latest run, or the one
named. Nothing is sent to any provider. llmtap runs lists the runs.

The gate is applied again, with the flags given here, and decides the exit
code as it does for replay: 1 for regressions, 3 for errors or a run that
did not finish.

The golden store is read for the cases the run replayed.`,
		Args: cobra.MaximumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			if printSchema {
				_, err := a.stdout.Write(report.Schema())
				return err
			}
			if err := f.read(cmd); err != nil {
				return err
			}
			id := ""
			if len(args) == 1 {
				id = args[0]
			}
			return a.report(cmd.Context(), id, f)
		}),
	}
	bind(cmd.Flags(), "store", "store", "golden store the run replayed from")
	f.register(cmd)
	cmd.Flags().BoolVar(&printSchema, "schema", false, "print the JSON Schema of --report-json and do nothing else")
	return cmd
}

// report renders a stored run. It opens both stores read-only.
func (a *app) report(ctx context.Context, id string, f reportFlags) error {
	if a.cfg.Store == "" {
		return errRequired("store")
	}
	if _, err := os.Stat(a.runsPath()); errors.Is(err, os.ErrNotExist) {
		return exit.Usagef("no runs: there is no run store at %s", a.runsPath())
	}
	runs, err := store.OpenRuns(ctx, a.runsPath(), store.ReadOnly)
	if err != nil {
		return err
	}
	defer func() { _ = runs.Close() }()
	if id == "" {
		latest, err := runs.Runs(ctx, 1)
		if err != nil {
			return err
		}
		if len(latest) == 0 {
			return exit.Usagef("no runs in %s", a.runsPath())
		}
		id = latest[0].ID
	}
	run, err := runs.Run(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return exit.Usagef("no run %s in %s; llmtap runs lists them", id, a.runsPath())
	}
	if err != nil {
		return err
	}
	// Cases deleted from the golden store since the run are reported
	// without their model: the run's own figures do not depend on them.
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
	switch {
	case f.gateFlag != "" && run.JudgeModel == "":
		return exit.Usagef("run %s was not judged, so --%s has nothing to apply to", run.ID, f.gateFlag)
	case f.gateFlag != "" && run.Override.IsZero():
		return errBaselineGate(f.gateFlag)
	}
	rep, err := a.buildReport(ctx, runs, run.ID, cases, f.policy())
	if err != nil {
		return err
	}
	return a.deliver(rep, f, "")
}

// deliver prints a report, writes the report files that were asked for,
// and returns the gate's decision. A file that cannot be written is an
// error of its own, and it never hides a regression: the gate's exit
// code stands and the message names both.
func (a *app) deliver(rep report.Report, f reportFlags, lead string) error {
	report.Text(a.stdout, rep, report.TextOptions{Color: report.UseColor(isTerminal(a.stdout), a.env), Verbose: f.verbose})
	var failed []string
	for _, out := range []struct {
		flag, path string
		write      func(io.Writer) error
	}{
		{"--report-json", f.jsonFile, func(w io.Writer) error { return report.JSON(w, rep) }},
		{"--report-junit", f.junitFile, func(w io.Writer) error { return report.JUnit(w, rep) }},
		{"--report-md", f.mdFile, func(w io.Writer) error { report.Markdown(w, rep); return nil }},
	} {
		if out.path == "" {
			continue
		}
		var b bytes.Buffer
		err := out.write(&b)
		if err == nil {
			err = os.WriteFile(out.path, b.Bytes(), 0o644) //nolint:gosec // a report is made to be read by other tools
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", out.flag, err))
		}
	}
	verdict := gateError(rep, lead)
	switch {
	case len(failed) == 0:
		return verdict
	case verdict == nil:
		return exit.Runtimef("%s", strings.Join(failed, "; "))
	}
	kind, _ := exit.KindOf(verdict)
	return exit.WithKind(kind, fmt.Errorf("%w; also, a report could not be written: %s", verdict, strings.Join(failed, "; ")))
}

// gateError is the gate's decision as the command's result: nil when the
// run passes. lead says how a run that has just stopped came to stop.
func gateError(rep report.Report, lead string) error {
	if rep.Gate.Passed {
		return nil
	}
	msg := lead + fmt.Sprintf("run %s: %s", rep.Run.ID, strings.Join(rep.Gate.Reasons, "; "))
	if rep.Run.Status != store.RunComplete {
		msg += "; continue it with: llmtap replay --resume " + rep.Run.ID
	}
	if rep.Gate.Exit == exit.Regression {
		return exit.Regressionf("%s", msg)
	}
	return exit.Runtimef("%s", msg)
}

// buildReport reads a run back from the run store and makes its report.
// A run that has just finished is reported this way too, so the report
// printed then and the one rendered later cannot differ.
func (a *app) buildReport(ctx context.Context, runs *store.Runs, id string, cases []model.Case, policy gate.Policy) (report.Report, error) {
	run, err := runs.Run(ctx, id)
	if err != nil {
		return report.Report{}, err
	}
	results, err := runs.Results(ctx, id)
	if err != nil {
		return report.Report{}, err
	}
	verdicts, err := runs.Verdicts(ctx, id)
	if err != nil {
		return report.Report{}, err
	}
	engine, _, err := a.newEngine()
	if err != nil {
		return report.Report{}, err
	}
	in := report.Input{
		Run: run, Results: results, Verdicts: verdicts, Cases: cases, Policy: policy,
		Changes:  changeLines(run.Override, cases, a.sentOverride(run)),
		Original: func(c model.Case) string { return judge.RenderOutput(c.Output) },
		Answer: func(c model.Case, res store.Result) string {
			ad, ok := adapters().ByName(c.Provider)
			if !ok {
				return ""
			}
			answer, _, err := ad.ParseResponse(res.Response)
			if err != nil {
				return ""
			}
			return judge.RenderOutput(answer)
		},
		StopReason: func(c model.Case, res store.Result) string {
			ad, ok := adapters().ByName(c.Provider)
			if !ok {
				return ""
			}
			answer, _, err := ad.ParseResponse(res.Response)
			if err != nil {
				return ""
			}
			return judge.StopName(answer)
		},
		// Replies are stored as they arrived. What a report quotes from
		// them goes through the same rules as a captured case.
		Scrub: func(s string) string {
			clean, _ := engine.Text(s)
			return clean
		},
	}
	if w := stalePrices(); w != "" {
		in.Warnings = append(in.Warnings, w)
	}
	if run.JudgeModel != "" {
		if jm, err := judge.ParseModel(run.JudgeModel); err == nil {
			if w := sameModelWarning(jm, cases, run.Override); w != "" {
				in.Warnings = append(in.Warnings, w)
			}
		}
	}
	return report.Build(in), nil
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// sameModelWarning says when the judge is also the model under test, or
// "" when it is not.
func sameModelWarning(jm judge.Model, cases []model.Case, o model.Override) string {
	if jm.Route != "" {
		// Whether a judge on a route is the model under test depends on
		// what the route was serving; the run keeps that as a note.
		return ""
	}
	same := 0
	for _, c := range cases {
		if judge.SameModel(replay.ReplayModel(c, o), jm.Name) {
			same++
		}
	}
	if same == 0 {
		return ""
	}
	return fmt.Sprintf("the judge (%s) is the same model as the one under test for %d of the %s; a model tends to favour its own output, so choose another with --judge-model",
		jm, same, plural(len(cases), "case"))
}

// changeLines says how the requests of a run differ from the captured
// ones, a line per change: without it, a reader cannot tell what the run
// compared. No lines: nothing was changed.
// sentOverride gives, for each case of a run, the override its request
// was built with: the run's, less the temperature where that was only a
// wish and the model does not take one.
func (a *app) sentOverride(run store.Run) func(model.Case) model.Override {
	if _, set := run.Override.Params["temperature"]; !set || !run.Compat.SoftTemperature {
		return nil
	}
	accepts := a.accepts()
	without := run.Override
	without.Params = maps.Clone(run.Override.Params)
	delete(without.Params, "temperature")
	return func(c model.Case) model.Override {
		if c.Provider == "anthropic" && !accepts(replay.ReplayModel(c, run.Override)).Sampling {
			return without
		}
		return run.Override
	}
}

func changeLines(o model.Override, cases []model.Case, sent func(model.Case) model.Override) []string {
	var lines []string
	if o.Prompt != nil {
		was := "several prompts"
		if len(cases) > 0 {
			was = cases[0].PromptFP
		}
		lines = append(lines, fmt.Sprintf("system prompt replaced (%s, was %s, now %s)", plural(len(cases), "case"), was, model.PromptFingerprint(*o.Prompt)))
	}
	for _, p := range o.PromptPatch {
		lines = append(lines, fmt.Sprintf("system prompt edited: %q → %q", p.Find, p.Replace))
	}
	if o.ExpectServed != "" {
		lines = append(lines, fmt.Sprintf("served model expected to be %s; the requests are sent as captured", defang(o.ExpectServed)))
	}
	if sent == nil {
		sent = func(model.Case) model.Override { return o }
	}
	changes := replay.ParamChangesFunc(cases, sent)
	name, value := 0, 0
	for _, c := range changes {
		name = max(name, len(c.Name))
		value = max(value, len([]rune(c.From+" → "+c.To)))
	}
	for _, c := range changes {
		change := c.From + " → " + c.To
		lines = append(lines, fmt.Sprintf("%-*s   %s%s   %s", name, c.Name, change, strings.Repeat(" ", value-len([]rune(change))), plural(c.Cases, "case")))
	}
	return lines
}
