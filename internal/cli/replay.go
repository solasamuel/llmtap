package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/exit"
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
func (a *app) client(cases []model.Case) (*provider.Client, error) {
	keys := map[string]string{"anthropic": a.cfg.Keys.Anthropic, "openai": a.cfg.Keys.OpenAI}
	need := map[string]int{}
	for _, c := range cases {
		need[c.Provider]++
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
	prices := a.prices()
	est := replay.Estimate(cases, override, prices.Cost)
	if err := a.checkCap(est, f.allowUnknownCost); err != nil {
		return err
	}
	if f.dryRun {
		printDryRun(a.stdout, cases, override, est)
		return nil
	}
	client, err := a.client(cases)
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
	run, err := runs.CreateRun(ctx, store.Run{Override: override, Filter: sel.Filter, CaseIDs: ids, Version: Version})
	if err != nil {
		return err
	}
	return a.execute(ctx, runs, run, cases, nil, client, prices)
}

// checkCap refuses a cost cap that cannot be kept because some of the
// cases would be replayed on a model with no price.
func (a *app) checkCap(est replay.Estimated, allowUnknown bool) error {
	if limit := a.cfg.Replay.MaxCostUSD; limit > 0 && len(est.Unknown) > 0 && !allowUnknown {
		return exit.Usagef("a cost cap of %s cannot be kept: there is no price for %s. Add prices under pricing: in llmtap.yaml, or pass --allow-unknown-cost to replay anyway, with those replies not counted towards the cap",
			formatUSD(limit), countedNames(est.Unknown))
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
	var todo []model.Case
	for _, c := range cases {
		if !done[c.ID] {
			todo = append(todo, c)
		}
	}
	prices := a.prices()
	if len(todo) == 0 {
		fmt.Fprintf(a.stdout, "Run %s has nothing left to replay.\n\n", run.ID)
		return a.execute(ctx, runs, run, cases, done, nil, prices)
	}
	if err := a.checkCap(replay.Estimate(todo, run.Override, prices.Cost), f.allowUnknownCost); err != nil {
		return err
	}
	client, err := a.client(todo)
	if err != nil {
		return err
	}
	a.log.Info("resuming", "run", run.ID, "outstanding", len(todo), "done", len(done))
	return a.execute(ctx, runs, run, cases, done, client, prices)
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
func printDryRun(w io.Writer, cases []model.Case, o model.Override, est replay.Estimated) {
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
	fmt.Fprintln(w, "  judging is not estimated: this version replays cases but does not judge them yet")
	printChanges(w, o, cases)
}

// execute carries out a run, prints its summary and turns how it ended
// into the command's result.
func (a *app) execute(ctx context.Context, runs *store.Runs, run store.Run, cases []model.Case, done map[int64]bool, client *provider.Client, prices pricing.Table) error {
	a.log.Info("replay started", "run", run.ID, "cases", len(cases), "concurrency", a.cfg.Replay.Concurrency)
	out, err := replay.Execute(ctx, replay.Options{
		Cases: cases, Override: run.Override, Adapters: adapters(), Client: client, Runs: runs, RunID: run.ID,
		Concurrency: a.cfg.Replay.Concurrency, RPS: a.cfg.Replay.RPS,
		Price: prices.Cost, MaxCostUSD: a.cfg.Replay.MaxCostUSD, Done: done,
		Progress: progressLine(a.stderr),
	})
	if err != nil {
		return err
	}
	results, err := runs.Results(context.WithoutCancel(ctx), run.ID)
	if err != nil {
		return err
	}
	if err := runs.Close(); err != nil {
		return err
	}
	printRunSummary(a.stdout, run, out, results, cases)

	how := fmt.Sprintf("with results for %d of %d cases; continue it with: llmtap replay --resume %s", len(results), out.Totals.Cases, run.ID)
	switch {
	case out.Stopped == replay.StoppedInterrupted:
		return exit.Runtimef("interrupted: run %s is incomplete, %s", run.ID, how)
	case out.Stopped == replay.StoppedBudget:
		return exit.Runtimef("run %s stopped at the cost cap of %s, having spent %s in all, %s",
			run.ID, formatUSD(a.cfg.Replay.MaxCostUSD), formatUSD(out.Totals.ReplayCostUSD), how)
	case out.Status != store.RunComplete:
		return exit.Runtimef("run %s is incomplete, %s", run.ID, how)
	case out.Totals.ReplayErrors > 0:
		return exit.Runtimef("%d of %d cases could not be replayed (run %s)", out.Totals.ReplayErrors, out.Totals.Cases, run.ID)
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

// printRunSummary writes what a replay did. It is plain on purpose: the
// report proper, with verdicts, comes from the judge and report stages.
func printRunSummary(w io.Writer, run store.Run, out replay.Outcome, results []store.Result, cases []model.Case) {
	status := out.Status
	if out.Stopped != "" {
		status += " (" + out.Stopped + ")"
	}
	fmt.Fprintf(w, "Run %s: %s\n", run.ID, status)
	fmt.Fprintf(w, "  %d cases: %d replayed, %d failed", out.Totals.Cases, out.Totals.Replayed, out.Totals.ReplayErrors)
	if left := out.Totals.Cases - len(results); left > 0 {
		fmt.Fprintf(w, ", %d not attempted", left)
	}
	fmt.Fprintln(w)
	printCost(w, run.Override, out.Totals, results, cases)

	printChanges(w, run.Override, cases)

	if out.Totals.ReplayErrors > 0 {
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
		for _, res := range results {
			if res.Status == store.ResultOK {
				continue
			}
			if listed == maxListed {
				fmt.Fprintf(w, "  ... and %d more\n", out.Totals.ReplayErrors-listed)
				break
			}
			fmt.Fprintf(w, "  case %-6d %s\n", res.CaseID, res.Error)
			listed++
		}
	}

	fmt.Fprintln(w, "\nNot judged: these answers have not been compared with the captured ones, so this run says nothing yet about regressions.")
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

// printCost writes what the replies cost. A reply with no price is said to
// be of unknown cost, with the model named, and is never added in as zero.
func printCost(w io.Writer, o model.Override, t store.Totals, results []store.Result, cases []model.Case) {
	if t.Replayed == 0 {
		return
	}
	if t.UnknownCost == 0 {
		fmt.Fprintf(w, "  cost: %s\n", formatUSD(t.ReplayCostUSD))
		return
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
		fmt.Fprintf(w, "  cost: unknown (%s)\n", why)
		return
	}
	fmt.Fprintf(w, "  cost: %s for %s; unknown for the other %d (%s)\n", formatUSD(t.ReplayCostUSD), plural(t.Replayed-t.UnknownCost, "reply"), t.UnknownCost, why)
}
