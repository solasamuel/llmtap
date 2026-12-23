package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/gate"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/mcpserver"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/report"
	"github.com/solasamuel/llmtap/internal/statedir"
	"github.com/solasamuel/llmtap/internal/store"
)

func (a *app) mcpCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve the MCP tools over stdio",
		Long: `Run an MCP server on standard input and output, for a coding assistant.

It offers two tools. replay_regression replays captured cases with a changed
system prompt or model and has a judge compare the answers; it calls the
provider and spends money, within the caps set here. cases shows captured
cases and sends nothing.

Standard output carries the protocol and nothing else; logs go to standard
error. The server runs until its input closes.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error { return a.mcp(cmd.Context()) }),
	}
	fs := cmd.Flags()
	bind(fs, "store", "store", "golden store the tools read")
	bind(fs, "max-cases", "mcp.max_cases", "the most cases one replay_regression call may replay (default 50)")
	bind(fs, "max-cost", "mcp.max_cost_usd", "stop a replay_regression call once it has cost this many `USD` (default 1; 0: no cap)")
	bind(fs, "concurrency", "replay.concurrency", "requests in flight at once (default 4)")
	bind(fs, "rps", "replay.rps", "start at most this many requests a second (default: no limit)")
	bind(fs, "timeout", "replay.timeout", "give up on a request after this long (default 2m)")
	bind(fs, "judge-model", "judge.model", "the judge: `provider:model`, or a model id (default: a current Claude model that is not under test)")
	bind(fs, "judge-votes", "judge.votes", "ask the judge this many times per case and take the majority (default 1)")
	bind(fs, "replay-upstream", "replay.upstream", "send requests to this gateway or test server instead of the providers")
	return cmd
}

func (a *app) mcp(ctx context.Context) error {
	// Open the store once before serving: a path that is wrong should stop
	// the server at start, where the client shows the reason, and not turn
	// every later tool call into the same error.
	golden, err := a.readGolden(ctx)
	if err != nil {
		return err
	}
	if err := golden.Close(); err != nil {
		return err
	}
	a.log.Info("mcp server started", "store", a.cfg.Store, "max_cases", a.cfg.MCP.MaxCases, "max_cost_usd", a.cfg.MCP.MaxCostUSD)
	err = mcpserver.Serve(ctx, &mcpBackend{app: a, busy: make(chan struct{}, 1)},
		mcpserver.Options{Version: Version, MaxCases: a.cfg.MCP.MaxCases, Log: a.log}, a.stdin, a.stdout)
	a.log.Info("mcp server stopped")
	return err
}

// mcpBackend does the tools' work with the same engine as the commands.
type mcpBackend struct {
	app *app
	// busy lets one replay run at a time: two would share the cost cap of
	// neither and write to the run store at once.
	busy chan struct{}
}

// Replay is replay_regression: a judged replay of the selected cases
// under the change, within the server's caps.
func (b *mcpBackend) Replay(ctx context.Context, in mcpserver.ReplayInput, progress func(done, total int)) (mcpserver.ReplayOutput, error) {
	var none mcpserver.ReplayOutput
	select {
	case b.busy <- struct{}{}:
		defer func() { <-b.busy }()
	case <-ctx.Done():
		return none, ctx.Err()
	}
	a := b.app

	var override model.Override
	if in.Prompt != "" {
		override.Prompt = &in.Prompt
	}
	for _, p := range in.PromptPatch {
		override.PromptPatch = append(override.PromptPatch, model.Patch{Find: p.Find, Replace: p.Replace})
	}
	if in.Model != "" {
		override.Model = &in.Model
	}
	if err := override.Validate(); err != nil {
		return none, err
	}
	sel := replay.Selection{Filter: store.Filter{PromptFP: in.PromptID, Limit: in.Limit, Agent: in.Agent}}
	if f := in.Filter; f != nil {
		sel.Filter.Provider, sel.Filter.Model, sel.Filter.Tag, sel.Filter.Text = f.Provider, f.Model, f.Tag, f.Text
	}

	golden, err := a.readGolden(ctx)
	if err != nil {
		return none, err
	}
	if err := knownAgent(ctx, golden, in.Agent); err != nil {
		_ = golden.Close()
		return none, err
	}
	cases, err := replay.Select(ctx, golden, sel)
	if cerr := golden.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return none, err
	case len(cases) == 0:
		return none, errors.New("no cases in the store match; call the cases tool to see which models and prompt ids it holds")
	}
	var ambiguous *replay.AmbiguousPromptError
	if err := replay.CheckPromptTarget(cases, override); errors.As(err, &ambiguous) {
		return none, errors.New(ambiguousPrompt(ambiguous))
	} else if err != nil {
		return none, err
	}
	jm, warning, err := a.chooseJudge(cases, override, false)
	if err != nil {
		return none, err
	}

	// The cap of a call is the server's, and the lower of the two when
	// replays have one as well.
	limit, setting := a.cfg.MCP.MaxCostUSD, "mcp.max_cost_usd"
	if r := a.cfg.Replay.MaxCostUSD; r > 0 && (limit == 0 || r < limit) {
		limit, setting = r, "replay.max_cost_usd"
	}
	prices := a.prices()
	est := replay.Estimate(cases, override, prices.Cost)
	unknown := map[string]int{}
	maps.Copy(unknown, est.Unknown)
	if judging := estimateJudge(cases, jm, a.judgePrice(jm), a.cfg.Judge.Votes); !judging.priced {
		unknown[jm.Name+" (the judge)"] = judging.calls
	}
	if limit > 0 && len(unknown) > 0 {
		return none, fmt.Errorf("the cost cap of %s a call (%s) cannot be kept: there is no price for %s. Replay on a model with a known price by passing model, or ask the user to add prices under pricing: in llmtap.yaml",
			formatUSD(limit), setting, countedNames(unknown))
	}
	cases, compat, err := a.preflight(cases, override, store.Compat{})
	if err != nil {
		return none, err
	}
	client, target, err := a.client(ctx, cases, jm)
	if err != nil {
		return none, err
	}
	if err := statedir.Ensure(a.cfg.StateDir); err != nil {
		return none, err
	}
	runs, err := store.OpenRuns(ctx, a.runsPath(), store.ReadWrite)
	if err != nil {
		return none, err
	}
	defer func() { _ = runs.Close() }()
	ids := make([]int64, len(cases))
	for i, c := range cases {
		ids[i] = c.ID
	}
	run, err := runs.CreateRun(ctx, store.Run{Override: override, Filter: sel.Filter, CaseIDs: ids, Version: Version, Compat: compat,
		JudgeModel: jm.String(), JudgePromptHash: judge.PromptHash()})
	if err != nil {
		return none, err
	}
	rep, outcome, err := a.carryOut(ctx, session{runs: runs, run: run, cases: cases, client: client, target: target, prices: prices, judge: jm,
		maxCost: limit, progress: func(p replay.Progress) { progress(p.Done, p.Total) }}, gate.Default())
	if err != nil {
		return none, err
	}
	if outcome.Stopped == replay.StoppedInterrupted {
		// Nobody is waiting for the answer. What was done is in the run store.
		return none, context.Cause(ctx)
	}

	out := replayOutput(rep)
	if outcome.Stopped == replay.StoppedBudget {
		out.Notes = append(out.Notes, fmt.Sprintf("stopped at the cost cap of %s a call (%s): %d of %d cases were replayed. Narrow the selection with filter or a lower limit to cover it within the cap",
			formatUSD(limit), setting, rep.Counts.Replayed, rep.Counts.Cases))
	}
	if warning != "" {
		out.Notes = append(out.Notes, warning)
	}
	out.Notes = append(out.Notes, rep.Notes...)
	if n := len(rep.Skipped); n > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%s left out as incompatible with the model and not replayed: %s", plural(n, "case"), skippedSummary(compat.Skipped)))
	}
	return out, nil
}

// ambiguousPrompt is the refusal to write one prompt over several, with
// what an agent needs to choose.
func ambiguousPrompt(e *replay.AmbiguousPromptError) string {
	var b strings.Builder
	fmt.Fprintf(&b, "prompt would replace %d different system prompts in the selected cases:\n", len(e.Prompts))
	for _, p := range e.Prompts {
		preview := fmt.Sprintf("%q", p.Preview)
		if p.Fingerprint == model.NoPrompt {
			preview = "(no system prompt)"
		}
		fmt.Fprintf(&b, "  %-12s  %s  %s\n", p.Fingerprint, plural(p.Cases, "case"), preview)
	}
	b.WriteString("Pass prompt_id with the fingerprint of the prompt you changed, or use prompt_patch to edit each prompt in place.")
	return b.String()
}

// maxFailures is how many failed cases a result spells out.
const maxFailures = 5

// replayOutput is a run's report as the tool returns it.
func replayOutput(rep report.Report) mcpserver.ReplayOutput {
	c := rep.Counts
	out := mcpserver.ReplayOutput{
		RunID: rep.Run.ID, Status: rep.Run.Status,
		Counts: mcpserver.Counts{Cases: c.Cases, Replayed: c.Replayed, Equivalent: c.Equivalent, Improved: c.Improved, Regressed: c.Regressed,
			ReplayErrors: c.ReplayErrors, JudgeErrors: c.JudgeErrors, NotAttempted: c.NotAttempted},
		Cost: mcpserver.Cost{ReplayUSD: rep.Cost.ReplayUSD, JudgeUSD: rep.Cost.JudgeUSD, TotalUSD: rep.Cost.ReplayUSD + rep.Cost.JudgeUSD,
			Unpriced: rep.Cost.UnknownReplies + rep.Cost.UnknownVerdicts},
		Notes: slices.Clone(rep.Warnings),
	}
	switch {
	case rep.Gate.Passed:
		out.Verdict = mcpserver.VerdictPass
		out.Summary = fmt.Sprintf("none of the %s regressed", plural(c.Equivalent+c.Improved, "judged case"))
	case rep.Gate.Exit == exit.Regression:
		out.Verdict, out.Summary = mcpserver.VerdictRegressed, strings.Join(rep.Gate.Reasons, "; ")
	default:
		out.Verdict, out.Summary = mcpserver.VerdictInconclusive, strings.Join(rep.Gate.Reasons, "; ")
	}
	for _, rc := range rep.Cases {
		switch rc.Status {
		case report.Regressed:
			out.Regressed = append(out.Regressed, mcpserver.Regression{CaseID: rc.ID, Model: rc.ReplayModel, Score: rc.Score, Reason: rc.Reason, Original: rc.Original, New: rc.New})
		case report.ReplayError, report.JudgeError:
			if len(out.Failures) < maxFailures {
				out.Failures = append(out.Failures, mcpserver.Failure{CaseID: rc.ID, Kind: rc.ErrorKind, Error: rc.Error})
			}
		}
	}
	slices.SortStableFunc(out.Regressed, func(x, y mcpserver.Regression) int {
		return cmp.Compare(scoreOf(x.Score), scoreOf(y.Score))
	})
	return out
}

func scoreOf(s *float64) float64 {
	if s == nil {
		return 0
	}
	return *s
}

// Cases is the cases tool: the newest matching cases as the store holds
// them. It opens the golden store read-only and nothing else.
func (b *mcpBackend) Cases(ctx context.Context, in mcpserver.CasesInput) (mcpserver.CasesOutput, error) {
	var out mcpserver.CasesOutput
	golden, err := b.app.readGolden(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = golden.Close() }()
	if err := knownAgent(ctx, golden, in.Agent); err != nil {
		return out, err
	}
	f := store.Filter{Model: in.Model, PromptFP: in.PromptID, Text: in.Text, Agent: in.Agent}
	if out.Total, err = golden.Count(ctx, f); err != nil {
		return out, err
	}
	// The store pages from the oldest; the newest are the last page.
	f.Limit, f.Offset = in.Limit, max(0, out.Total-in.Limit)
	cases, err := golden.Cases(ctx, f)
	if err != nil {
		return out, err
	}
	for _, c := range slices.Backward(cases) {
		shown := mcpserver.Case{
			ID: c.ID, CapturedAt: c.CapturedAt.UTC().Format(time.RFC3339), Provider: c.Provider, Model: c.Model, PromptID: c.PromptFP, Agent: c.Agent,
			Tags: c.Tags, System: c.Canonical.SystemText(), Messages: []mcpserver.Message{}, Output: judge.RenderOutput(c.Output),
		}
		for _, m := range c.Canonical.Messages {
			shown.Messages = append(shown.Messages, mcpserver.Message{Role: m.Role, Text: judge.RenderOutput(model.Output{Blocks: m.Content})})
		}
		out.Cases = append(out.Cases, shown)
	}
	return out, golden.Close()
}

// knownAgent refuses an agent argument that no case in the store has: a
// label that could not be one, or a name that was mistyped. The error
// names it, with the agents the store does hold.
func knownAgent(ctx context.Context, golden *store.Golden, agent string) error {
	if agent == "" {
		return nil
	}
	// The argument is text from outside: only a label is ever echoed.
	if !model.ValidAgent(agent) {
		return fmt.Errorf("agent %q is not an agent label: at most 64 letters, digits, '.', '_' and '-'", agent)
	}
	agents, err := golden.Agents(ctx, store.Filter{})
	if err != nil {
		return err
	}
	var names []string
	for _, a := range agents {
		if a.Agent == agent {
			return nil
		}
		if a.Agent != "" {
			names = append(names, a.Agent)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("no case in the store has the agent %q: its cases carry no agent labels", agent)
	}
	return fmt.Errorf("no case in the store has the agent %q; the agents it holds are %s", agent, strings.Join(names, ", "))
}
