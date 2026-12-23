package cli

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"

	"github.com/solasamuel/llmtap/internal/egress"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/judge"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/provider"
)

// egressLookup and egressDial stand in for the resolver and the network
// in tests. Nil: the system's.
var (
	egressLookup func(ctx context.Context, host string) ([]netip.Addr, error)
	egressDial   func(ctx context.Context, network, address string) (net.Conn, error)
)

// dialer is the dialler every outbound transport of llmtap goes through:
// in local-only mode it refuses an address that is not local. With
// report set, each refusal is logged, with the route and the host and
// nothing else; the proxy reports its own, since it knows the route.
func (a *app) dialer(report bool) *egress.Dialer {
	d := &egress.Dialer{Policy: a.cfg.EgressPolicy(), Lookup: egressLookup, Dial: egressDial}
	if report {
		d.OnRefuse = func(host string, _ netip.Addr) {
			a.log.Warn("egress refused", "route", a.routeOfHost(host), "host", host)
		}
	}
	return d
}

// routeOfHost names the configured route that leads to a host, or "".
func (a *app) routeOfHost(host string) string {
	table := a.cfg.RouteTable()
	if table == nil {
		return ""
	}
	for _, r := range table.Routes() {
		if r.Upstream != nil && r.Upstream.Hostname() == host {
			return r.Name
		}
	}
	return ""
}

// guardedTransport is a transport for the identity probe: the default
// one, behind the dialler in local-only mode.
func (a *app) guardedTransport() http.RoundTripper {
	if !a.cfg.EgressPolicy().LocalOnly {
		return nil
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	a.dialer(true).Guard(t)
	return t
}

// destination is somewhere llmtap would send requests.
type destination struct {
	what string   // how the user knows it: a route, --replay-upstream, a provider's API
	url  *url.URL // nil for a provider's own API
	host string
	// hosted is set for a provider's own API, which is hosted whatever
	// its name resolves to.
	hosted bool
}

func providerAPI(name string) destination {
	u := provider.DefaultBaseURL(name)
	d := destination{what: "the " + name + " API", hosted: true}
	if u != nil {
		d.url, d.host = u, u.Hostname()
		d.what += " (" + d.host + ")"
	}
	return d
}

// caseDestination is where a case would be replayed: the replay
// upstream, the route it goes through, or its provider's own API.
func (a *app) caseDestination(c model.Case) destination {
	if up := a.cfg.Replay.Upstream; up != "" {
		if u, err := url.Parse(up); err == nil {
			return destination{what: "the replay upstream " + u.Host, url: u, host: u.Hostname()}
		}
	}
	if r, ok := a.replayRoute(c); ok {
		return destination{what: fmt.Sprintf("route %q (%s)", r.Name, r.Upstream.Host), url: r.Upstream, host: r.Upstream.Hostname()}
	}
	return providerAPI(c.Provider)
}

// judgeDestination is where a judge's calls go.
func (a *app) judgeDestination(jm judge.Model) destination {
	if r, err := a.judgeRoute(jm); err == nil && r != nil {
		return destination{what: fmt.Sprintf("route %q (%s)", r.Name, r.Upstream.Host), url: r.Upstream, host: r.Upstream.Hostname()}
	}
	if up := a.cfg.Replay.Upstream; up != "" {
		if u, err := url.Parse(up); err == nil {
			return destination{what: "the replay upstream " + u.Host, url: u, host: u.Hostname()}
		}
	}
	return providerAPI(jm.Provider)
}

// locality classifies destinations, asking the resolver about each host
// once.
type locality struct {
	d    *egress.Dialer
	seen map[string]string // host to why it is not local; "" when it is
}

func (a *app) locality() *locality {
	return &locality{d: a.dialer(false), seen: map[string]string{}}
}

// hosted says why a destination is not local, or "" when it is.
func (l *locality) hosted(ctx context.Context, d destination) string {
	if d.hosted {
		return "it is a hosted API"
	}
	why, known := l.seen[d.host]
	if !known {
		_, why = l.d.HostLocal(ctx, d.host)
		l.seen[d.host] = why
	}
	return why
}

// checkRoutesLocal refuses, in local-only mode, a configuration whose
// routes do not all lead to local hosts. It is the start-up check of
// record.
func (a *app) checkRoutesLocal(ctx context.Context) error {
	if !a.cfg.EgressPolicy().LocalOnly {
		return nil
	}
	table := a.cfg.RouteTable()
	if table == nil {
		return nil
	}
	loc := a.locality()
	for _, r := range table.Routes() {
		what := fmt.Sprintf("route %q", r.Name)
		if table.Implicit() {
			what = "the upstream"
		}
		if why := loc.hosted(ctx, destination{host: r.Upstream.Hostname()}); why != "" {
			return exit.Usagef("egress is local-only, and %s leads to %s, which is not local: %s. Point it at a local address, list its range under egress_allow, or set egress: any", what, r.Upstream.Host, why)
		}
	}
	return nil
}

// checkEgress refuses, before anything is sent, a replay or a judging
// that would send something where it may not go:
//
//   - in local-only mode, any destination that is not local, the default
//     Claude judge included;
//   - in every mode, a private case (captured through a private route)
//     going to, or being judged by, a host that is not local.
//
// cases are the cases to replay, judged the cases a judge will be shown
// (which include them), and jm the judge, or nil.
func (a *app) checkEgress(ctx context.Context, cases, judged []model.Case, jm *judge.Model) error {
	loc := a.locality()
	localOnly := a.cfg.EgressPolicy().LocalOnly

	// Where the cases go, and how many of them are private.
	type sent struct {
		dest             destination
		why              string
		cases, privately int
	}
	byWhat := map[string]*sent{}
	var order []string
	for _, c := range cases {
		dest := a.caseDestination(c)
		s, ok := byWhat[dest.what]
		if !ok {
			s = &sent{dest: dest, why: loc.hosted(ctx, dest)}
			byWhat[dest.what] = s
			order = append(order, dest.what)
		}
		s.cases++
		if c.Private() {
			s.privately++
		}
	}
	sort.Strings(order)
	for _, what := range order {
		s := byWhat[what]
		switch {
		case s.why == "":
		case s.privately > 0:
			return exit.Usagef("%s private (captured through a private route, egress=local) and would be sent to %s, which is not local: %s. Private cases are only replayed against local hosts, whatever --route says. Nothing was sent",
				verbPlural(s.privately, "selected case is", "selected cases are"), what, s.why)
		case localOnly:
			return exit.Usagef("egress is local-only, and %s would be sent to %s, which is not local: %s. Nothing was sent",
				plural(s.cases, "selected case"), what, s.why)
		}
	}
	if jm == nil {
		return nil
	}
	dest := a.judgeDestination(*jm)
	why := loc.hosted(ctx, dest)
	if why == "" {
		return nil
	}
	private := 0
	for _, c := range judged {
		if c.Private() {
			private++
		}
	}
	name := "the judge (" + jm.String() + ")"
	if a.cfg.Judge.Model == "" {
		name = "the default judge (" + jm.String() + ")"
	}
	hint := "Name a judge on a local route with --judge-model route:NAME"
	switch {
	case private > 0:
		return exit.Usagef("%s private (captured through a private route, egress=local) and would be judged by %s at %s, which is not local: %s. %s. Nothing was sent",
			verbPlural(private, "selected case is", "selected cases are"), name, strings.TrimPrefix(dest.what, "the "), why, hint)
	case localOnly:
		return exit.Usagef("egress is local-only, and %s is at %s, which is not local: %s. %s. Nothing was sent", name, dest.host, why, hint)
	}
	return nil
}
