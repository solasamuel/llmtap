package proxy

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/fakellm"
)

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// start runs a proxy in front of upstream and returns its base URL.
func start(t *testing.T, upstream string, edit ...func(*Options)) string {
	t.Helper()
	o := Options{Upstream: mustURL(t, upstream), Log: slog.New(slog.DiscardHandler)}
	for _, e := range edit {
		e(&o)
	}
	srv := httptest.NewServer(New(o))
	t.Cleanup(srv.Close)
	return srv.URL
}

type reply struct {
	status int
	header http.Header
	body   []byte
}

func do(t *testing.T, method, url, body string, hdr map[string]string) reply {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return reply{resp.StatusCode, resp.Header, b}
}

// TC-013: status, headers and body bytes are the upstream's (AC2.1.1).
func TestPassThroughIsByteIdentical(t *testing.T) {
	up := fakellm.New(t)
	up.On("POST", "/v1/bad", fakellm.Response{Status: 400, Header: http.Header{"Request-Id": {"req_1"}}, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error"}}`)})
	up.On("POST", "/v1/boom", fakellm.Response{Status: 500, Header: http.Header{"X-Should-Retry": {"true"}}, Body: []byte("upstream exploded\x00\xff")})
	up.On("POST", "/v1/gz", fakellm.Response{Body: []byte(strings.Repeat(`{"a":1}`, 200)), Gzip: true})
	proxy := start(t, up.URL)

	tests := []struct {
		name, method, path, body string
		hdr                      map[string]string
	}{
		{"GET with query", "GET", "/v1/models?limit=5&after=x%20y", "", nil},
		{"POST messages", "POST", "/v1/messages", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, nil},
		{"POST stream", "POST", "/v1/messages", `{"stream":true}`, nil},
		{"400", "POST", "/v1/bad", `{}`, nil},
		{"500 with binary body", "POST", "/v1/boom", `{}`, nil},
		{"404", "GET", "/nope", "", nil},
		{"gzip stays gzip when the client asked for it", "POST", "/v1/gz", `{}`, map[string]string{"Accept-Encoding": "gzip"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			direct := do(t, tt.method, up.URL+tt.path, tt.body, tt.hdr)
			via := do(t, tt.method, proxy+tt.path, tt.body, tt.hdr)
			if via.status != direct.status {
				t.Errorf("status %d, upstream sent %d", via.status, direct.status)
			}
			if !bytes.Equal(via.body, direct.body) {
				t.Errorf("body differs:\n via    %q\n direct %q", via.body, direct.body)
			}
			direct.header.Del("Date")
			via.header.Del("Date")
			if fmt.Sprint(via.header) != fmt.Sprint(direct.header) {
				t.Errorf("headers differ:\n via    %v\n direct %v", via.header, direct.header)
			}
		})
	}
	// The upstream saw the same path and query both times.
	reqs := up.Requests()
	if reqs[0].Path != reqs[1].Path || reqs[0].RawQuery != reqs[1].RawQuery || reqs[1].RawQuery != "limit=5&after=x%20y" {
		t.Errorf("path/query changed in transit: %+v vs %+v", reqs[0], reqs[1])
	}
}

// TC-014: credentials and provider headers reach the upstream untouched
// (AC2.1.2), and the proxy adds nothing that reveals itself.
func TestRequestHeadersReachUpstreamUnchanged(t *testing.T) {
	up := fakellm.New(t)
	proxy := start(t, up.URL)
	do(t, "POST", proxy+"/v1/messages", `{"x":1}`, map[string]string{
		"x-api-key": "sk-ant-secret", "Authorization": "Bearer tok", "anthropic-version": "2023-06-01",
		"X-Forwarded-For": "9.9.9.9", "Forwarded": "for=9.9.9.9",
	})
	got := up.Requests()[0]
	if got.Header.Get("x-api-key") != "sk-ant-secret" || got.Header.Get("Authorization") != "Bearer tok" || got.Header.Get("anthropic-version") != "2023-06-01" {
		t.Errorf("headers at upstream: %v", got.Header)
	}
	if string(got.Body) != `{"x":1}` {
		t.Errorf("body at upstream: %q", got.Body)
	}
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded", "Via"} {
		if v := got.Header.Get(h); v != "" {
			t.Errorf("upstream received %s: %s", h, v)
		}
	}
	if got.Host != strings.TrimPrefix(up.URL, "http://") {
		t.Errorf("Host at upstream = %q, want the upstream's own host", got.Host)
	}
}

func TestUpstreamBasePathIsPrepended(t *testing.T) {
	up := fakellm.New(t)
	up.On("POST", "/gateway/anthropic/v1/messages", fakellm.Response{Body: []byte("ok")})
	proxy := start(t, up.URL+"/gateway/anthropic")
	if r := do(t, "POST", proxy+"/v1/messages", `{}`, nil); string(r.body) != "ok" {
		t.Fatalf("status %d body %q", r.status, r.body)
	}
}

// TC-016: nothing in a request can point the proxy at another host (AC2.1.4).
func TestUpstreamCannotBeRedirected(t *testing.T) {
	up := fakellm.New(t)
	evil := fakellm.New(t)
	evilHost := strings.TrimPrefix(evil.URL, "http://")
	proxy := start(t, up.URL)
	proxyHost := strings.TrimPrefix(proxy, "http://")

	raw := func(request string) string {
		t.Helper()
		conn, err := net.Dial("tcp", proxyHost)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.ReadAll(resp.Body)
		return resp.Status
	}
	body := "{}"
	tail := "Content-Type: application/json\r\nContent-Length: 2\r\nConnection: close\r\n\r\n" + body
	raw("POST http://" + evilHost + "/v1/messages HTTP/1.1\r\nHost: " + evilHost + "\r\n" + tail)                 // absolute-URI request line
	raw("POST /v1/messages HTTP/1.1\r\nHost: " + evilHost + "\r\n" + tail)                                        // spoofed Host
	raw("POST /v1/messages HTTP/1.1\r\nHost: " + proxyHost + "\r\nX-Forwarded-Host: " + evilHost + "\r\n" + tail) // forwarding header

	if n := len(evil.Requests()); n != 0 {
		t.Fatalf("the other server received %d requests", n)
	}
	if n := len(up.Requests()); n != 3 {
		t.Fatalf("upstream received %d of 3 requests", n)
	}
}

// TC-017: an unreachable upstream yields a 502 that names llmtap, and the
// proxy keeps serving (AC2.1.5).
func TestUpstreamDownReturns502ThenRecovers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing is listening on addr now
	proxy := start(t, "http://"+addr)

	down := do(t, "POST", proxy+"/v1/messages", `{}`, map[string]string{"x-api-key": "sk-ant-secret"})
	if down.status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", down.status)
	}
	if !strings.Contains(string(down.body), "llmtap_upstream_unreachable") || down.header.Get("Content-Type") != "application/json" {
		t.Errorf("502 body should identify llmtap: %q (%s)", down.body, down.header.Get("Content-Type"))
	}
	if strings.Contains(string(down.body), "secret") {
		t.Errorf("502 body leaks a credential: %q", down.body)
	}

	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("could not re-listen on %s: %v", addr, err)
	}
	back := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "back") }))
	back.Listener = ln2
	back.Start()
	defer back.Close()
	if up := do(t, "POST", proxy+"/v1/messages", `{}`, nil); up.status != 200 || string(up.body) != "back" {
		t.Fatalf("after recovery: status %d body %q", up.status, up.body)
	}
}

// TC-018: outbound Accept-Encoding is the client's offer narrowed to what
// the capture path can decode (AC2.1.6).
func TestNarrowAcceptEncoding(t *testing.T) {
	tests := []struct {
		name    string
		in      []string // nil = header absent
		want    string
		present bool
	}{
		{"absent stays absent", nil, "", false},
		{"gzip among others", []string{"br, gzip"}, "gzip", true},
		{"only unsupported codings", []string{"br"}, "identity", true},
		{"zstd and deflate", []string{"zstd, deflate"}, "identity", true},
		{"gzip refused with q=0", []string{"gzip;q=0, br"}, "identity", true},
		{"case and weights", []string{"GZIP;q=0.8, br;q=1.0"}, "gzip", true},
		{"wildcard", []string{"*"}, "gzip", true},
		{"split across header lines", []string{"br", "gzip"}, "gzip", true},
		{"identity only", []string{"identity"}, "identity", true},
		{"empty value", []string{""}, "identity", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			if tt.in != nil {
				h["Accept-Encoding"] = tt.in
			}
			narrowAcceptEncoding(h)
			got, present := h["Accept-Encoding"]
			if present != tt.present || (present && (len(got) != 1 || got[0] != tt.want)) {
				t.Fatalf("Accept-Encoding = %v (present %v), want %q (present %v)", got, present, tt.want, tt.present)
			}
		})
	}
}

func TestOutboundAcceptEncodingIsNarrowedOnTheWire(t *testing.T) {
	up := fakellm.New(t)
	proxy := start(t, up.URL)
	do(t, "POST", proxy+"/v1/messages", `{}`, map[string]string{"Accept-Encoding": "br, zstd, gzip"})
	req, _ := http.NewRequest("POST", proxy+"/v1/messages", strings.NewReader("{}"))
	req.Header["Accept-Encoding"] = nil
	tr := &http.Transport{DisableCompression: true} // send no Accept-Encoding at all
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	reqs := up.Requests()
	if got := reqs[0].Header.Get("Accept-Encoding"); got != "gzip" {
		t.Errorf("first request: upstream saw Accept-Encoding %q, want gzip", got)
	}
	if got, ok := reqs[1].Header["Accept-Encoding"]; ok {
		t.Errorf("second request: upstream saw Accept-Encoding %v, want none", got)
	}
}
