// Package cli wires llmtap's commands. It parses flags and delegates; it
// holds no domain logic.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
)

// Build information, set with -ldflags "-X ...".
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// app carries what commands share.
type app struct {
	stdout, stderr io.Writer
	env            func(string) (string, bool)
}

// Run executes llmtap with args and returns the process exit code. Reports go
// to stdout; diagnostics go to stderr. Cancelling ctx stops the running
// command, which is how SIGINT and SIGTERM are delivered.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, env func(string) (string, bool)) int {
	a := &app{stdout: stdout, stderr: stderr, env: env}
	root := a.rootCmd()
	root.SetArgs(args)
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return exit.OK
	}
	// Commands classify their own errors (see runE). Anything unclassified
	// came from cobra's flag and argument parsing.
	if _, ok := exit.KindOf(err); !ok {
		err = exit.WithKind(exit.KindUsage, err)
	}
	fmt.Fprintf(stderr, "llmtap: %v\n", err)
	if exit.Code(err) == exit.Usage {
		fmt.Fprintf(stderr, "\n%s", cmd.UsageString())
	}
	return exit.Code(err)
}

func (a *app) rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "llmtap",
		Short:         "Capture your real LLM traffic and turn it into a regression suite",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetOut(a.stdout)
	root.SetErr(a.stderr)

	root.AddCommand(
		a.recordCmd(),
		a.replayCmd(),
		stub("cases", "List and inspect captured cases", "M2"),
		stub("prompts", "List the system prompts found in a store", "M2"),
		stub("stats", "Show cost and latency statistics", "M4"),
		stub("export", "Export a store as deterministic JSONL fixtures", "M4"),
		stub("import", "Import JSONL fixtures into a store", "M4"),
		stub("scan", "Re-check a store against the current redaction rules", "M4"),
		stub("runs", "List past replay runs", "M5"),
		stub("report", "Re-render the report of a past run", "M5"),
		stub("mcp", "Serve the MCP tools over stdio", "M4"),
		a.versionCmd(),
	)
	return root
}

// runE adapts a command body so that every error it returns has a kind. An
// unclassified error from command code is a runtime failure.
func runE(fn func(cmd *cobra.Command, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		err := fn(cmd, args)
		if err == nil {
			return nil
		}
		if _, ok := exit.KindOf(err); ok {
			return err
		}
		if errors.Is(err, context.Canceled) {
			return exit.Runtimef("interrupted")
		}
		return exit.WithKind(exit.KindRuntime, err)
	}
}

// stub is a command whose implementation lands in a later milestone.
func stub(name, short, milestone string) *cobra.Command {
	return &cobra.Command{
		Use:   name,
		Short: short,
		RunE: runE(func(*cobra.Command, []string) error {
			return exit.Runtimef("%s is not implemented yet (planned for %s)", name, milestone)
		}),
	}
}

func (a *app) versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the llmtap version",
		Args:  cobra.NoArgs,
		RunE: runE(func(*cobra.Command, []string) error {
			fmt.Fprintf(a.stdout, "llmtap %s (commit %s, built %s)\n", Version, Commit, Date)
			return nil
		}),
	}
}

func (a *app) replayCmd() *cobra.Command {
	var store string
	cmd := &cobra.Command{
		Use:   "replay",
		Short: "Replay captured cases against a changed prompt, model or parameters",
		Args:  cobra.NoArgs,
		RunE: runE(func(*cobra.Command, []string) error {
			if store == "" {
				return exit.Usagef("--store is required")
			}
			return exit.Runtimef("replay is not implemented yet (planned for M2)")
		}),
	}
	cmd.Flags().StringVar(&store, "store", "", "golden store to replay from")
	return cmd
}
