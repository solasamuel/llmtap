package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/platform"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/report"
	"github.com/solasamuel/llmtap/internal/store"
)

// defaultLimit is how many cases `llmtap cases` lists unless told otherwise.
const defaultLimit = 50

// readGolden opens the configured golden store for reading. Commands that
// only read never create a store and never change one.
func (a *app) readGolden(ctx context.Context) (*store.Golden, error) {
	if a.cfg.Store == "" {
		return nil, errRequired("store")
	}
	return store.OpenGolden(ctx, a.cfg.Store, store.ReadOnly)
}

// printJSON writes v as indented JSON. Text is not HTML-escaped: this is a
// terminal, and "<" should read as "<".
func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// parseWhen reads a point in time from a flag: an RFC 3339 time, a date
// (midnight UTC), or how long ago, such as 36h, 90m or 7d.
func parseWhen(flag, v string, now time.Time) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, nil
		}
	}
	ago, rest := time.Duration(0), v
	if d, after, ok := strings.Cut(v, "d"); ok {
		if days, err := strconv.Atoi(d); err == nil && days >= 0 {
			ago, rest = time.Duration(days)*24*time.Hour, after
		}
	}
	if rest != "" {
		d, err := time.ParseDuration(rest)
		if err != nil || d < 0 {
			return time.Time{}, exit.Usagef("--%s: %q is not a time; use an RFC 3339 time, a date like 2026-12-01, or how long ago like 36h or 7d", flag, v)
		}
		ago += d
	}
	return now.Add(-ago), nil
}

// listedCase is one case in `llmtap cases --json`: what identifies and
// measures it, with previews of what was said. `cases show ID --json`
// prints a case in full.
type listedCase struct {
	ID         int64     `json:"id"`
	CapturedAt time.Time `json:"captured_at"`
	Provider   string    `json:"provider"`
	Endpoint   string    `json:"endpoint"`
	Route      string    `json:"route"` // the route it came through; "default" without a route table
	// Egress is "local" for a case captured through a private route,
	// which stays on local hosts.
	Egress string `json:"egress,omitempty"`
	// Agent is the agent label the case was captured with, if any.
	Agent string `json:"agent,omitempty"`
	// ServedModel is what the server was serving when the case was
	// captured; null when the route could not say.
	ServedModel   *model.ServedModel `json:"served_model"`
	Model         string             `json:"model"`
	Platform      string             `json:"platform,omitempty"` // the cloud platform it was captured through, if any
	PromptFP      string             `json:"prompt_fp"`
	RequestHash   string             `json:"request_hash"`
	Copy          int                `json:"copy"`
	Stream        bool               `json:"stream"`
	HitCount      int                `json:"hit_count"`
	Tags          []string           `json:"tags"`
	LatencyMs     int64              `json:"latency_ms"`
	TTFBMs        int64              `json:"ttfb_ms"`
	Usage         model.Usage        `json:"usage"`
	CostUSD       *float64           `json:"cost_usd"` // null: the model's price is unknown
	InputPreview  string             `json:"input_preview"`
	OutputPreview string             `json:"output_preview"`
}

// caseList is the whole of `llmtap cases --json`.
type caseList struct {
	Total  int          `json:"total"` // cases matching the filter, of which Cases is one page
	Offset int          `json:"offset"`
	Cases  []listedCase `json:"cases"`
}

// jsonPreview and tablePreview are how much of the input and output a
// listing shows, in characters.
const (
	jsonPreview  = 200
	tablePreview = 48
)

// lastUserText is what the user last said in a conversation.
func lastUserText(conv model.Conversation) string {
	for i := len(conv.Messages) - 1; i >= 0; i-- {
		if m := conv.Messages[i]; m.Role == model.RoleUser {
			var parts []string
			for _, b := range m.Content {
				if b.Type == model.BlockText {
					parts = append(parts, b.Text)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n")
			}
		}
	}
	return ""
}

func listed(c model.Case) listedCase {
	tags := c.Tags
	if tags == nil {
		tags = []string{}
	}
	return listedCase{
		ID: c.ID, CapturedAt: c.CapturedAt, Provider: c.Provider, Endpoint: c.Endpoint, Route: c.RouteName(), Egress: c.Egress, Agent: c.Agent, ServedModel: c.ServedModel, Model: c.Model, Platform: c.Canonical.Platform,
		PromptFP: c.PromptFP, RequestHash: c.RequestHash, Copy: c.Copy, Stream: c.Stream, HitCount: c.HitCount,
		Tags: tags, LatencyMs: c.LatencyMs, TTFBMs: c.TTFBMs, Usage: c.Usage, CostUSD: c.CostUSD,
		InputPreview:  store.Preview(lastUserText(c.Canonical), jsonPreview),
		OutputPreview: store.Preview(c.Output.Text(), jsonPreview),
	}
}

func (a *app) casesCmd() *cobra.Command {
	var (
		f            store.Filter
		since, until string
		asJSON       bool
		grouped      bool
		filters      []string
	)
	cmd := &cobra.Command{
		Use:   "cases",
		Short: "List and inspect captured cases",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			now := time.Now()
			var err error
			if f.Since, err = parseWhen("since", since, now); err != nil {
				return err
			}
			if f.Until, err = parseWhen("until", until, now); err != nil {
				return err
			}
			if err := applyFilters(&f, filters, now); err != nil {
				return err
			}
			if f.Limit < 0 || f.Offset < 0 {
				return exit.Usagef("--limit and --offset cannot be negative")
			}
			if !cmd.Flags().Changed("id") {
				f.IDs = nil
			}
			g, err := a.readGolden(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = g.Close() }()
			cases, err := g.Cases(cmd.Context(), f)
			if err != nil {
				return err
			}
			total, err := g.Count(cmd.Context(), f)
			if err != nil {
				return err
			}
			if grouped {
				return printConversations(a.stdout, replay.Conversations(cases), total, asJSON)
			}
			if asJSON {
				out := caseList{Total: total, Offset: f.Offset, Cases: make([]listedCase, len(cases))}
				for i, c := range cases {
					out.Cases[i] = listed(c)
					out.Cases[i].CostUSD, _ = a.caseCost(c)
				}
				return printJSON(a.stdout, out)
			}
			if len(cases) == 0 {
				if total > 0 {
					fmt.Fprintf(a.stderr, "llmtap: no cases at offset %d; %d match\n", f.Offset, total)
				} else {
					fmt.Fprintln(a.stderr, "llmtap: no cases match")
				}
				return nil
			}
			if err := casesTable(a.stdout, cases); err != nil {
				return err
			}
			if len(cases) < total {
				fmt.Fprintf(a.stderr, "llmtap: showing %d of %d cases; use --limit and --offset to see the rest\n", len(cases), total)
			}
			return nil
		}),
	}
	bind(cmd.PersistentFlags(), "store", "store", "golden store to read")
	cmd.PersistentFlags().BoolVar(&asJSON, "json", false, "print JSON instead of text")
	fl := cmd.Flags()
	fl.StringVar(&f.Provider, "provider", "", "only cases from this provider (anthropic, openai)")
	fl.StringVar(&f.Model, "model", "", "only cases for this model")
	fl.StringVar(&f.PromptFP, "prompt", "", "only cases with this prompt fingerprint (see `llmtap prompts`; \"none\" for no system prompt)")
	fl.StringVar(&since, "since", "", "only cases captured at or after this time (RFC 3339, a date, or how long ago: 36h, 7d)")
	fl.StringVar(&until, "until", "", "only cases captured before this time")
	fl.Int64SliceVar(&f.IDs, "id", nil, "only these case ids (comma-separated, repeatable)")
	fl.StringVar(&f.Tag, "tag", "", "only cases with this tag")
	fl.StringVar(&f.Text, "text", "", "only cases whose prompt, messages, tool inputs or output contain this text")
	fl.IntVar(&f.Limit, "limit", defaultLimit, "most cases to list; 0 for all")
	fl.IntVar(&f.Offset, "offset", 0, "skip this many cases first")
	filterFlag(fl, &filters)
	fl.BoolVar(&grouped, "conversations", false, "group the listed cases that are successive turns of one conversation, each request extending the one before")

	show := &cobra.Command{
		Use:   "show ID",
		Short: "Print one case: its request and its response",
		Args:  cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil || id < 1 {
				return exit.Usagef("%q is not a case id; ids are the numbers in the first column of `llmtap cases`", args[0])
			}
			g, err := a.readGolden(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = g.Close() }()
			c, err := g.Case(cmd.Context(), id)
			if errors.Is(err, store.ErrNotFound) {
				return exit.Runtimef("no case %d in %s", id, a.cfg.Store)
			}
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(a.stdout, c)
			}
			_, cost := a.caseCost(c)
			return showCase(a.stdout, c, cost)
		}),
	}
	cmd.AddCommand(show)
	return cmd
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func casesTable(w io.Writer, cases []model.Case) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tCAPTURED\tPROVIDER\tMODEL\tPROMPT\tHITS\tTOKENS\tMS\tTAGS\tINPUT")
	for _, c := range cases {
		tokens := "unknown"
		if !c.Usage.Unknown {
			tokens = fmt.Sprintf("%d/%d", c.Usage.InputTokens, c.Usage.OutputTokens)
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%d\t%s\t%d\t%s\t%s\n",
			c.ID, c.CapturedAt.Format("2006-01-02 15:04"), c.Provider, c.Model, c.PromptFP, c.HitCount,
			tokens, c.LatencyMs, dash(strings.Join(c.Tags, ",")),
			store.Preview(lastUserText(c.Canonical), tablePreview))
	}
	return tw.Flush()
}

// conversationList is what `cases --conversations --json` prints.
type conversationList struct {
	Total         int                  `json:"total"` // cases matching the filter
	Conversations []listedConversation `json:"conversations"`
}

type listedConversation struct {
	Turns int     `json:"turns"`
	Cases []int64 `json:"cases"` // in turn order; the last is the one replay --last-turn sends
}

func printConversations(w io.Writer, groups [][]model.Case, total int, asJSON bool) error {
	if asJSON {
		out := conversationList{Total: total, Conversations: make([]listedConversation, len(groups))}
		for i, g := range groups {
			out.Conversations[i] = listedConversation{Turns: len(g), Cases: make([]int64, len(g))}
			for j, c := range g {
				out.Conversations[i].Cases[j] = c.ID
			}
		}
		return printJSON(w, out)
	}
	for i, g := range groups {
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "conversation %d: %s, cases %d to %d\n", i+1, plural(len(g), "turn"), g[0].ID, g[len(g)-1].ID)
		if err := casesTable(w, g); err != nil {
			return err
		}
	}
	return nil
}

// featureNotes says, for the summary of a case, what its provider
// features mean for a replay.
func featureNotes(features []string) []string {
	var notes []string
	for _, f := range features {
		switch f {
		case model.FeatureCacheControl:
			notes = append(notes, "uses the prompt cache")
		case model.FeatureSystemInConversation:
			notes = append(notes, "system message in the conversation: --prompt and --prompt-patch do not change it")
		case model.FeatureExternalReference:
			notes = append(notes, "points at a file or a container held by the provider: it replays only while that exists")
		default:
			notes = append(notes, f)
		}
	}
	return notes
}

// caseCost is what a captured call cost. Nothing is stored at capture, so
// it is worked out from the token counts at the prices llmtap has today,
// as stats does. Bedrock and Vertex AI set their own prices, which llmtap
// does not have: a case recorded there has no cost.
func (a *app) caseCost(c model.Case) (cost *float64, text string) {
	// A free route costs nothing whatever was counted, or not counted.
	if _, _, free := a.routed().Cost(c.RouteName(), "", "", model.Usage{Unknown: true}); free {
		zero := 0.0
		return &zero, report.FreeCost
	}
	if c.Usage.Unknown {
		return nil, "unknown (no token counts)"
	}
	if c.CostUSD != nil {
		return c.CostUSD, formatUSD(*c.CostUSD)
	}
	if v, ok := a.prices().CostOn(c.Canonical.Platform, c.Model, c.Usage); ok {
		return &v, formatUSD(v) + " at today's prices"
	}
	switch p := c.Canonical.Platform; p {
	case platform.Bedrock, platform.Vertex:
		return nil, "unknown (" + p + " sets its own prices)"
	}
	return nil, "unknown (no price for this model)"
}

// headerLines renders the request headers stored with a case, one
// "Name: value" line each, sorted by name. The store holds only headers
// on the allowlist, after redaction, so no credential can be among them.
func headerLines(h map[string][]string) []string {
	var lines []string
	for name, values := range h {
		for _, v := range values {
			lines = append(lines, http.CanonicalHeaderKey(name)+": "+v)
		}
	}
	if len(lines) == 0 {
		return []string{"none"}
	}
	sort.Strings(lines)
	return lines
}

func showCase(w io.Writer, c model.Case, cost string) error {
	stream := "no"
	if c.Stream {
		stream = "yes"
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "case %d\t%s  %s  %s\n", c.ID, c.Provider, c.Model, c.Endpoint)
	if p := c.Canonical.Platform; p != "" {
		fmt.Fprintf(tw, "platform\t%s (stored as a Claude API request; a replay goes to the Claude API)\n", p)
	}
	fmt.Fprintf(tw, "captured\t%s\n", c.CapturedAt.Format("2006-01-02 15:04:05 MST"))
	fmt.Fprintf(tw, "route\t%s\n", c.RouteName())
	if c.Agent != "" {
		fmt.Fprintf(tw, "agent\t%s\n", c.Agent)
	}
	if c.Private() {
		fmt.Fprintf(tw, "egress\tlocal (captured through a private route: replayed and judged on local hosts only)\n")
	}
	if c.ServedModel != nil {
		fmt.Fprintf(tw, "served model\t%s\n", defang(c.ServedModel.String()))
	}
	fmt.Fprintf(tw, "prompt\t%s\n", c.PromptFP)
	fmt.Fprintf(tw, "request hash\t%s\n", c.RequestHash)
	fmt.Fprintf(tw, "seen\t%d time(s), streamed: %s\n", c.HitCount, stream)
	fmt.Fprintf(tw, "latency\t%d ms, first byte after %d ms\n", c.LatencyMs, c.TTFBMs)
	if c.Usage.Unknown {
		fmt.Fprintf(tw, "tokens\tunknown (the response carried no usage)\n")
	} else {
		fmt.Fprintf(tw, "tokens\tinput %d, output %d, cache read %d, cache write %d\n",
			c.Usage.InputTokens, c.Usage.OutputTokens, c.Usage.CacheReadTokens, c.Usage.CacheWriteTokens)
	}
	if t := c.Timings; t != nil {
		fmt.Fprintf(tw, "timings\tprompt %d tokens in %.0f ms (%d from the cache), output %d tokens in %.0f ms, as the server reported\n",
			t.PromptN, t.PromptMs, t.CacheN, t.PredictedN, t.PredictedMs)
	}
	fmt.Fprintf(tw, "cost\t%s\n", cost)
	fmt.Fprintf(tw, "tags\t%s\n", dash(strings.Join(c.Tags, ", ")))
	if notes := featureNotes(c.Canonical.ProviderFeatures); len(notes) > 0 {
		fmt.Fprintf(tw, "notes\t%s\n", strings.Join(notes, "\n\t"))
	}
	fmt.Fprintf(tw, "headers\t%s\n", strings.Join(headerLines(c.Headers), "\n\t"))
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, part := range []struct {
		name string
		raw  json.RawMessage
	}{{"request", c.Request}, {"response", c.Response}} {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, part.raw, "", "  "); err != nil {
			return fmt.Errorf("case %d: %s: %w", c.ID, part.name, err)
		}
		if _, err := fmt.Fprintf(w, "\n--- %s ---\n%s\n", part.name, pretty.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) promptsCmd() *cobra.Command {
	var asJSON bool
	var filters []string
	cmd := &cobra.Command{
		Use:   "prompts",
		Short: "List the system prompts found in a store",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			g, err := a.readGolden(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = g.Close() }()
			var f store.Filter
			if err := applyFilters(&f, filters, time.Now()); err != nil {
				return err
			}
			prompts, err := g.PromptsOf(cmd.Context(), f)
			if err != nil {
				return err
			}
			if asJSON {
				if prompts == nil {
					prompts = []store.Prompt{}
				}
				return printJSON(a.stdout, struct {
					Prompts []store.Prompt `json:"prompts"`
				}{prompts})
			}
			if len(prompts) == 0 {
				fmt.Fprintln(a.stderr, "llmtap: the store has no cases")
				return nil
			}
			tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "FINGERPRINT\tCASES\tMODELS\tPROMPT")
			for _, p := range prompts {
				preview := p.Preview
				if p.Fingerprint == model.NoPrompt {
					preview = "(no system prompt)"
				}
				fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", p.Fingerprint, p.Cases, strings.Join(p.Models, ","), preview)
			}
			return tw.Flush()
		}),
	}
	bind(cmd.Flags(), "store", "store", "golden store to read")
	filterFlag(cmd.Flags(), &filters)
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON instead of text")
	return cmd
}
