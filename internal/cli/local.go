package cli

import (
	"context"
	"sync"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/pricing"
	"github.com/solasamuel/llmtap/internal/probe"
	"github.com/solasamuel/llmtap/internal/replay"
	"github.com/solasamuel/llmtap/internal/route"
	"github.com/solasamuel/llmtap/internal/store"
)

// replayRoute is the configured route a case is replayed through: the
// one --route names, or else the one it was captured on. ok is false
// when replay does not go through the route table at all, or the case's
// route is no longer in it.
func (a *app) replayRoute(c model.Case) (route.Route, bool) {
	table := a.cfg.RouteTable()
	if table == nil || table.Implicit() || a.cfg.Replay.Upstream != "" {
		return route.Route{}, false
	}
	if a.routeFlag != "" {
		return table.ByName(a.routeFlag)
	}
	return table.ByName(c.RouteName())
}

// freeReplay reports whether a case's replay goes through a free route.
func (a *app) freeReplay(c model.Case) bool {
	r, ok := a.replayRoute(c)
	return ok && r.Free
}

// routed prices by route as well as by model: a free route costs nothing.
func (a *app) routed() pricing.Routed {
	table := a.cfg.RouteTable()
	return pricing.Routed{Table: a.prices(), Free: func(name string) bool {
		if table == nil || table.Implicit() {
			return false
		}
		r, ok := table.ByName(name)
		return ok && r.Free
	}}
}

// routeProbe is what was learnt by asking a llama-server route about
// itself, at most once for each route in one invocation.
type routeProbe struct {
	watcher *probe.Watcher
	mu      sync.Mutex
	slots   int // total_slots at the last reading; 0: not known
	context int // the context size at the last reading; 0: not known
}

func (p *routeProbe) contextSize() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.context
}

func (p *routeProbe) totalSlots() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.slots
}

// probeOf returns the route's probe, reading the identity the first time.
func (a *app) probeOf(ctx context.Context, r route.Route) *routeProbe {
	a.probeMu.Lock()
	defer a.probeMu.Unlock()
	if p, ok := a.probes[r.Name]; ok {
		return p
	}
	p := &routeProbe{}
	reader := a.identityReader(r)
	p.watcher = probe.NewWatcher(func(ctx context.Context) (model.ServedModel, error) {
		reading, err := reader.Read(ctx, r.Upstream)
		if err != nil {
			a.log.Warn("the served model could not be read", "route", r.Name, "reason", err.Error())
			return model.ServedModel{}, err
		}
		p.mu.Lock()
		p.slots, p.context = reading.TotalSlots, reading.Context
		p.mu.Unlock()
		return reading.Identity, nil
	})
	p.watcher.Start(ctx)
	if a.probes == nil {
		a.probes = map[string]*routeProbe{}
	}
	a.probes[r.Name] = p
	return p
}

// routeLimit is replay.Options.Limit: the cases of a route share its
// concurrency, which is the route's own setting, or else the replay
// concurrency, and never more than the slots a llama-server says it has.
func (a *app) routeLimit(ctx context.Context, cases []model.Case) func(model.Case) (string, int) {
	limits := map[string]int{}
	for _, c := range cases {
		r, ok := a.replayRoute(c)
		if !ok {
			continue
		}
		if _, done := limits[r.Name]; done {
			continue
		}
		n := r.Concurrency
		if n == 0 {
			n = a.cfg.Replay.Concurrency
		}
		if r.LlamaServer() {
			if slots := a.probeOf(ctx, r).totalSlots(); slots > 0 {
				n = min(n, slots)
			}
		}
		limits[r.Name] = n
	}
	if len(limits) == 0 {
		return nil
	}
	return func(c model.Case) (string, int) {
		r, ok := a.replayRoute(c)
		if !ok {
			return "", 0
		}
		return r.Name, limits[r.Name]
	}
}

// dispatchOrder is the order a run's cases are sent in: what the
// configuration says, or else prefix order when any of them goes to a
// llama-server, whose prompt cache it keeps warm.
func (a *app) dispatchOrder(cases []model.Case) string {
	if a.cfg.Replay.Order != "" {
		return a.cfg.Replay.Order
	}
	for _, c := range cases {
		if r, ok := a.replayRoute(c); ok && r.LlamaServer() {
			return replay.OrderPrefix
		}
	}
	return replay.OrderDefault
}

// estimateDuration sizes a replay in time from the timings the store
// holds. The rates of a case are those of the served model it will be
// replayed on: the one --expect-served names, or else the one it was
// captured under. shown is false when there is nothing to go on at all,
// as for a store of hosted cases, and nothing should be said.
func estimateDuration(cases []model.Case, stored []store.ServedTimings, expect string) (d replay.Duration, shown bool) {
	type measured struct {
		identity model.ServedModel
		rates    replay.Rates
	}
	var known []measured
	for _, st := range stored {
		if rates, ok := replay.MedianRates(st.Timings); ok {
			known = append(known, measured{st.Identity, rates})
		}
	}
	for _, c := range cases {
		shown = shown || c.ServedModel != nil || c.Timings != nil
	}
	d = replay.EstimateDuration(cases, func(c model.Case) (replay.Rates, bool) {
		for _, m := range known {
			if expect != "" && m.identity.Matches(expect) {
				return m.rates, true
			}
			if expect == "" && c.ServedModel != nil && m.identity.Equal(*c.ServedModel) {
				return m.rates, true
			}
		}
		return replay.Rates{}, false
	})
	return d, shown || len(known) > 0
}
