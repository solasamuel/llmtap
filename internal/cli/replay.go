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
	"github.com/solasamuel/llmtap/internal/gate"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/pricing"
	"github.com/solasamuel/llmtap/internal/provider"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/report"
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
	expectServed    string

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

	adapt            bool
	modelMap         []string
	lastTurn         bool
	anthropicVersion string
	anthropicBetas   []string

	report reportFlags
}

// startOnly are the flags that describe a new run. A resumed run already
// has its override and its cases, so none of them may be given with
// --resume.
var startOnly = []string{"prompt", "prompt-patch", "model", "param", "temperature-zero", "baseline", "expect-served",
	"prompt-id", "filter", "ids", "limit", "sample", "seed", "dry-run", "adapt", "last-turn", "model-map"}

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
			var err error
			if a.versionHeaders, err = versionHeaders(f.anthropicVersion, cmd.Flags().Changed("anthropic-version"),
				f.anthropicBetas, cmd.Flags().Changed("anthropic-beta")); err != nil {
				return err
			}
			if err := f.report.read(cmd); err != nil {
				return err
			}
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
	fs.StringVar(&f.expectServed, "expect-served", "", "the change under test is the model behind a llama-server route: replay only if it is serving `NAME|SHA256` (a served name, a model file name or the file's SHA-256), and not what the cases were captured under")
	fs.StringArrayVar(&f.modelMap, "model-map", nil, "replay cases captured through a cloud platform as this Claude API model: `PLATFORM_ID=CLAUDE_MODEL` (repeatable)")
	fs.BoolVar(&f.adapt, "adapt", false, "rewrite requests the new model would reject where there is an equivalent: sampling parameters removed, a thinking budget made adaptive, a forced tool choice made auto")

	fs.StringVar(&f.promptID, "prompt-id", "", "only cases with this system prompt `FINGERPRINT` (see llmtap prompts)")
	fs.StringArrayVar(&f.filters, "filter", nil, "only matching cases: `key=value` with key provider, model, tag, text, since or until (repeatable)")
	fs.StringSliceVar(&f.ids, "ids", nil, "only these case `IDS`, comma-separated")
	fs.BoolVar(&f.lastTurn, "last-turn", false, "of the selected cases that are turns of one conversation, replay only the last of each")
	fs.IntVar(&f.limit, "limit", 0, "replay at most `N` cases (0: all)")
	fs.IntVar(&f.sample, "sample", 0, "replay a random sample of `N` cases (0: all)")
	fs.Uint64Var(&f.seed, "seed", 1, "seed for --sample; the same seed picks the same cases")

	bind(fs, "concurrency", "replay.concurrency", "requests in flight at once (default 4)")
	bind(fs, "rps", "replay.rps", "start at most this many requests a second (default: no limit)")
	bind(fs, "timeout", "replay.timeout", "give up on a request after this long (default 2m)")
	fs.BoolVar(&f.dryRun, "dry-run", false, "say what would be replayed and what it would cost, and send nothing")
	bind(fs, "max-duration", "replay.max_duration", "stop once the run has taken this long, such as 8h: no new case starts and requests in flight are abandoned; --resume carries on (default: no limit)")
	bind(fs, "max-cost", "replay.max_cost_usd", "stop starting new cases once the replies have cost this many `USD` (default: no cap)")
	fs.BoolVar(&f.allowUnknownCost, "allow-unknown-cost", false, "with --max-cost, replay models that have no price; their replies do not count towards the cap")
	fs.BoolVar(&f.judge, "judge", false, "compare each answer with the captured one and report regressions; a regression exits 1 (see --fail-on)")
	bind(fs, "judge-model", "judge.model", "the judge: `provider:model`, a model id, or route:NAME[/MODEL] for a judge on a configured route (default: a current Claude model that is not under test)")
	bind(fs, "judge-votes", "judge.votes", "ask the judge this many times per case and take the majority (default 1)")
	fs.BoolVar(&f.strictJudge, "strict-judge", false, "refuse to run when the judge is the same model as the one under test, or is a judge on a route that judge-check never measured or found below judge.min_agreement")
	fs.StringVar(&f.resume, "resume", "", "continue run `RUN_ID`: replay the cases it has no answer for, and retry the ones that failed")
	fs.StringVar(&f.anthropicVersion, "anthropic-version", "", "send this anthropic-version with Claude cases, in place of the `VERSION` stored with each")
	fs.StringSliceVar(&f.anthropicBetas, "anthropic-beta", nil, "send these anthropic-beta `NAMES` with Claude cases, in place of the ones stored with each (comma-separated, repeatable)")
	bind(fs, "replay-upstream", "replay.upstream", "send requests to this gateway or test server instead of the providers")
	fs.StringVar(&a.routeFlag, "route", "", "send every case through the configured route `NAME`, whatever route it was captured on")
	f.report.register(cmd)
	return cmd
}

// adapters is every provider llmtap can replay against.
func adapters() adapter.Registry { return adapter.Registry{anthropic.Adapter{}, openai.Adapter{}} }

// parseModelMap reads --model-map values.
func parseModelMap(values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, v := range values {
		from, to, ok := strings.Cut(v, "=")
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)
		if !ok || from == "" || to == "" {
			return nil, exit.Usagef("--model-map: %q is not PLATFORM_ID=CLAUDE_MODEL", v)
		}
		out[from] = to
	}
	return out, nil
}

func sum(counts map[string]int) (n int) {
	for _, c := range counts {
		n += c
	}
	return n
}

func itOrThem(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

func isOrAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// softTemperature reports whether the override's temperature comes from
// --temperature-zero and not from a --param the user wrote out.
func (f replayFlags) softTemperature() bool {
	if !f.temperatureZero {
		return false
	}
	for _, p := range f.params {
		if name, _, _ := strings.Cut(p, "="); strings.TrimSpace(name) == "temperature" {
			return false
		}
	}
	return true
}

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
	if o.ExpectServed = strings.TrimSpace(f.expectServed); f.expectServed != "" && o.ExpectServed == "" {
		return o, exit.Usagef("--expect-served: name the model the server must be serving, by its served name, its file name or the SHA-256 of its file")
	}
	switch {
	case o.IsZero() && !f.baseline:
		return o, exit.Usagef("nothing to change: pass --prompt, --prompt-patch, --model, --param or --expect-served, or --baseline to replay the cases as they were captured")
	case !o.IsZero() && f.baseline:
		return o, exit.Usagef("--baseline replays the cases unchanged and cannot be combined with --prompt, --prompt-patch, --model, --param, --temperature-zero or --expect-served")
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

// client builds the provider client for the cases and says where each
// one is sent. It refuses, before anything is sent, if a credential they
// need is missing or a case has nowhere to go.
func (a *app) client(ctx context.Context, cases []model.Case, jm *judge.Model) (*provider.Client, func(model.Case) *provider.Target, error) {
	// Where everything would go is checked first: a refusal for that
	// reason comes before any question of credentials.
	if err := a.checkEgress(ctx, cases, cases, jm); err != nil {
		return nil, nil, err
	}
	d, err := a.dispatch(cases)
	if err != nil {
		return nil, nil, err
	}
	// A judge on a route is sent there, with the route's credential.
	if jm, err = a.keyJudge(jm); err != nil {
		return nil, nil, err
	}
	c, err := a.providerClient(ctx, d.own, jm)
	return c, d.target, err
}

// providerClient builds the client. own are the cases sent with their
// provider's own credential: only they need one to be found.
func (a *app) providerClient(ctx context.Context, own []model.Case, jm *judge.Model) (*provider.Client, error) {
	keys := map[string]string{"openai": a.cfg.Keys.OpenAI}
	need := map[string]int{}
	for _, c := range own {
		need[c.Provider]++
	}
	if jm != nil {
		need[jm.Provider] += 0
	}
	c := &provider.Client{BaseURL: map[string]*url.URL{}, Keys: map[string]string{}, Bearer: map[string]bool{}, Timeout: a.cfg.Replay.Timeout}
	if a.cfg.EgressPolicy().LocalOnly {
		// Every connection is checked again where it is dialled.
		c.HTTP = provider.HTTPClient(a.dialer(true).Guard)
	}
	if _, needed := need["anthropic"]; needed {
		// Looked for only when needed: it may mean running the ant CLI.
		cred, _ := a.claudeCredential(ctx)
		keys["anthropic"], c.Bearer["anthropic"] = cred.secret, cred.bearer
	}
	if jm != nil && keys[jm.Provider] == "" {
		if jm.Provider == "anthropic" {
			return nil, exit.Usagef("no Claude API credential: the judge (%s) needs one. %s, or choose another judge with --judge-model", jm, signIn)
		}
		return nil, exit.Usagef("%s is not set: the judge (%s) needs it. Set it, or choose another judge with --judge-model", provider.KeyEnv(jm.Provider), jm)
	}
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
		case keys[name] == "" && name == "anthropic":
			return nil, exit.Usagef("no Claude API credential: one is needed to replay the %d selected anthropic cases. %s", need[name], signIn)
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
	switch flag := f.report.gateFlag; {
	case flag != "" && !f.judge:
		return exit.Usagef("--%s needs --judge: without a judge there are no verdicts to gate on", flag)
	case flag != "" && f.baseline:
		return errBaselineGate(flag)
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
	if f.lastTurn {
		cases = replay.LastTurns(cases)
	}
	if err := replay.CheckPromptTarget(cases, override); err != nil {
		return exit.WithKind(exit.KindUsage, err)
	}
	modelMap, err := parseModelMap(f.modelMap)
	if err != nil {
		return err
	}
	cases, compat, err := a.preflight(cases, override, store.Compat{Adapt: f.adapt, SoftTemperature: f.softTemperature(), ModelMap: modelMap})
	if err != nil {
		return err
	}
	var jm *judge.Model
	warning := ""
	if f.judge {
		if jm, warning, err = a.chooseJudge(cases, override, f.strictJudge); err != nil {
			return err
		}
	}
	prices := a.prices()
	est := replay.EstimateWith(cases, override, prices.Cost, a.freeReplay)
	judging := estimateJudge(cases, jm, a.judgePrice(jm), a.cfg.Judge.Votes)
	if err := a.checkCap(est, judging, f.allowUnknownCost); err != nil {
		return err
	}
	routeJudge := jm != nil && jm.Route != ""
	if f.dryRun {
		// A replay that may not go where it is pointed is refused as a
		// dry run too: the dry run says what the real one would do.
		if err := a.checkEgress(ctx, cases, cases, jm); err != nil {
			return err
		}
		if routeJudge && f.strictJudge && warning != "" {
			return exit.Usagef("%s (refused by --strict-judge)", warning)
		}
		duration, err := a.durationLine(ctx, cases, override)
		if err != nil {
			return err
		}
		printDryRun(a.stdout, cases, override, est, judging, duration)
		if len(compat.Skipped) > 0 {
			fmt.Fprintf(a.stdout, "  %s left out as incompatible with the model: %s\n", plural(len(compat.Skipped), "case"), skippedSummary(compat.Skipped))
			if !f.adapt {
				fmt.Fprintln(a.stdout, "  --adapt rewrites the requests that have an equivalent the model accepts")
			}
		}
		for _, note := range compat.Notes {
			fmt.Fprintf(a.stdout, "  Note: %s.\n", note)
		}
		if w := stalePrices(); w != "" {
			fmt.Fprintf(a.stdout, "  Warning: %s.\n", w)
		}
		if warning != "" {
			fmt.Fprintf(a.stdout, "\nWarning: %s.\n", warning)
		}
		return nil
	}
	client, target, err := a.client(ctx, cases, jm)
	if err != nil {
		return err
	}
	// What the target is serving is read before the first request, and
	// before there is a run: a refusal here leaves nothing behind.
	if err := statedir.Ensure(a.cfg.StateDir); err != nil {
		return err
	}
	serving, err := a.readTarget(ctx, cases, override.ExpectServed)
	if err != nil {
		return err
	}

	var jd *judgeUse
	if jm != nil {
		if jd, err = a.judging(*jm); err != nil {
			return err
		}
		if err := a.settle(ctx, jd, judgeInputs(cases, nil)); err != nil {
			return err
		}
	}

	runs, err := store.OpenRuns(ctx, a.runsPath(), store.ReadWrite)
	if err != nil {
		return err
	}
	defer func() { _ = runs.Close() }()
	if routeJudge {
		notes, err := a.judgeStanding(ctx, runs, jd, f.strictJudge, warning)
		if err != nil {
			return err
		}
		compat.Notes = append(compat.Notes, notes...)
	}
	ids := make([]int64, len(cases))
	for i, c := range cases {
		ids[i] = c.ID
	}
	run := store.Run{Override: override, Filter: sel.Filter, CaseIDs: ids, Version: Version, Compat: compat, DispatchOrder: a.dispatchOrder(cases)}
	if serving != nil {
		run.TargetIdentity = &serving.identity
	}
	if jm != nil {
		run.JudgeModel, run.JudgePromptHash = jm.String(), judge.PromptHash()
	}
	if run, err = runs.CreateRun(ctx, run); err != nil {
		return err
	}
	return a.execute(ctx, session{runs: runs, run: run, cases: cases, client: client, target: target, serving: serving, prices: prices, judge: jm, jd: jd, report: f.report,
		maxCost: a.cfg.Replay.MaxCostUSD, progress: progressLine(a.stderr)})
}

// session is one execution of a run: a new run, or a resumed one.
type session struct {
	runs         *store.Runs
	run          store.Run
	cases        []model.Case
	done, judged map[int64]bool // from an earlier execution; nil for a new run
	client       *provider.Client
	target       func(model.Case) *provider.Target // where each case is sent; nil: the providers' own APIs
	serving      *served                           // what the target serves, when it can say; nil otherwise
	prices       pricing.Table
	judge        *judge.Model // nil: answers are collected and not judged
	jd           *judgeUse    // how the judge is reached; nil: worked out from judge
	judgeOnly    bool         // judge the stored answers and replay nothing
	report       reportFlags
	maxCost      float64               // stop once the replies have cost this much; 0: no cap
	progress     func(replay.Progress) // nil: none is reported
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
	if jm.Route != "" {
		// A judge on a route: its standing, and whether it is the model
		// under test, are settled with its calibration record once the
		// route has said what it is serving (judgeStanding).
		if _, err := a.judgeRoute(jm); err != nil {
			return nil, "", err
		}
		return &jm, a.sameRouteWarning(jm, cases, nil), nil
	}
	warning := sameModelWarning(jm, cases, o)
	if warning == "" {
		return &jm, "", nil
	}
	if strict {
		return nil, "", exit.Usagef("%s (refused by --strict-judge)", warning)
	}
	a.log.Warn("the judge is the same model as the one under test", "judge", jm.String())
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
func estimateJudge(cases []model.Case, jm *judge.Model, price func(string, model.Usage) (float64, bool), votes int) judgeEstimate {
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
	est.costUSD, est.priced = price(jm.Name, u)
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
		if est.NoUsage > 0 && len(unknown) == len(est.Unknown) && est.NoUsage == sum(est.Unknown) {
			return exit.Usagef("a cost cap of %s cannot be kept: %s no token counts, so what a replay of %s costs cannot be estimated. Pass --allow-unknown-cost to run anyway",
				formatUSD(limit), verbPlural(est.NoUsage, "case has", "cases have"), itOrThem(est.NoUsage))
		}
		also := ""
		if est.NoUsage > 0 {
			also = fmt.Sprintf(" (%s no token counts)", verbPlural(est.NoUsage, "case has", "cases have"))
		}
		return exit.Usagef("a cost cap of %s cannot be kept: there is no price for %s%s. Add prices under pricing: in llmtap.yaml, or pass --allow-unknown-cost to run anyway, with those calls not counted towards the cap",
			formatUSD(limit), countedNames(unknown), also)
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
		cases = replay.MapModels(cases, run.Compat.ModelMap)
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
	sameWarning := ""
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
		if jm, sameWarning, err = a.chooseJudge(cases, run.Override, f.strictJudge); err != nil {
			return err
		}
	}
	switch flag := f.report.gateFlag; {
	case flag != "" && jm == nil:
		return exit.Usagef("--%s needs --judge: without a judge there are no verdicts to gate on", flag)
	case flag != "" && run.Override.IsZero():
		return errBaselineGate(flag)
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
	se := session{runs: runs, run: run, cases: cases, done: done, judged: judged, prices: a.prices(), judge: jm, report: f.report,
		maxCost: a.cfg.Replay.MaxCostUSD, progress: progressLine(a.stderr)}
	if len(todo) == 0 && len(unjudged) == 0 {
		fmt.Fprintf(a.stdout, "Run %s has nothing left to replay%s.\n\n", run.ID, map[bool]string{true: " or to judge"}[jm != nil])
		return a.execute(ctx, se)
	}
	judging := estimateJudge(append(append([]model.Case(nil), todo...), unjudged...), jm, a.judgePrice(jm), a.cfg.Judge.Votes)
	if err := a.checkCap(replay.EstimateWith(todo, run.Override, se.prices.Cost, a.freeReplay), judging, f.allowUnknownCost); err != nil {
		return err
	}
	if se.client, se.target, err = a.client(ctx, todo, jm); err != nil {
		return err
	}
	// A run that started against one served model continues against that
	// model or not at all.
	if run.TargetIdentity != nil && len(todo) > 0 {
		if se.serving, err = a.readTarget(ctx, todo, ""); err != nil {
			return err
		}
		switch {
		case se.serving == nil:
			return exit.Usagef("run %s was replayed against %s, and what the route is serving now could not be read; nothing was sent", run.ID, defang(run.TargetIdentity.String()))
		case !se.serving.identity.Equal(*run.TargetIdentity):
			return exit.Usagef("run %s was replayed against %s, and route %q is now serving %s; a resumed run keeps its model. Nothing was sent",
				run.ID, defang(run.TargetIdentity.String()), se.serving.route.Name, defang(se.serving.identity.String()))
		}
		if err := runs.ServedChanged(ctx, run.ID, nil); err != nil {
			return err
		}
	}
	if jm != nil {
		if se.jd, err = a.judging(*jm); err != nil {
			return err
		}
		if err := a.settle(ctx, se.jd, judgeInputs(append(append([]model.Case(nil), todo...), unjudged...), nil)); err != nil {
			return err
		}
	}
	if jm != nil && run.JudgeModel == "" {
		if err := a.adoptJudge(ctx, &se, f.strictJudge, sameWarning); err != nil {
			return err
		}
	}
	a.log.Info("resuming", "run", run.ID, "to_replay", len(todo), "to_judge", len(todo)+len(unjudged))
	return a.execute(ctx, se)
}

// prices is the embedded price table with the configured prices on top.
func (a *app) prices() pricing.Table {
	extra := make(map[string]pricing.Price, len(a.cfg.Pricing))
	for name, p := range a.cfg.Pricing {
		extra[name] = pricing.Price{Input: p.Input, Output: p.Output, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite, CacheWrite1h: p.CacheWrite1h}
	}
	return pricing.Default().With(extra)
}

// stalePrices is the warning for a price table that has not been checked
// for a while, or "".
func stalePrices() string {
	if !pricing.Stale(pricing.Now()) {
		return ""
	}
	return "the price table was checked on " + pricing.AsOf + ", more than 90 days ago, so costs may be out of date. Current prices can be set under pricing: in llmtap.yaml"
}

func formatUSD(v float64) string { return report.USD(v) }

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

const pricingHint = report.PricingHint

// printDryRun says what a replay would do, without doing it.
func printDryRun(w io.Writer, cases []model.Case, o model.Override, est replay.Estimated, judging judgeEstimate, duration string) {
	providers := map[string]int{}
	for _, c := range cases {
		providers[c.Provider]++
	}
	fmt.Fprintln(w, "Dry run: nothing was sent.")
	fmt.Fprintf(w, "  %s: %s\n", plural(est.Cases, "case"), countedNames(providers))
	fmt.Fprintf(w, "  estimated use, from what these cases used when captured: %d input tokens, %d output tokens\n", est.InputTokens, est.OutputTokens)
	if est.NoUsage > 0 {
		fmt.Fprintf(w, "  %s no token counts from capture: %s in neither estimate\n", verbPlural(est.NoUsage, "case has", "cases have"), itOrThem(est.NoUsage)+" "+isOrAre(est.NoUsage))
	}
	switch {
	case est.Free > 0 && est.Free == est.Cases:
		fmt.Fprintf(w, "  estimated replay cost: %s\n", report.FreeCost)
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
	if duration != "" {
		fmt.Fprintf(w, "  estimated duration: %s\n", duration)
	}
	if lines := changeLines(o, cases, nil); len(lines) == 0 {
		fmt.Fprintln(w, "\nSent as captured: nothing was changed.")
	} else {
		fmt.Fprintln(w, "\nChanged from the captured requests:")
		for _, line := range lines {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
}

// durationLine says, for a dry run, how long the replay is expected to
// take, or "" where the store holds nothing to estimate it from.
func (a *app) durationLine(ctx context.Context, cases []model.Case, o model.Override) (string, error) {
	golden, err := a.readGolden(ctx)
	if err != nil {
		return "", err
	}
	stored, err := golden.ServedTimings(ctx)
	if cerr := golden.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if d, shown := estimateDuration(cases, stored, o.ExpectServed); shown {
		return d.String(), nil
	}
	return "", nil
}

// execute carries out a run, prints its summary and turns how it ended
// into the command's result.
func (a *app) execute(ctx context.Context, se session) error {
	rep, out, err := a.carryOut(ctx, se, se.report.policy())
	if err != nil {
		return err
	}
	// How the run came to stop is known only now; the store keeps only
	// that it is incomplete.
	lead := ""
	switch out.Stopped {
	case replay.StoppedInterrupted:
		lead = "interrupted: "
	case replay.StoppedServedChanged:
		lead = "the served model changed during the run: "
	case replay.StoppedDuration:
		lead = fmt.Sprintf("stopped at the time limit of %s: ", a.cfg.Replay.MaxDuration)
	case replay.StoppedBudget:
		lead = fmt.Sprintf("stopped at the cost cap of %s, having spent %s in all: ", formatUSD(se.maxCost), formatUSD(rep.Cost.ReplayUSD+rep.Cost.JudgeUSD))
	}
	return a.deliver(rep, se.report, lead)
}

// carryOut replays and judges the cases of a session, closes the run
// store and returns the run's report. It prints nothing.
func (a *app) carryOut(ctx context.Context, se session, policy gate.Policy) (report.Report, replay.Outcome, error) {
	run, runs := se.run, se.runs
	opts := replay.Options{
		Free: a.freeReplay, MaxDuration: a.cfg.Replay.MaxDuration, Limit: a.routeLimit(ctx, se.cases),
		Cases: replay.InOrder(se.cases, run.DispatchOrder), Override: run.Override, Adapters: adapters(), Client: se.client, Target: se.target, Runs: runs, RunID: run.ID,
		Concurrency: a.cfg.Replay.Concurrency, RPS: a.cfg.Replay.RPS,
		Price: se.prices.Cost, MaxCostUSD: se.maxCost, Done: se.done, Judged: se.judged,
		Progress: se.progress, Headers: a.versionHeaders, Caps: a.accepts(), Compat: run.Compat,
	}
	if se.serving != nil {
		opts.Changed = se.serving.changed(ctx, runs, run.ID)
	}
	if se.judge != nil {
		jd := se.jd
		if jd == nil {
			var err error
			if jd, err = a.judging(*se.judge); err != nil {
				return report.Report{}, replay.Outcome{}, err
			}
		}
		opts.Judge, opts.JudgeOnly = jd.build(a, se.client), se.judgeOnly
	}
	a.log.Info("replay started", "run", run.ID, "cases", len(se.cases), "concurrency", a.cfg.Replay.Concurrency, "judge", run.JudgeModel)
	out, err := replay.Execute(ctx, opts)
	if err != nil {
		return report.Report{}, out, err
	}
	rep, err := a.buildReport(context.WithoutCancel(ctx), runs, run.ID, se.cases, policy)
	if err != nil {
		return report.Report{}, out, err
	}
	return rep, out, runs.Close()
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

func plural(n int, word string) string { return report.Plural(n, word) }

// adoptJudge makes the session's judge the judge of its run, which has
// none yet: for a judge on a route it first checks its standing, and
// keeps what it found as notes of the run.
func (a *app) adoptJudge(ctx context.Context, se *session, strict bool, sameModel string) error {
	if se.jd.route != nil {
		notes, err := a.judgeStanding(ctx, se.runs, se.jd, strict, sameModel)
		if err != nil {
			return err
		}
		for _, note := range notes {
			if err := se.runs.AddNote(ctx, se.run.ID, note); err != nil {
				return err
			}
		}
		se.run.Compat.Notes = append(se.run.Compat.Notes, notes...)
	}
	if err := se.runs.SetJudge(ctx, se.run.ID, se.judge.String(), judge.PromptHash()); err != nil {
		return err
	}
	se.run.JudgeModel, se.run.JudgePromptHash = se.judge.String(), judge.PromptHash()
	return nil
}
