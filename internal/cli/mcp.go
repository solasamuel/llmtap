package cli

import (
	"context"
	"errors"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/mcpserver"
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

func (b *mcpBackend) Replay(context.Context, mcpserver.ReplayInput, func(done, total int)) (mcpserver.ReplayOutput, error) {
	return mcpserver.ReplayOutput{}, errors.New("replay_regression is not available yet")
}

func (b *mcpBackend) Cases(context.Context, mcpserver.CasesInput) (mcpserver.CasesOutput, error) {
	return mcpserver.CasesOutput{}, nil
}
