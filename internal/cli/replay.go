package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/pricing"
	"github.com/solasamuel/llmtap/internal/provider"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/statedir"
	"github.com/solasamuel/llmtap/internal/store"
)

// runsFile is the run store inside the state directory.
const runsFile = "runs.db"

func (a *app) runsPath() string { return filepath.Join(a.cfg.StateDir, runsFile) }

// replayFlags are the flags of `llmtap replay` that are not configuration.
type replayFlags struct {
	prompt          string
	patches, params []string
	model           string
	temperatureZero bool
	baseline        bool

	promptID string
	filters  []string
	ids      []string
	limit    int
	sample   int
	seed     uint64

	dryRun           bool
	allowUnknownCost bool
	resume           string

	judge         bool
	strictJudge   bool
	judgeModelSet bool // --judge-model was given on the command line
}

// startOnly are the flags that describe a new run. A resumed run already
// has its override and its cases, so none of them may be given with
// --resume.
var startOnly = []string{"prompt", "prompt-patch", "model", "param", "temperature-zero", "baseline",
	"prompt-id", "filter", "ids", "limit", "sample", "seed", "dry-run"}

func (a *app) replayCmd() *cobra.Command {
	var f replayFlags
	cmd := &cobra.Command{
		Use:   "replay",
		Short: "Replay captured cases against a changed prompt, model or parameters",
		Long: `Replay sends captured cases to the provider again, changed as the flags say,
and stores the answers in the run store (runs.db in the state directory).
The golden store is only read.

Say what to change with --prompt, --prompt-patch, --model and --param, or
pass --baseline to send the cases exactly as they were captured.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			f.judgeModelSet = cmd.Flags().Changed("judge-model")
			if f.strictJudge && !f.judge {
				return exit.Usagef("--strict-judge needs --judge")
			}
			if f.resume == "" {
				return a.replay(cmd.Context(), f)
			}
			for _, name := range startOnly {
				if cmd.Flags().Changed(name) {
					return exit.Usagef("--resume continues a run as it was started and cannot be combined with --%s", name)
				}
			}
			return a.resume(cmd.Context(), f)
		}),
	}
	fs := cmd.Flags()
	bind(fs, "store", "store", "golden store to replay from")

	fs.StringVar(&f.prompt, "prompt", "", "replace the system prompt with the contents of `FILE`")
	fs.StringArrayVar(&f.patches, "prompt-patch", nil, "edit the system prompt in place: `'old=>new'` (repeatable)")
	fs.StringVar(&f.model, "model", "", "replay on this model")
	fs.StringArrayVar(&f.params, "param", nil, "set a request parameter: `name=value`, the value as JSON; null removes it (repeatable)")
	fs.BoolVar(&f.temperatureZero, "temperature-zero", false, "send temperature 0, unless --param sets temperature")
	fs.BoolVar(&f.baseline, "baseline", false, "replay the cases unchanged")

	fs.StringVar(&f.promptID, "prompt-id", "", "only cases with this system prompt `FINGERPRINT` (see llmtap prompts)")
	fs.StringArrayVar(&f.filters, "filter", nil, "only matching cases: `key=value` with key provider, model, tag, text, since or until (repeatable)")
	fs.StringSliceVar(&f.ids, "ids", nil, "only these case `IDS`, comma-separated")
	fs.IntVar(&f.limit, "limit", 0, "replay at most `N` cases (0: all)")
	fs.IntVar(&f.sample, "sample", 0, "replay a random sample of `N` cases (0: all)")
	fs.Uint64Var(&f.seed, "seed", 1, "seed for --sample; the same seed picks the same cases")

	bind(fs, "concurrency", "replay.concurrency", "requests in flight at once (default 4)")
	bind(fs, "rps", "replay.rps", "start at most this many requests a second (default: no limit)")
	bind(fs, "timeout", "replay.timeout", "give up on a request after this long (default 2m)")
	fs.BoolVar(&f.dryRun, "dry-run", false, "say what would be replayed and what it would cost, and send nothing")
	bind(fs, "max-cost", "replay.max_cost_usd", "stop starting new cases once the replies have cost this many `USD` (default: no cap)")
	fs.BoolVar(&f.allowUnknownCost, "allow-unknown-cost", false, "with --max-cost, replay models that have no price; their replies do not count towards the cap")
	fs.BoolVar(&f.judge, "judge", false, "compare each answer with the captured one and report regressions; a regression exits 1")
	bind(fs, "judge-model", "judge.model", "the judge: `provider:model`, or a model id (default: a current Claude model that is not under test)")
	bind(fs, "judge-votes", "judge.votes", "ask the judge this many times per case and take the majority (default 1)")
	fs.BoolVar(&f.strictJudge, "strict-judge", false, "refuse to run when the judge is the same model as the one under test")
	fs.StringVar(&f.resume, "resume", "", "continue run `RUN_ID`: replay the cases it has no answer for, and retry the ones that failed")
	bind(fs, "replay-upstream", "replay.upstream", "send requests to this gateway or test server instead of the providers")
	return cmd
}

// adapters is every provider llmtap can replay against.
func adapters() adapter.Registry { return adapter.Registry{anthropic.Adapter{}, openai.Adapter{}} }

// override reads the override flags.
func (f replayFlags) override() (model.Override, error) {
	flags := replay.Flags{Patches: f.patches, Model: f.model, Params: f.params, TemperatureZero: f.temperatureZero}
	if f.prompt != "" {
		data, err := os.ReadFile(f.prompt)
		if err != nil {
			return model.Override{}, exit.Usagef("--prompt: %v", err)
		}
		text := string(data)
		flags.Prompt = &text
	}
	o, err := replay.BuildOverride(flags)
	if err != nil {
		return model.Override{}, exit.WithKind(exit.KindUsage, err)
	}
	switch {
	case o.IsZero() && !f.baseline:
		return o, exit.Usagef("nothing to change: pass --prompt, --prompt-patch, --model or --param, or --baseline to replay the cases as they were captured")
	case !o.IsZero() && f.baseline:
		return o, exit.Usagef("--baseline replays the cases unchanged and cannot be combined with --prompt, --prompt-patch, --model, --param or --temperature-zero")
	}
	return o, nil
}

// selection reads the selection flags.
func (f replayFlags) selection(now time.Time) (replay.Selection, error) {
	sel := replay.Selection{Sample: f.sample, Seed: f.seed}
	switch {
	case f.limit < 0:
		return sel, exit.Usagef("--limit: %d is negative", f.limit)
	case f.sample < 0:
		return sel, exit.Usagef("--sample: %d is negative", f.sample)
	}
	sel.Filter.Limit, sel.Filter.PromptFP = f.limit, f.promptID
	for _, s := range f.ids {
		id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil || id < 1 {
			return sel, exit.Usagef("--ids: %q is not a case id", s)
		}
		sel.Filter.IDs = append(sel.Filter.IDs, id)
	}
	for _, kv := range f.filters {
		key, value, ok := strings.Cut(kv, "=")
		key = strings.TrimSpace(key)
		if !ok || value == "" {
			return sel, exit.Usagef("--filter: %q is not key=value", kv)
		}
		var err error
		switch key {
		case "provider":
			sel.Filter.Provider = value
		case "model":
			sel.Filter.Model = value
		case "tag":
			sel.Filter.Tag = value
		case "text":
			sel.Filter.Text = value
		case "since":
			sel.Filter.Since, err = parseWhen("filter since", value, now)
		case "until":
			sel.Filter.Until, err = parseWhen("filter until", value, now)
		default:
			return sel, exit.Usagef("--filter: unknown key %q; use provider, model, tag, text, since or until", key)
		}
		if err != nil {
			return sel, err
		}
	}
	return sel, nil
}

// client builds the provider client for the cases, and refuses, before
// anything is sent, if a provider they need has no API key.
func (a *app) client(cases []model.Case, jm *judge.Model) (*provider.Client, error) {
	keys := map[string]string{"anthropic": a.cfg.Keys.Anthropic, "openai": a.cfg.Keys.OpenAI}
	need := map[string]int{}
	for _, c := range cases {
		need[c.Provider]++
	}
	if jm != nil {
		if keys[jm.Provider] == "" {
			return nil, exit.Usagef("%s is not set: the judge (%s) needs it. Set it, or choose another judge with --judge-model", provider.KeyEnv(jm.Provider), jm)
		}
		need[jm.Provider] += 0
	}
	c := &provider.Client{BaseURL: map[string]*url.URL{}, Keys: map[string]string{}, Timeout: a.cfg.Replay.Timeout}
	names := make([]string, 0, len(need))
	for name := range need {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		env := provider.KeyEnv(name)
		switch {
		case env == "":
			return nil, exit.Usagef("%d selected cases were captured from %q, which llmtap cannot replay against", need[name], name)
		case keys[name] == "":
			return nil, exit.Usagef("%s is not set: it is needed to replay the %d selected %s cases", env, need[name], name)
		}
		c.Keys[name] = keys[name]
		c.BaseURL[name] = provider.DefaultBaseURL(name)
		if a.cfg.Replay.Upstream != "" {
			u, err := url.Parse(a.cfg.Replay.Upstream)
			if err != nil {
				return nil, exit.Usagef("replay.upstream: %v", err)
			}
			c.BaseURL[name] = u
		}
	}
	provider.UserAgent = "llmtap/" + Version
	return c, nil
}

func (a *app) replay(ctx context.Context, f replayFlags) error {
	if a.cfg.Store == "" {
		return errRequired("store")
	}
	override, err := f.override()
	if err != nil {
		return err
	}
	sel, err := f.selection(time.Now())
	if err != nil {
		return err
	}

	// The golden store is read, and closed again, before anything else
	// happens: a replay never holds it open and never writes to it.
	golden, err := a.readGolden(ctx)
	if err != nil {
		return err
	}
	cases, err := replay.Select(ctx, golden, sel)
	if cerr := golden.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if len(cases) == 0 {
		return exit.Usagef("no cases in %s match the selection", a.cfg.Store)
	}
	if err := replay.CheckPromptTarget(cases, override); err != nil {
		return exit.WithKind(exit.KindUsage, err)
	}
	var jm *judge.Model
	warning := ""
	if f.judge {
		if jm, warning, err = a.chooseJudge(cases, override, f.strictJudge); err != nil {
			return err
		}
	}
	prices := a.prices()
	est := replay.Estimate(cases, override, prices.Cost)
	judging := estimateJudge(cases, jm, prices, a.cfg.Judge.Votes)
	if err := a.checkCap(est, judging, f.allowUnknownCost); err != nil {
		return err
	}
	if f.dryRun {
		printDryRun(a.stdout, cases, override, est, judging)
		if warning != "" {
			fmt.Fprintf(a.stdout, "\nWarning: %s.\n", warning)
		}
		return nil
	}
	client, err := a.client(cases, jm)
	if err != nil {
		return err
	}

	if err := statedir.Ensure(a.cfg.StateDir); err != nil {
		return err
	}
	runs, err := store.OpenRuns(ctx, a.runsPath(), store.ReadWrite)
	if err != nil {
		return err
	}
	defer func() { _ = runs.Close() }()
	ids := make([]int64, len(cases))
	for i, c := range cases {
		ids[i] = c.ID
	}
	run := store.Run{Override: override, Filter: sel.Filter, CaseIDs: ids, Version: Version}
	if jm != nil {
		run.JudgeModel, run.JudgePromptHash = jm.String(), judge.PromptHash()
	}
	if run, err = runs.CreateRun(ctx, run); err != nil {
		return err
	}
	return a.execute(ctx, session{runs: runs, run: run, cases: cases, client: client, prices: prices, judge: jm, warning: warning})
}

// session is one execution of a run: a new run, or a resumed one.
type session struct {
	runs         *store.Runs
	run          store.Run
	cases        []model.Case
	done, judged map[int64]bool // from an earlier execution; nil for a new run
	client       *provider.Client
	prices       pricing.Table
	judge        *judge.Model // nil: answers are collected and not judged
	warning      string
}

// chooseJudge settles which model judges a run: the configured one, or
// else a default that is not the model under test. It also applies the
// same-model guard, returning its warning, or an error under --strict-judge.
func (a *app) chooseJudge(cases []model.Case, o model.Override, strict bool) (*judge.Model, string, error) {
	var generation []string
	for _, c := range cases {
		if name := replay.ReplayModel(c, o); !slices.Contains(generation, name) {
			generation = append(generation, name)
		}
	}
	jm := judge.DefaultModel(generation)
	if a.cfg.Judge.Model != "" {
		var err error
		if jm, err = judge.ParseModel(a.cfg.Judge.Model); err != nil {
			return nil, "", exit.WithKind(exit.KindUsage, err)
		}
	}
	same := 0
	for _, c := range cases {
		if judge.SameModel(replay.ReplayModel(c, o), jm.Name) {
			same++
		}
	}
	if same == 0 {
		return &jm, "", nil
	}
	warning := fmt.Sprintf("the judge (%s) is the same model as the one under test for %d of the %s; a model tends to favour its own output, so choose another with --judge-model",
		jm, same, plural(len(cases), "case"))
	if strict {
		return nil, "", exit.Usagef("%s (refused by --strict-judge)", warning)
	}
	a.log.Warn("the judge is the same model as the one under test", "judge", jm.String(), "cases", same)
	return &jm, warning, nil
}

// judgeEstimate sizes the judging of a run before it starts.
type judgeEstimate struct {
	model   *judge.Model
	calls   int
	costUSD float64
	priced  bool
}

// estimateJudge assumes one judge call per case and vote, each shown the request
// and two answers as long as the captured one. It is an upper bound in
// one way, since identical answers are never sent, and not in another,
// since a judge that thinks first writes more than a verdict.
func estimateJudge(cases []model.Case, jm *judge.Model, prices pricing.Table, votes int) judgeEstimate {
	est := judgeEstimate{model: jm}
	if jm == nil {
		return est
	}
	const overhead, verdict = 420, 250 // the instructions and tags; a short verdict
	var u model.Usage
	for _, c := range cases {
		request := c.Usage.InputTokens + c.Usage.CacheReadTokens + c.Usage.CacheWriteTokens
		in := min(request, int64(judge.DefaultLimits.ContextTokens)) + 2*min(c.Usage.OutputTokens, int64(judge.DefaultLimits.OutputTokens)) + overhead
		u.InputTokens += in * int64(votes)
		u.OutputTokens += verdict * int64(votes)
	}
	est.calls = len(cases) * votes
	est.costUSD, est.priced = prices.Cost(jm.Name, u)
	return est
}

// checkCap refuses a cost cap that cannot be kept because some of the
// cases would be replayed on a model with no price.
func (a *app) checkCap(est replay.Estimated, judging judgeEstimate, allowUnknown bool) error {
	unknown := maps.Clone(est.Unknown)
	if judging.model != nil && judging.calls > 0 && !judging.priced {
		unknown[judging.model.Name+" (the judge)"] = judging.calls
	}
	if limit := a.cfg.Replay.MaxCostUSD; limit > 0 && len(unknown) > 0 && !allowUnknown {
		return exit.Usagef("a cost cap of %s cannot be kept: there is no price for %s. Add prices under pricing: in llmtap.yaml, or pass --allow-unknown-cost to run anyway, with those calls not counted towards the cap",
			formatUSD(limit), countedNames(unknown))
	}
	return nil
}

// resume continues a run: the cases with an answer are left alone, the
// rest are replayed under the override the run was started with. The cost
// cap, if any, applies to what this invocation spends.
func (a *app) resume(ctx context.Context, f replayFlags) error {
	if a.cfg.Store == "" {
		return errRequired("store")
	}
	if _, err := os.Stat(a.runsPath()); errors.Is(err, os.ErrNotExist) {
		return exit.Usagef("no run %s: there is no run store at %s", f.resume, a.runsPath())
	}
	runs, err := store.OpenRuns(ctx, a.runsPath(), store.ReadWrite)
	if err != nil {
		return err
	}
	defer func() { _ = runs.Close() }()
	run, err := runs.Run(ctx, f.resume)
	if errors.Is(err, store.ErrNotFound) {
		return exit.Usagef("no run %s in %s; llmtap runs lists them", f.resume, a.runsPath())
	}
	if err != nil {
		return err
	}
	results, err := runs.Results(ctx, run.ID)
	if err != nil {
		return err
	}
	done := map[int64]bool{}
	for _, res := range results {
		if res.Status == store.ResultOK {
			done[res.CaseID] = true
		}
	}

	golden, err := a.readGolden(ctx)
	if err != nil {
		return err
	}
	var cases []model.Case
	if len(run.CaseIDs) > 0 {
		cases, err = golden.Cases(ctx, store.Filter{IDs: run.CaseIDs})
	}
	if cerr := golden.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if len(cases) != len(run.CaseIDs) {
		return exit.Runtimef("run %s covers %d cases, but only %d of them are in %s: it cannot be resumed against this store",
			run.ID, len(run.CaseIDs), len(cases), a.cfg.Store)
	}
	// The judge of a run is fixed when it is first judged: verdicts from
	// two judges, or from two versions of the prompt, do not add up.
	var jm *judge.Model
	warning := ""
	switch {
	case run.JudgeModel != "":
		kept, err := judge.ParseModel(run.JudgeModel)
		if err != nil {
			return err
		}
		if f.judgeModelSet {
			if asked, err := judge.ParseModel(a.cfg.Judge.Model); err != nil || asked != kept {
				return exit.Usagef("run %s is judged by %s; a resumed run keeps its judge", run.ID, kept)
			}
		}
		if run.JudgePromptHash != judge.PromptHash() {
			return exit.Usagef("run %s was judged with another version of the judge prompt (%s; this llmtap uses %s); its verdicts cannot be added to. Start a new run",
				run.ID, run.JudgePromptHash, judge.PromptHash())
		}
		jm = &kept
	case f.judge:
		if jm, warning, err = a.chooseJudge(cases, run.Override, f.strictJudge); err != nil {
			return err
		}
	}
	judged := map[int64]bool{}
	if jm != nil {
		verdicts, err := runs.Verdicts(ctx, run.ID)
		if err != nil {
			return err
		}
		for _, v := range verdicts {
			if v.Status == store.VerdictOK {
				judged[v.CaseID] = true
			}
		}
	}
	var todo, unjudged []model.Case
	for _, c := range cases {
		switch {
		case !done[c.ID]:
			todo = append(todo, c)
		case jm != nil && !judged[c.ID]:
			unjudged = append(unjudged, c)
		}
	}
	se := session{runs: runs, run: run, cases: cases, done: done, judged: judged, prices: a.prices(), judge: jm, warning: warning}
	if len(todo) == 0 && len(unjudged) == 0 {
		fmt.Fprintf(a.stdout, "Run %s has nothing left to replay%s.\n\n", run.ID, map[bool]string{true: " or to judge"}[jm != nil])
		return a.execute(ctx, se)
	}
	judging := estimateJudge(append(append([]model.Case(nil), todo...), unjudged...), jm, se.prices, a.cfg.Judge.Votes)
	if err := a.checkCap(replay.Estimate(todo, run.Override, se.prices.Cost), judging, f.allowUnknownCost); err != nil {
		return err
	}
	if se.client, err = a.client(todo, jm); err != nil {
		return err
	}
	if jm != nil && run.JudgeModel == "" {
		if err := runs.SetJudge(ctx, run.ID, jm.String(), judge.PromptHash()); err != nil {
			return err
		}
		se.run.JudgeModel, se.run.JudgePromptHash = jm.String(), judge.PromptHash()
	}
	a.log.Info("resuming", "run", run.ID, "to_replay", len(todo), "to_judge", len(todo)+len(unjudged))
	return a.execute(ctx, se)
}

// prices is the embedded price table with the configured prices on top.
func (a *app) prices() pricing.Table {
	extra := make(map[string]pricing.Price, len(a.cfg.Pricing))
	for name, p := range a.cfg.Pricing {
		extra[name] = pricing.Price{Input: p.Input, Output: p.Output, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite}
	}
	return pricing.Default().With(extra)
}

// formatUSD shows an amount with enough digits to mean something: replay
// costs are often fractions of a cent.
func formatUSD(v float64) string {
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

// countedNames renders a count by name as "a (2), b (1)", sorted by name.
func countedNames(counts map[string]int) string {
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

const pricingHint = "add prices under pricing: in llmtap.yaml"

// printDryRun says what a replay would do, without doing it.
func printDryRun(w io.Writer, cases []model.Case, o model.Override, est replay.Estimated, judging judgeEstimate) {
	providers := map[string]int{}
	for _, c := range cases {
		providers[c.Provider]++
	}
	fmt.Fprintln(w, "Dry run: nothing was sent.")
	fmt.Fprintf(w, "  %s: %s\n", plural(est.Cases, "case"), countedNames(providers))
	fmt.Fprintf(w, "  estimated use, from what these cases used when captured: %d input tokens, %d output tokens\n", est.InputTokens, est.OutputTokens)
	switch {
	case len(est.Unknown) == 0:
		fmt.Fprintf(w, "  estimated replay cost: %s (prices as of %s)\n", formatUSD(est.CostUSD), pricing.AsOf)
	case est.Priced == 0:
		fmt.Fprintf(w, "  estimated replay cost: unknown; no price for %s; %s\n", countedNames(est.Unknown), pricingHint)
	default:
		fmt.Fprintf(w, "  estimated replay cost: %s for %s (prices as of %s); unknown for the rest: no price for %s; %s\n",
			formatUSD(est.CostUSD), plural(est.Priced, "case"), pricing.AsOf, countedNames(est.Unknown), pricingHint)
	}
	switch {
	case judging.model == nil:
		fmt.Fprintln(w, "  no judging: pass --judge to compare the answers with the captured ones")
	case !judging.priced:
		fmt.Fprintf(w, "  estimated judge cost: unknown; no price for %s (%s to %s); %s\n", judging.model.Name, plural(judging.calls, "call"), judging.model, pricingHint)
	default:
		fmt.Fprintf(w, "  estimated judge cost: up to %s (%s to %s; answers identical to the captured ones are not sent)\n",
			formatUSD(judging.costUSD), plural(judging.calls, "call"), judging.model)
	}
	printChanges(w, o, cases)
}

// execute carries out a run, prints its summary and turns how it ended
// into the command's result.
func (a *app) execute(ctx context.Context, se session) error {
	run, runs := se.run, se.runs
	opts := replay.Options{
		Cases: se.cases, Override: run.Override, Adapters: adapters(), Client: se.client, Runs: runs, RunID: run.ID,
		Concurrency: a.cfg.Replay.Concurrency, RPS: a.cfg.Replay.RPS,
		Price: se.prices.Cost, MaxCostUSD: a.cfg.Replay.MaxCostUSD, Done: se.done, Judged: se.judged,
		Progress: progressLine(a.stderr),
	}
	if se.judge != nil {
		opts.Judge = &judge.Judge{Client: se.client, Adapters: adapters(), Model: *se.judge,
			PinTemperature: a.cfg.Judge.TemperatureZero, Votes: a.cfg.Judge.Votes, Price: se.prices.Cost}
	}
	a.log.Info("replay started", "run", run.ID, "cases", len(se.cases), "concurrency", a.cfg.Replay.Concurrency, "judge", run.JudgeModel)
	out, err := replay.Execute(ctx, opts)
	if err != nil {
		return err
	}
	keep := context.WithoutCancel(ctx)
	results, err := runs.Results(keep, run.ID)
	if err != nil {
		return err
	}
	verdicts, err := runs.Verdicts(keep, run.ID)
	if err != nil {
		return err
	}
	if err := runs.Close(); err != nil {
		return err
	}
	printRunSummary(a.stdout, summary{run: run, out: out, results: results, verdicts: verdicts, cases: se.cases, judged: se.judge != nil, warning: se.warning})

	// What the run could not do, said with whatever else is reported.
	t := out.Totals
	var gaps []string
	if out.Status != store.RunComplete {
		gaps = append(gaps, fmt.Sprintf("the run is incomplete, with results for %d of %d cases; continue it with: llmtap replay --resume %s", len(results), t.Cases, run.ID))
	}
	if t.ReplayErrors > 0 {
		gaps = append(gaps, fmt.Sprintf("%d of %d cases could not be replayed", t.ReplayErrors, t.Cases))
	}
	if t.JudgeErrors > 0 {
		gaps = append(gaps, fmt.Sprintf("%d of %d answers could not be judged", t.JudgeErrors, t.Replayed))
	}
	also := ""
	if len(gaps) > 0 {
		also = "; " + strings.Join(gaps, "; ")
	}
	switch {
	// A regression that was found is a regression, whatever else went
	// wrong: exit 1 wins over exit 3. Not so in a baseline run, where
	// nothing was changed: what it finds is the judge's noise, which it
	// exists to measure.
	case t.Regressed > 0 && !run.Override.IsZero():
		return exit.Regressionf("%d of %d judged cases regressed (run %s)%s", t.Regressed, t.Equivalent+t.Improved+t.Regressed, run.ID, also)
	case out.Stopped == replay.StoppedInterrupted:
		return exit.Runtimef("interrupted: run %s: %s", run.ID, strings.Join(gaps, "; "))
	case out.Stopped == replay.StoppedBudget:
		return exit.Runtimef("run %s stopped at the cost cap of %s, having spent %s in all: %s",
			run.ID, formatUSD(a.cfg.Replay.MaxCostUSD), formatUSD(t.ReplayCostUSD+t.JudgeCostUSD), strings.Join(gaps, "; "))
	case len(gaps) > 0:
		return exit.Runtimef("run %s: %s", run.ID, strings.Join(gaps, "; "))
	}
	return nil
}

// progressLine reports progress on one rewritten line, and only to a
// terminal: a log file or a CI log gets nothing from it.
func progressLine(w io.Writer) func(replay.Progress) {
	f, ok := w.(*os.File)
	if !ok {
		return nil
	}
	if info, err := f.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return nil
	}
	return func(p replay.Progress) {
		end := "\r"
		if p.Done == p.Total {
			end = "\n"
		}
		fmt.Fprintf(f, "replayed %d of %d (%d failed)%s", p.Done, p.Total, p.Errors, end)
	}
}

// maxListed is how many failed cases the summary names one by one.
const maxListed = 10

// summary is everything the printed summary of a run is made from.
type summary struct {
	run      store.Run
	out      replay.Outcome
	results  []store.Result
	verdicts []store.Verdict
	cases    []model.Case
	judged   bool
	warning  string
}

// printRunSummary writes what a replay did. It is plain on purpose: the
// report proper comes from the report stage.
func printRunSummary(w io.Writer, s summary) {
	run, out, t := s.run, s.out, s.out.Totals
	status := out.Status
	if out.Stopped != "" {
		status += " (" + out.Stopped + ")"
	}
	fmt.Fprintf(w, "Run %s: %s\n", run.ID, status)
	fmt.Fprintf(w, "  %d cases: %d replayed, %d failed", t.Cases, t.Replayed, t.ReplayErrors)
	if left := t.Cases - len(s.results); left > 0 {
		fmt.Fprintf(w, ", %d not attempted", left)
	}
	fmt.Fprintln(w)
	if s.judged {
		fmt.Fprintf(w, "  verdicts: %d equivalent, %d improved, %d regressed, %s", t.Equivalent, t.Improved, t.Regressed, plural(t.JudgeErrors, "judge error"))
		if left := t.Replayed - len(s.verdicts); left > 0 {
			fmt.Fprintf(w, ", %d not judged yet", left)
		}
		fmt.Fprintf(w, " (judge %s, prompt %s)\n", run.JudgeModel, run.JudgePromptHash)
	}
	if cost := replayCost(run.Override, t, s.results, s.cases); cost != "" {
		if s.judged {
			fmt.Fprintf(w, "  cost: replay %s, judge %s\n", cost, judgeCost(run, t))
		} else {
			fmt.Fprintf(w, "  cost: %s\n", cost)
		}
	}
	if s.warning != "" {
		fmt.Fprintf(w, "  Warning: %s.\n", s.warning)
	}

	printChanges(w, run.Override, s.cases)

	if t.ReplayErrors > 0 {
		kinds := make([]string, 0, len(out.Errors))
		for kind := range out.Errors {
			kinds = append(kinds, kind)
		}
		sort.Slice(kinds, func(i, j int) bool {
			if out.Errors[kinds[i]] != out.Errors[kinds[j]] {
				return out.Errors[kinds[i]] > out.Errors[kinds[j]]
			}
			return kinds[i] < kinds[j]
		})
		fmt.Fprintln(w, "\nFailed, by kind:")
		for _, kind := range kinds {
			fmt.Fprintf(w, "  %-16s %d\n", kind, out.Errors[kind])
		}
		fmt.Fprintln(w, "\nFailed cases:")
		listed := 0
		for _, res := range s.results {
			if res.Status == store.ResultOK {
				continue
			}
			if listed == maxListed {
				fmt.Fprintf(w, "  ... and %d more\n", t.ReplayErrors-listed)
				break
			}
			fmt.Fprintf(w, "  case %-6d %s\n", res.CaseID, res.Error)
			listed++
		}
	}

	if !s.judged {
		fmt.Fprintln(w, "\nNot judged: these answers have not been compared with the captured ones, so this run says nothing yet about regressions. Pass --judge to compare them.")
		return
	}
	if n := t.Equivalent + t.Improved + t.Regressed; run.Override.IsZero() && n > 0 {
		fmt.Fprintf(w, "\nNoise floor: %.0f%% (%d of %d judged cases regressed although nothing was changed). This is how often this judge, on this traffic, reports a regression that is only the model answering differently twice.\n",
			100*float64(t.Regressed)/float64(n), t.Regressed, n)
	}
	printVerdicts(w, "Regressed", s.verdicts, func(v store.Verdict) bool { return v.Status == store.VerdictOK && v.Outcome == store.OutcomeRegressed })
	printVerdicts(w, "Judge errors", s.verdicts, func(v store.Verdict) bool { return v.Status != store.VerdictOK })

	// A split vote is shown whichever way it went: the majority passing a
	// case does not make the dissent uninteresting.
	listed := 0
	for _, v := range s.verdicts {
		if !splitVotes(v.Votes) {
			continue
		}
		if listed == 0 {
			fmt.Fprintln(w, "\nSplit votes:")
		}
		if listed == maxListed {
			fmt.Fprintln(w, "  ... and more")
			break
		}
		fmt.Fprintf(w, "  case %-6d %-10s  %s\n", v.CaseID, v.Outcome, strings.Join(v.Votes, ", "))
		listed++
	}
}

func splitVotes(votes []string) bool {
	for _, v := range votes {
		if v != votes[0] {
			return true
		}
	}
	return false
}

// printVerdicts lists the verdicts that match, the worst score first,
// each with the reason it was given: a verdict nobody can check is not
// worth much.
func printVerdicts(w io.Writer, title string, verdicts []store.Verdict, match func(store.Verdict) bool) {
	var list []store.Verdict
	for _, v := range verdicts {
		if match(v) {
			list = append(list, v)
		}
	}
	if len(list) == 0 {
		return
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Score < list[j].Score })
	fmt.Fprintf(w, "\n%s:\n", title)
	for i, v := range list {
		if i == maxListed {
			fmt.Fprintf(w, "  ... and %d more\n", len(list)-i)
			break
		}
		line := fmt.Sprintf("  case %-6d", v.CaseID)
		if v.Status == store.VerdictOK {
			line += fmt.Sprintf(" score %.2f ", v.Score)
		}
		line += " " + v.Reason
		if v.Inconsistent {
			line += " (inconsistent: the outcome and the score disagree)"
		}
		fmt.Fprintln(w, line)
	}
}

// judgeCost is what the judge calls of a run cost, for the summary.
func judgeCost(run store.Run, t store.Totals) string {
	switch {
	case t.UnknownJudgeCost == 0:
		return formatUSD(t.JudgeCostUSD)
	case t.JudgeCostUSD == 0:
		return fmt.Sprintf("unknown (no price for %s; %s)", run.JudgeModel, pricingHint)
	}
	return fmt.Sprintf("%s, plus %s of unknown cost", formatUSD(t.JudgeCostUSD), plural(t.UnknownJudgeCost, "verdict"))
}

// printChanges says how the requests of a run differ from the captured
// ones: without it, a reader cannot tell what the run compared.
func printChanges(w io.Writer, o model.Override, cases []model.Case) {
	changes := replay.ParamChanges(cases, o)
	if o.Prompt == nil && len(o.PromptPatch) == 0 && len(changes) == 0 {
		fmt.Fprintln(w, "\nSent as captured: nothing was changed.")
		return
	}
	fmt.Fprintln(w, "\nChanged from the captured requests:")
	if o.Prompt != nil {
		was := "several prompts"
		if len(cases) > 0 {
			was = cases[0].PromptFP
		}
		fmt.Fprintf(w, "  system prompt replaced (%s, was %s, now %s)\n", plural(len(cases), "case"), was, model.PromptFingerprint(*o.Prompt))
	}
	for _, p := range o.PromptPatch {
		fmt.Fprintf(w, "  system prompt edited: %q → %q\n", p.Find, p.Replace)
	}
	name, value := 0, 0
	for _, c := range changes {
		name = max(name, len(c.Name))
		value = max(value, len([]rune(c.From+" → "+c.To)))
	}
	for _, c := range changes {
		change := c.From + " → " + c.To
		fmt.Fprintf(w, "  %-*s   %s%s   %s\n", name, c.Name, change, strings.Repeat(" ", value-len([]rune(change))), plural(c.Cases, "case"))
	}
}

func plural(n int, word string) string {
	switch {
	case n == 1:
		return "1 " + word
	case strings.HasSuffix(word, "y"):
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(word, "y"))
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// replayCost says what the replies cost, or "" if there were none. A
// reply with no price is said to be of unknown cost, with the model
// named, and is never added in as zero.
func replayCost(o model.Override, t store.Totals, results []store.Result, cases []model.Case) string {
	if t.Replayed == 0 {
		return ""
	}
	if t.UnknownCost == 0 {
		return formatUSD(t.ReplayCostUSD)
	}
	byID := make(map[int64]model.Case, len(cases))
	for _, c := range cases {
		byID[c.ID] = c
	}
	unknown := map[string]int{}
	for _, res := range results {
		if c, ok := byID[res.CaseID]; ok && res.Status == store.ResultOK && res.CostUSD == nil {
			unknown[replay.ReplayModel(c, o)]++
		}
	}
	why := fmt.Sprintf("no complete price for %s; %s", countedNames(unknown), pricingHint)
	if t.UnknownCost == t.Replayed {
		return "unknown (" + why + ")"
	}
	return fmt.Sprintf("%s for %s; unknown for the other %d (%s)", formatUSD(t.ReplayCostUSD), plural(t.Replayed-t.UnknownCost, "reply"), t.UnknownCost, why)
}
