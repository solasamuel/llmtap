package route

import (
	"net/url"
	"strings"
	"testing"
)

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func table(t *testing.T, routes ...Route) *Table {
	t.Helper()
	tb, err := New(routes)
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

// TC-230: a path goes to the route with the longest prefix that ends at a
// path-segment boundary, with the prefix removed (AC14.1.1).
func TestLongestPrefixAtASegmentBoundary(t *testing.T) {
	up := mustURL(t, "http://127.0.0.1:1")
	tb := table(t,
		Route{Name: "local", Prefix: "/local", Upstream: up},
		Route{Name: "local2", Prefix: "/local/v2", Upstream: up},
		Route{Name: "anthropic", Prefix: "/anthropic", Upstream: up},
	)
	for _, tc := range []struct{ path, route, rest string }{
		{"/local/v1/chat/completions", "local", "/v1/chat/completions"},
		{"/local/v2/x", "local2", "/x"},
		{"/local/v2", "local2", "/"},
		{"/local/v22/x", "local", "/v22/x"},
		{"/local", "local", "/"},
		{"/anthropic/v1/messages", "anthropic", "/v1/messages"},
		{"/localhost/x", "", ""},
		{"/", "", ""},
		{"/v2/other", "", ""},
		{"", "", ""},
	} {
		r, rest, ok := tb.Match(tc.path)
		if tc.route == "" {
			if ok {
				t.Errorf("%q matched route %q, want none", tc.path, r.Name)
			}
			continue
		}
		if !ok || r.Name != tc.route || rest != tc.rest {
			t.Errorf("%q: route %q rest %q (matched %v), want %q %q", tc.path, r.Name, rest, ok, tc.route, tc.rest)
		}
	}
}

// AC14.1.3: with no routes there is one route, default, prefix /, and
// every path keeps its whole self.
func TestSingleIsTheImplicitDefaultRoute(t *testing.T) {
	tb := Single(mustURL(t, "http://127.0.0.1:1"))
	if !tb.Implicit() {
		t.Error("Single is not marked implicit")
	}
	for _, path := range []string{"/v1/messages", "/", "/anything/at/all"} {
		r, rest, ok := tb.Match(path)
		if !ok || r.Name != DefaultName || rest != path {
			t.Errorf("%q: route %q rest %q ok %v", path, r.Name, rest, ok)
		}
	}
	if r, ok := tb.ByName("default"); !ok || r.Prefix != "/" {
		t.Errorf("ByName(default) = %+v, %v", r, ok)
	}
}

// TC-233 (the table's own rules): each bad table is refused, and the error
// names the field (AC14.1.2).
func TestTableValidation(t *testing.T) {
	up := mustURL(t, "http://127.0.0.1:1")
	ok := Route{Name: "a", Prefix: "/a", Upstream: up}
	for _, tc := range []struct {
		name   string
		routes []Route
		want   string
	}{
		{"duplicate prefix", []Route{ok, {Name: "b", Prefix: "/a", Upstream: up}}, "routes[1].prefix"},
		{"duplicate name", []Route{ok, {Name: "a", Prefix: "/b", Upstream: up}}, "routes[1].name"},
		{"dot-dot", []Route{{Name: "a", Prefix: "/a/../b", Upstream: up}}, "routes[0].prefix"},
		{"query", []Route{{Name: "a", Prefix: "/a?x=1", Upstream: up}}, "routes[0].prefix"},
		{"relative", []Route{{Name: "a", Prefix: "a", Upstream: up}}, "routes[0].prefix"},
		{"trailing slash", []Route{{Name: "a", Prefix: "/a/", Upstream: up}}, "routes[0].prefix"},
		{"empty prefix", []Route{{Name: "a", Upstream: up}}, "routes[0].prefix"},
		{"bad name", []Route{{Name: "Local One", Prefix: "/a", Upstream: up}}, "routes[0].name"},
		{"no name", []Route{{Prefix: "/a", Upstream: up}}, "routes[0].name"},
		{"no upstream", []Route{{Name: "a", Prefix: "/a"}}, "routes[0].upstream"},
		{"upstream not http", []Route{{Name: "a", Prefix: "/a", Upstream: mustURL(t, "ftp://x")}}, "routes[0].upstream"},
		{"no routes", nil, "routes"},
	} {
		_, err := New(tc.routes)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want one starting %q", tc.name, err, tc.want)
		}
	}
}

func TestParseAuth(t *testing.T) {
	for in, want := range map[string]Auth{
		"":                      {},
		"none":                  {Mode: AuthNone},
		"env:ANTHROPIC_API_KEY": {Mode: AuthEnv, Env: "ANTHROPIC_API_KEY"},
	} {
		got, err := ParseAuth(in)
		if err != nil || got != want {
			t.Errorf("ParseAuth(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"env:", "env:has space", "env:1X", "key", "Bearer abc"} {
		if _, err := ParseAuth(bad); err == nil {
			t.Errorf("ParseAuth(%q) was accepted", bad)
		}
	}
}
