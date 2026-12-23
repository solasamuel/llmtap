// Package route holds the route table: the fixed, configuration-declared
// list of path prefixes and the upstream each one goes to. The table is
// compiled once at start-up and never changes while llmtap runs, so
// nothing a client sends can choose where its request, or its
// credentials, go.
package route

import (
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

// DefaultName is the name of the one route a configuration without
// routes has.
const DefaultName = model.DefaultRoute

// Where a route's replay credential comes from.
const (
	AuthProvider = ""     // the provider's own resolution
	AuthNone     = "none" // no credential is sent
	AuthEnv      = "env"  // the value of an environment variable
)

// Auth is a route's credential source.
type Auth struct {
	Mode string
	Env  string // the variable, when Mode is AuthEnv
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseAuth reads a route's auth setting: empty, "none" or "env:VAR".
func ParseAuth(s string) (Auth, error) {
	switch {
	case s == "":
		return Auth{}, nil
	case s == AuthNone:
		return Auth{Mode: AuthNone}, nil
	case strings.HasPrefix(s, "env:"):
		name := strings.TrimPrefix(s, "env:")
		if !envName.MatchString(name) {
			return Auth{}, fmt.Errorf("%q does not name an environment variable", s)
		}
		return Auth{Mode: AuthEnv, Env: name}, nil
	}
	return Auth{}, fmt.Errorf("%q must be none or env:VARIABLE", s)
}

func (a Auth) String() string {
	if a.Mode == AuthEnv {
		return "env:" + a.Env
	}
	return a.Mode
}

// Route is one entry of the table.
type Route struct {
	Name     string
	Prefix   string   // a clean absolute path; "/" matches every path
	Upstream *url.URL // http or https, with a host
	Auth     Auth
	// StripCredentials removes credential headers from requests forwarded
	// on this route.
	StripCredentials bool
	// Kind says what server the route leads to: KindGeneric, or
	// KindLlamaServer, which can be asked what it is serving.
	Kind string
	// HashModelFile adds the SHA-256 of the model file to the identity of
	// a llama-server route.
	HashModelFile bool
	// Free prices every token of the route's cases, replies and judge
	// calls at exactly zero.
	Free bool
	// Timeout bounds each attempt of a replay or judge call on the route.
	// 0: the replay timeout.
	Timeout time.Duration
	// Concurrency is how many requests a replay keeps in flight on the
	// route. 0: the replay concurrency.
	Concurrency int
	// Private marks the route's cases as ones that must stay on local
	// hosts: they are never replayed against or judged by a hosted one.
	Private bool
	// Agent labels the route's cases when a request carries no agent
	// header of its own.
	Agent string
}

// The kinds of server a route can lead to.
const (
	KindGeneric     = "generic"
	KindLlamaServer = "llama-server"
)

// LlamaServer reports whether the route leads to a llama-server.
func (r Route) LlamaServer() bool { return r.Kind == KindLlamaServer }

// Table is a compiled route table.
type Table struct {
	routes   []Route // longest prefix first
	declared []Route // in configuration order
	implicit bool
}

// FieldError is a rule of the table that a route breaks. Its message
// starts with the configuration field at fault.
type FieldError struct {
	Field string
	Msg   string
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Msg }

var prefixSegment = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// New compiles a route table and checks it: names and prefixes are
// unique, every prefix is a clean absolute path, every upstream is an
// http or https URL with a host.
func New(routes []Route) (*Table, error) {
	if len(routes) == 0 {
		return nil, &FieldError{"routes", "there are no routes"}
	}
	names, prefixes := map[string]int{}, map[string]int{}
	for i, r := range routes {
		field := func(name string) string { return fmt.Sprintf("routes[%d].%s", i, name) }
		switch {
		case r.Name == "":
			return nil, &FieldError{field("name"), "must not be empty"}
		case !model.ValidRouteName(r.Name):
			return nil, &FieldError{field("name"), fmt.Sprintf("%q must be at most 64 characters of a-z, 0-9 and -", r.Name)}
		}
		if j, dup := names[r.Name]; dup {
			return nil, &FieldError{field("name"), fmt.Sprintf("%q is also the name of routes[%d]", r.Name, j)}
		}
		names[r.Name] = i
		if err := checkPrefix(r.Prefix); err != nil {
			return nil, &FieldError{field("prefix"), err.Error()}
		}
		if j, dup := prefixes[r.Prefix]; dup {
			return nil, &FieldError{field("prefix"), fmt.Sprintf("%q is also the prefix of routes[%d]", r.Prefix, j)}
		}
		prefixes[r.Prefix] = i
		if err := CheckUpstream(r.Upstream); err != nil {
			return nil, &FieldError{field("upstream"), err.Error()}
		}
		switch r.Auth.Mode {
		case AuthProvider, AuthNone:
		case AuthEnv:
			if !envName.MatchString(r.Auth.Env) {
				return nil, &FieldError{field("auth"), "does not name an environment variable"}
			}
		default:
			return nil, &FieldError{field("auth"), "must be none or env:VARIABLE"}
		}
		switch r.Kind {
		case "":
			routes[i].Kind = KindGeneric
		case KindGeneric, KindLlamaServer:
		default:
			return nil, &FieldError{field("kind"), fmt.Sprintf("%q must be %s or %s", r.Kind, KindGeneric, KindLlamaServer)}
		}
		switch {
		case r.Timeout < 0:
			return nil, &FieldError{field("timeout"), "must be 0 or more"}
		case r.Concurrency < 0:
			return nil, &FieldError{field("concurrency"), "must be 0 or more"}
		}
		if r.HashModelFile && r.Kind != KindLlamaServer {
			return nil, &FieldError{field("identity.gguf_sha256"), "needs kind: " + KindLlamaServer}
		}
	}
	t := &Table{declared: append([]Route(nil), routes...), routes: append([]Route(nil), routes...)}
	sort.SliceStable(t.routes, func(i, j int) bool { return len(t.routes[i].Prefix) > len(t.routes[j].Prefix) })
	return t, nil
}

// Single is the table of a configuration without routes: one route,
// named default, with prefix /, to upstream.
func Single(upstream *url.URL) *Table {
	r := Route{Name: DefaultName, Prefix: "/", Upstream: upstream, Kind: KindGeneric}
	return &Table{routes: []Route{r}, declared: []Route{r}, implicit: true}
}

// CheckUpstream reports why u cannot be a route's upstream, or nil.
func CheckUpstream(u *url.URL) error {
	switch {
	case u == nil:
		return fmt.Errorf("must not be empty")
	case u.Scheme != "http" && u.Scheme != "https":
		return fmt.Errorf("%q must be an http or https URL", u.Redacted())
	case u.Host == "":
		return fmt.Errorf("%q has no host", u.Redacted())
	}
	return nil
}

func checkPrefix(p string) error {
	switch {
	case p == "":
		return fmt.Errorf("must not be empty")
	case !strings.HasPrefix(p, "/"):
		return fmt.Errorf("%q must be an absolute path, starting with /", p)
	case p == "/":
		return nil
	case strings.ContainsAny(p, "?#"):
		return fmt.Errorf("%q must be a path, without a query or a fragment", p)
	case path.Clean(p) != p:
		return fmt.Errorf("%q must be a clean path, with no trailing slash, empty segment, '.' or '..'", p)
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if !prefixSegment.MatchString(seg) {
			return fmt.Errorf("%q: segment %q must be letters, digits, '.', '_', '~' or '-'", p, seg)
		}
	}
	return nil
}

// Implicit reports whether the table is the single default route of a
// configuration without routes.
func (t *Table) Implicit() bool { return t.implicit }

// Routes lists the routes in the order they were declared.
func (t *Table) Routes() []Route { return append([]Route(nil), t.declared...) }

// Names lists the route names in the order they were declared.
func (t *Table) Names() []string {
	out := make([]string, len(t.declared))
	for i, r := range t.declared {
		out[i] = r.Name
	}
	return out
}

// ByName returns the route with that name.
func (t *Table) ByName(name string) (Route, bool) {
	for _, r := range t.declared {
		if r.Name == name {
			return r, true
		}
	}
	return Route{}, false
}

// Match finds the route for a request path: the one with the longest
// prefix that ends at a path-segment boundary. rest is the path with the
// prefix removed, which is what the upstream is sent. Only the path
// decides; a path no route matches is not forwarded anywhere.
func (t *Table) Match(p string) (r Route, rest string, ok bool) {
	for _, r := range t.routes {
		switch {
		case r.Prefix == "/":
			if strings.HasPrefix(p, "/") {
				return r, p, true
			}
		case p == r.Prefix:
			return r, "/", true
		case strings.HasPrefix(p, r.Prefix) && p[len(r.Prefix)] == '/':
			return r, p[len(r.Prefix):], true
		}
	}
	return Route{}, "", false
}
