package proxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/capture"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/route"
)

// routed runs a proxy with two routes, /local and /anthropic, to two fake
// upstreams. The local route strips credentials.
func routed(t *testing.T, edit ...func(*Options)) (base string, local, hosted *fakellm.Server) {
	t.Helper()
	local, hosted = fakellm.New(t), fakellm.New(t)
	tb, err := route.New([]route.Route{
		{Name: "local", Prefix: "/local", Upstream: mustURL(t, local.URL), StripCredentials: true},
		{Name: "anthropic", Prefix: "/anthropic", Upstream: mustURL(t, hosted.URL)},
	})
	if err != nil {
		t.Fatal(err)
	}
	o := Options{Routes: tb, Log: slog.New(slog.DiscardHandler)}
	for _, e := range edit {
		e(&o)
	}
	srv := httptest.NewServer(New(o))
	t.Cleanup(srv.Close)
	return srv.URL, local, hosted
}

const chatBody = `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

// AC14.1.1: the request reaches its route's upstream with the prefix
// removed, and the exchange records the route and the path as the
// upstream saw it.
func TestRequestGoesToItsRouteWithThePrefixRemoved(t *testing.T) {
	counters := &capture.Counters{}
	captureOn, got := capturing(counters, 1<<20)
	base, local, hosted := routed(t, captureOn)

	if r := do(t, "POST", base+"/local/v1/chat/completions?x=1", chatBody, nil); r.status != 200 {
		t.Fatalf("local: status %d: %s", r.status, r.body)
	}
	ex := next(t, got)
	if ex.Route != "local" || ex.Path != "/v1/chat/completions" {
		t.Errorf("exchange route %q path %q", ex.Route, ex.Path)
	}
	if reqs := local.Requests(); len(reqs) != 1 || reqs[0].Path != "/v1/chat/completions" || reqs[0].RawQuery != "x=1" {
		t.Errorf("local upstream saw %+v", reqs)
	}
	if r := do(t, "POST", base+"/anthropic/v1/messages", chatBody, nil); r.status != 200 {
		t.Fatalf("anthropic: status %d", r.status)
	}
	if ex := next(t, got); ex.Route != "anthropic" || ex.Path != "/v1/messages" {
		t.Errorf("exchange route %q path %q", ex.Route, ex.Path)
	}
	if reqs := hosted.Requests(); len(reqs) != 1 || reqs[0].Path != "/v1/messages" {
		t.Errorf("hosted upstream saw %+v", reqs)
	}
	// An escaped prefix is the same path.
	if r := do(t, "POST", base+"/%6cocal/v1/chat/completions", chatBody, nil); r.status != 200 {
		t.Fatalf("escaped prefix: status %d", r.status)
	}
	if reqs := local.Requests(); len(reqs) != 2 || reqs[1].Path != "/v1/chat/completions" {
		t.Errorf("escaped prefix: local upstream saw %+v", reqs)
	}
}

// TC-231: nothing in a request can select a route or redirect it: not a
// forged Host, not an absolute request URI naming the other upstream, not
// X-Forwarded-Host (AC14.1.1).
func TestRequestCannotSelectOrRedirectARoute(t *testing.T) {
	base, local, hosted := routed(t)
	other := strings.TrimPrefix(hosted.URL, "http://")

	do(t, "POST", base+"/local/v1/chat/completions", chatBody, map[string]string{"X-Forwarded-Host": other, "Forwarded": "host=" + other})

	req, _ := http.NewRequest("POST", base+"/local/v1/chat/completions", strings.NewReader(chatBody))
	req.Host = other
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	// An absolute request URI naming the other upstream, written by hand.
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	fmt.Fprintf(conn, "POST http://%s/local/v1/chat/completions HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		other, other, len(chatBody), chatBody)
	raw, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Body.Close()
	if raw.StatusCode != 200 {
		t.Errorf("absolute URI: status %d", raw.StatusCode)
	}

	if n := len(hosted.Requests()); n != 0 {
		t.Errorf("the other upstream received %d requests, want none", n)
	}
	reqs := local.Requests()
	if len(reqs) != 3 {
		t.Fatalf("the route's upstream received %d requests, want 3", len(reqs))
	}
	want := strings.TrimPrefix(local.URL, "http://")
	for i, r := range reqs {
		if r.Host != want || r.Path != "/v1/chat/completions" {
			t.Errorf("request %d reached the upstream as host %q path %q", i, r.Host, r.Path)
		}
		if r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("Forwarded") != "" {
			t.Errorf("request %d carried forwarding headers upstream", i)
		}
	}
}

// TC-232: a path no route matches gets 404 with an llmtap error body, is
// not forwarded, and is counted (AC14.1.2).
func TestUnmatchedPathIsRefused(t *testing.T) {
	counters := &capture.Counters{}
	captureOn, got := capturing(counters, 1<<20)
	base, local, hosted := routed(t, captureOn)
	for _, path := range []string{"/v2/other", "/localhost/v1/chat/completions", "/"} {
		r := do(t, "POST", base+path, chatBody, map[string]string{"X-Api-Key": "k"})
		if r.status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, r.status)
		}
		var doc struct {
			Type  string `json:"type"`
			Error struct{ Type, Message string }
		}
		if err := json.Unmarshal(r.body, &doc); err != nil || doc.Type != "error" || doc.Error.Type != "llmtap_no_route" || !strings.Contains(doc.Error.Message, "llmtap") {
			t.Errorf("%s: body %s", path, r.body)
		}
	}
	if len(local.Requests())+len(hosted.Requests()) != 0 || local.MaxInFlight()+hosted.MaxInFlight() != 0 {
		t.Error("an upstream saw a request for an unmatched path")
	}
	none(t, got)
	if n := counters.Snapshot().Skipped[capture.SkipNoRoute]; n != 3 {
		t.Errorf("no_route skips = %d, want 3", n)
	}
	if s := counters.Snapshot().String(); !strings.Contains(s, "no_route 3") {
		t.Errorf("summary does not count them:\n%s", s)
	}
}

// TC-236: a route that asks for it forwards no credential header; another
// route forwards them unchanged (AC14.1.5).
func TestCredentialsStrippedOnARouteThatAsksForIt(t *testing.T) {
	base, local, hosted := routed(t)
	creds := map[string]string{"X-Api-Key": "key-1", "Authorization": "Bearer key-2", "Api-Key": "key-3",
		"Cookie": "s=1", "X-Auth-Token": "key-4", "Anthropic-Version": "2023-06-01"}
	do(t, "POST", base+"/local/v1/chat/completions", chatBody, creds)
	do(t, "POST", base+"/anthropic/v1/messages", chatBody, creds)

	got := local.Requests()[0].Header
	for name := range creds {
		if name == "Anthropic-Version" {
			continue
		}
		if v := got.Values(name); len(v) != 0 {
			t.Errorf("stripping route: upstream received %s", name)
		}
	}
	if got.Get("Anthropic-Version") != "2023-06-01" {
		t.Errorf("stripping route: other headers were touched: %v", got)
	}
	kept := hosted.Requests()[0].Header
	for name, v := range creds {
		if kept.Get(name) != v {
			t.Errorf("plain route: %s = %q, want %q", name, kept.Get(name), v)
		}
	}
}

// When an upstream is down, the error names that route's upstream.
func TestBadGatewayNamesTheRoutesUpstream(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	addr := dead.URL
	dead.Close()
	tb, err := route.New([]route.Route{{Name: "gone", Prefix: "/gone", Upstream: mustURL(t, addr)}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Options{Routes: tb, Log: slog.New(slog.DiscardHandler)}))
	defer srv.Close()
	r := do(t, "POST", srv.URL+"/gone/v1/messages", chatBody, nil)
	if r.status != http.StatusBadGateway || !strings.Contains(string(r.body), strings.TrimPrefix(addr, "http://")) {
		t.Errorf("status %d body %s", r.status, r.body)
	}
}
