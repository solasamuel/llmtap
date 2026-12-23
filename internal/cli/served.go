package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/capture"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/probe"
	"github.com/solasamuel/llmtap/internal/route"
	"github.com/solasamuel/llmtap/internal/store"
)

// identityReader is how the identity of a llama-server route is read:
// with the route's own credential, if it has one, and hashing the model
// file only where the route asks for that.
func (a *app) identityReader(r route.Route) *probe.Reader {
	reader := &probe.Reader{Log: a.log, HashFile: r.HashModelFile, StateDir: a.cfg.StateDir, Transport: a.guardedTransport()}
	if r.Auth.Mode == route.AuthEnv {
		reader.Key, _ = a.env(r.Auth.Env)
	}
	return reader
}

// watcher follows what a llama-server route is serving.
func (a *app) watcher(r route.Route) *probe.Watcher {
	reader := a.identityReader(r)
	return probe.NewWatcher(func(ctx context.Context) (model.ServedModel, error) {
		reading, err := reader.Read(ctx, r.Upstream)
		if err != nil {
			a.log.Warn("the served model could not be read; cases are stored without it until it can", "route", r.Name, "reason", err.Error())
		}
		return reading.Identity, err
	})
}

// identify gives the capture path the identity behind each llama-server
// route, or nil when the table has none. The identities are read once
// now, in the background, and again by the capture worker when a reply
// shows another model or build: never while a client waits.
func (a *app) identify(routes *route.Table) capture.Identify {
	watchers := map[string]*probe.Watcher{}
	for _, r := range routes.Routes() {
		if r.LlamaServer() {
			w := a.watcher(r)
			watchers[r.Name] = w
			go w.Start(context.Background()) // bounded by the reader's own timeout
		}
	}
	if len(watchers) == 0 {
		return nil
	}
	return func(ctx context.Context, name, replyModel, build string) *model.ServedModel {
		w, ok := watchers[name]
		if !ok {
			return nil
		}
		return w.Seen(ctx, replyModel, build)
	}
}

// replyIdentity is what a reply says about the model and build behind it.
func replyIdentity(response []byte) (replyModel, build string) {
	var reply struct {
		Model string `json:"model"`
		Build string `json:"system_fingerprint"`
	}
	_ = json.Unmarshal(response, &reply)
	return reply.Model, reply.Build
}

// servedTarget is the llama-server route a replay of the cases goes to,
// when there is exactly one. others names any further routes the cases
// go to, llama-server or not.
func (a *app) servedTarget(cases []model.Case) (target *route.Route, others []string) {
	table := a.cfg.RouteTable()
	if table == nil || table.Implicit() || a.cfg.Replay.Upstream != "" {
		return nil, nil
	}
	seen := map[string]route.Route{}
	if r, ok := table.ByName(a.routeFlag); a.routeFlag != "" && ok {
		seen[r.Name] = r
	} else {
		for _, c := range cases {
			if r, ok := table.ByName(c.RouteName()); ok {
				seen[r.Name] = r
			}
		}
	}
	for name, r := range seen {
		if r.LlamaServer() && target == nil {
			target = &r
			continue
		}
		others = append(others, name)
	}
	if target != nil && len(others) > 0 {
		for _, name := range others {
			if seen[name].LlamaServer() {
				// Two llama-server routes: a run records one identity, so
				// it records none.
				others = append(others, target.Name)
				sort.Strings(others)
				return nil, others
			}
		}
	}
	sort.Strings(others)
	return target, others
}

// served is the model a run replays against.
type served struct {
	route    route.Route
	watcher  *probe.Watcher
	identity model.ServedModel
}

// readTarget reads what the replay target of the cases is serving, before
// anything is sent. It returns nil when the target is not one llama-server
// route, or when it cannot be read and nothing depends on it.
//
// With expect set (--expect-served), the target must be one llama-server
// route serving what expect names, and that must not be what every
// selected case was captured under: then nothing would be under test.
func (a *app) readTarget(ctx context.Context, cases []model.Case, expect string) (*served, error) {
	target, others := a.servedTarget(cases)
	if target == nil || (expect != "" && len(others) > 0) {
		if expect == "" {
			return nil, nil
		}
		if len(others) > 0 {
			return nil, exit.Usagef("--expect-served checks what one llama-server route is serving, and the selected cases go to several routes (%s). Narrow the selection, or pass --route", strings.Join(others, ", "))
		}
		return nil, exit.Usagef("--expect-served needs the cases to be replayed through a route of kind: llama-server, which can say what it is serving; none of the selected cases is")
	}
	s := &served{route: *target, watcher: a.probeOf(ctx, *target).watcher}
	current := s.watcher.Current()
	if current == nil {
		if expect == "" {
			return nil, nil // already logged; the run records no identity
		}
		return nil, exit.Runtimef("--expect-served: what route %q is serving could not be read, so it cannot be checked; nothing was sent", target.Name)
	}
	s.identity = *current
	if expect == "" {
		return s, nil
	}
	if !current.Matches(expect) {
		hint := ""
		if model.IsSHA256(expect) && current.GGUFSHA256 == "" {
			hint = ". The model file is not hashed on this route: set identity.gguf_sha256: true on it to expect a model by its SHA-256"
		}
		return nil, exit.Usagef("--expect-served: route %q is serving %s, not %s; nothing was sent%s", target.Name, defang(current.String()), defang(expect), hint)
	}
	same := len(cases) > 0
	for _, c := range cases {
		same = same && c.ServedModel != nil && c.ServedModel.Equal(*current)
	}
	if same {
		return nil, exit.Usagef("--expect-served: nothing would change: the selected cases were captured under %s, which is what route %q is serving now; nothing was sent", defang(current.String()), target.Name)
	}
	return s, nil
}

// changed is replay.Options.Changed for a run with a known target: it
// reads the identity again when a reply shows another model or build,
// and records what it found if that is no longer the run's target.
func (s *served) changed(ctx context.Context, runs *store.Runs, runID string) func(context.Context, model.Case, []byte) bool {
	return func(_ context.Context, _ model.Case, response []byte) bool {
		replyModel, build := replyIdentity(response)
		now := s.watcher.Seen(ctx, replyModel, build)
		if now != nil && now.Equal(s.identity) {
			return false
		}
		_ = runs.ServedChanged(context.WithoutCancel(ctx), runID, now)
		return true
	}
}

// defang makes text from another program safe to print: control
// characters are dropped and it is cut to a sensible length.
func defang(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// servedReport is `llmtap served --json`.
type servedReport struct {
	Routes []servedRoute       `json:"routes"`
	Stored []store.ServedCount `json:"stored"`
}

type servedRoute struct {
	Route    string             `json:"route"`
	Identity *model.ServedModel `json:"identity"`        // null when it could not be read
	Error    string             `json:"error,omitempty"` // why not
}

func (a *app) servedCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "served",
		Short: "Show which model each llama-server route is serving, and which models the cases were captured under",
		Long: `Served asks each route of kind llama-server what it is serving now, and
lists each served model the golden store holds with the number of cases
captured under it. Routes of another kind are sent nothing.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			rep := servedReport{Routes: []servedRoute{}, Stored: []store.ServedCount{}}
			if table := a.cfg.RouteTable(); table != nil {
				for _, r := range table.Routes() {
					if !r.LlamaServer() {
						continue
					}
					entry := servedRoute{Route: r.Name}
					reading, err := a.identityReader(r).Read(ctx, r.Upstream)
					if err != nil {
						entry.Error = defang(err.Error())
					} else {
						entry.Identity = &reading.Identity
					}
					rep.Routes = append(rep.Routes, entry)
				}
				sort.Slice(rep.Routes, func(i, j int) bool { return rep.Routes[i].Route < rep.Routes[j].Route })
			}
			if a.cfg.Store != "" {
				if _, err := os.Stat(a.cfg.Store); !errors.Is(err, os.ErrNotExist) {
					golden, err := a.readGolden(ctx)
					if err != nil {
						return err
					}
					rep.Stored, err = golden.ServedModels(ctx)
					if cerr := golden.Close(); err == nil {
						err = cerr
					}
					if err != nil {
						return err
					}
				}
			}
			if asJSON {
				return printJSON(a.stdout, rep)
			}
			fmt.Fprintln(a.stdout, "Serving now:")
			if len(rep.Routes) == 0 {
				fmt.Fprintln(a.stdout, "  no route is of kind llama-server")
			}
			for _, r := range rep.Routes {
				if r.Identity == nil {
					fmt.Fprintf(a.stdout, "  %-12s could not be read: %s\n", r.Route, r.Error)
					continue
				}
				fmt.Fprintf(a.stdout, "  %-12s %s\n", r.Route, defang(r.Identity.String()))
				fmt.Fprintf(a.stdout, "  %-12s chat template %s\n", "", short(r.Identity.ChatTemplateSHA256))
			}
			if a.cfg.Store != "" {
				fmt.Fprintf(a.stdout, "\nCaptured under (%s):\n", a.cfg.Store)
				if len(rep.Stored) == 0 {
					fmt.Fprintln(a.stdout, "  no case records a served model")
				}
				for _, s := range rep.Stored {
					fmt.Fprintf(a.stdout, "  %-8s %s, chat template %s\n", plural(s.Cases, "case"), defang(s.Identity.String()), short(s.Identity.ChatTemplateSHA256))
				}
			}
			return nil
		}),
	}
	bind(cmd.Flags(), "store", "store", "golden store to list captured identities from")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// short is the start of a hash, enough to tell two apart.
func short(hash string) string { return hash[:min(12, len(hash))] }
