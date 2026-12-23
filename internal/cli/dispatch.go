package cli

import (
	"strings"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/provider"
	"github.com/solasamuel/llmtap/internal/route"
)

// dispatch says where the cases of a replay are sent.
type dispatch struct {
	// target gives a case's upstream and credential. It is nil when every
	// case goes to its provider's own API, or to --replay-upstream.
	target func(model.Case) *provider.Target
	// own are the cases sent with the provider's own credential, which
	// therefore has to be found before anything is sent.
	own []model.Case
}

// dispatch works out where each case goes, and refuses, before anything
// is sent, when that cannot be done:
//
//   - --replay-upstream sends every case there, as it always has;
//   - --route NAME sends every case to that route;
//   - with a route table, each case goes back to the route it came
//     through, and a case whose route is no longer configured needs --route;
//   - without one, each case goes to its provider's own API.
//
// A route's credential comes from its auth setting: none, an environment
// variable, or the provider's own resolution.
func (a *app) dispatch(cases []model.Case) (dispatch, error) {
	table := a.cfg.RouteTable()
	declared := table != nil && !table.Implicit()
	switch {
	case a.routeFlag != "" && a.cfg.Replay.Upstream != "":
		return dispatch{}, exit.Usagef("--route cannot be combined with --replay-upstream: both say where every case goes")
	case a.routeFlag != "" && !declared:
		return dispatch{}, exit.Usagef("--route: there is no route named %q: the configuration declares no routes", a.routeFlag)
	case a.cfg.Replay.Upstream != "" || !declared:
		return dispatch{own: cases}, nil
	}

	targets := map[string]*provider.Target{}
	resolve := func(r route.Route) (*provider.Target, error) {
		if t, ok := targets[r.Name]; ok {
			return t, nil
		}
		t := &provider.Target{BaseURL: r.Upstream, Timeout: r.Timeout}
		switch r.Auth.Mode {
		case route.AuthNone:
			t.NoAuth = true
		case route.AuthEnv:
			if t.Key, _ = a.env(r.Auth.Env); t.Key == "" {
				return nil, exit.Usagef("%s is not set: route %q takes its credential from it (auth: %s)", r.Auth.Env, r.Name, r.Auth)
			}
		}
		targets[r.Name] = t
		return t, nil
	}

	var forced *route.Route
	if a.routeFlag != "" {
		r, ok := table.ByName(a.routeFlag)
		if !ok {
			return dispatch{}, exit.Usagef("--route: there is no route named %q; the configured routes are %s", a.routeFlag, strings.Join(table.Names(), ", "))
		}
		forced = &r
	}
	d := dispatch{}
	byCase := map[int64]*provider.Target{}
	gone := map[string]int{}
	for _, c := range cases {
		r, ok := table.ByName(c.RouteName())
		if forced != nil {
			r, ok = *forced, true
		}
		if !ok {
			gone[c.RouteName()]++
			continue
		}
		t, err := resolve(r)
		if err != nil {
			return dispatch{}, err
		}
		byCase[c.ID] = t
		if !t.NoAuth && t.Key == "" {
			d.own = append(d.own, c)
		}
	}
	if len(gone) > 0 {
		return dispatch{}, exit.Usagef("%s came through a route that is no longer configured: %s. Pass --route NAME to send %s through one of %s",
			verbPlural(sum(gone), "selected case", "selected cases"), countedNames(gone), itOrThem(sum(gone)), strings.Join(table.Names(), ", "))
	}
	d.target = func(c model.Case) *provider.Target { return byCase[c.ID] }
	return d, nil
}
