package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// defaultRuns is how many runs `llmtap runs` lists unless told otherwise.
const defaultRuns = 20

func (a *app) runsCmd() *cobra.Command {
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "runs",
		Short: "List past replay runs",
		Long: `Runs lists the replays recorded in the run store (runs.db in the state
directory), the newest first. A run whose status is still "running" was
killed before it could finish; replay --resume continues it.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if limit < 0 {
				return exit.Usagef("--limit: %d is negative", limit)
			}
			list, err := a.listRuns(cmd.Context(), limit)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(a.stdout, struct {
					Runs []store.Run `json:"runs"`
				}{list})
			}
			if len(list) == 0 {
				fmt.Fprintf(a.stdout, "No runs in %s.\n", a.runsPath())
				return nil
			}
			tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "RUN\tSTARTED\tSTATUS\tCASES\tREPLAYED\tFAILED\tCOST\tCHANGE")
			for _, run := range list {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\n", run.ID, run.StartedAt.Local().Format("2006-01-02 15:04"), run.Status,
					len(run.CaseIDs), run.Totals.Replayed, run.Totals.ReplayErrors, runCost(run.Totals), describeOverride(run.Override))
			}
			return tw.Flush()
		}),
	}
	cmd.Flags().IntVar(&limit, "limit", defaultRuns, "list at most `N` runs (0: all)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the runs as JSON")
	return cmd
}

// listRuns reads the run store without creating or changing it. No run
// store is no runs, not an error: nothing has been replayed here yet.
func (a *app) listRuns(ctx context.Context, limit int) ([]store.Run, error) {
	list := []store.Run{}
	if _, err := os.Stat(a.runsPath()); errors.Is(err, os.ErrNotExist) {
		return list, nil
	}
	runs, err := store.OpenRuns(ctx, a.runsPath(), store.ReadOnly)
	if err != nil {
		return nil, err
	}
	defer func() { _ = runs.Close() }()
	got, err := runs.Runs(ctx, limit)
	if err != nil {
		return nil, err
	}
	return append(list, got...), nil
}

// runCost is a run's replay cost for the table. What is unknown is shown
// as unknown: "+?" after a sum says some replies are not in it.
func runCost(t store.Totals) string {
	switch {
	case t.Replayed == 0:
		return "-"
	case t.UnknownCost == t.Replayed:
		return "unknown"
	case t.UnknownCost > 0:
		return formatUSD(t.ReplayCostUSD) + " +?"
	}
	return formatUSD(t.ReplayCostUSD)
}

// describeOverride says in a few words what a run changed.
func describeOverride(o model.Override) string {
	if o.IsZero() {
		return "baseline"
	}
	var parts []string
	if o.Prompt != nil {
		parts = append(parts, "prompt "+model.PromptFingerprint(*o.Prompt))
	}
	if n := len(o.PromptPatch); n == 1 {
		parts = append(parts, "prompt patch")
	} else if n > 1 {
		parts = append(parts, fmt.Sprintf("%d prompt patches", n))
	}
	if o.Model != nil {
		parts = append(parts, "model="+*o.Model)
	}
	if o.ExpectServed != "" {
		parts = append(parts, "served="+defang(o.ExpectServed))
	}
	names := make([]string, 0, len(o.Params))
	for name := range o.Params {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(append(parts, names...), ", ")
}
