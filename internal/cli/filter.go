package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// filterFlag adds --filter, the selection every command that reads cases
// shares.
func filterFlag(fs *pflag.FlagSet, into *[]string) {
	fs.StringArrayVar(into, "filter", nil, "only matching cases: `key=value` with key provider, model, tag, text, agent, since or until (repeatable)")
}

// applyFilters reads --filter values into a store filter.
func applyFilters(f *store.Filter, filters []string, now time.Time) error {
	for _, kv := range filters {
		key, value, ok := strings.Cut(kv, "=")
		key = strings.TrimSpace(key)
		if !ok || value == "" {
			return exit.Usagef("--filter: %q is not key=value", kv)
		}
		var err error
		switch key {
		case "provider":
			f.Provider = value
		case "model":
			f.Model = value
		case "tag":
			f.Tag = value
		case "text":
			f.Text = value
		case "agent":
			// No case has an agent that is not a label, so this could
			// only ever select nothing: more likely a mistake.
			if !model.ValidAgent(value) {
				return exit.Usagef("--filter agent: %q is not an agent label: at most 64 letters, digits, '.', '_' and '-'", value)
			}
			f.Agent = value
		case "since":
			f.Since, err = parseWhen("filter since", value, now)
		case "until":
			f.Until, err = parseWhen("filter until", value, now)
		default:
			return exit.Usagef("--filter: unknown key %q; use provider, model, tag, text, agent, since or until", key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (a *app) agentsCmd() *cobra.Command {
	var (
		asJSON  bool
		filters []string
	)
	cmd := &cobra.Command{
		Use:   "agents",
		Short: "List the agents whose cases a store holds",
		Long: `Agents lists each agent label in the golden store with how many cases it
has, the models it called and the fingerprints of its system prompts (see
` + "`llmtap prompts`" + `). Cases without a label are counted on a last line.

A case gets its label from the request header named by
control_headers.agent, or else from its route's agent. A label says which
agent a client claimed to be: it is for finding cases, not an identity.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			var f store.Filter
			if err := applyFilters(&f, filters, time.Now()); err != nil {
				return err
			}
			g, err := a.readGolden(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = g.Close() }()
			agents, err := g.Agents(cmd.Context(), f)
			if err != nil {
				return err
			}
			if asJSON {
				if agents == nil {
					agents = []store.AgentSummary{}
				}
				return printJSON(a.stdout, struct {
					Agents []store.AgentSummary `json:"agents"`
				}{agents})
			}
			if len(agents) == 0 {
				fmt.Fprintln(a.stderr, "llmtap: no cases match")
				return nil
			}
			tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "AGENT\tCASES\tMODELS\tPROMPTS")
			for _, s := range agents {
				name := s.Agent
				if name == "" {
					name = "(none)"
				}
				fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", name, s.Cases, strings.Join(s.Models, ","), strings.Join(s.Prompts, ","))
			}
			return tw.Flush()
		}),
	}
	bind(cmd.Flags(), "store", "store", "golden store to read")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON instead of text")
	filterFlag(cmd.Flags(), &filters)
	return cmd
}
