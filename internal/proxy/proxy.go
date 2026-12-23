// Package proxy is llmtap's capturing reverse proxy. It forwards every
// request to the upstream of the route its path matches, in a table fixed
// at start-up, and returns the upstream's response unchanged. The client
// must not be able to tell it is there.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/solasamuel/llmtap/internal/capture"
	"github.com/solasamuel/llmtap/internal/egress"
	"github.com/solasamuel/llmtap/internal/logging"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
	"github.com/solasamuel/llmtap/internal/route"
)

// Options configures the proxy.
type Options struct {
	// Upstream is where every request goes when there is no route table.
	// It is fixed for the life of the proxy: nothing in a request can
	// change it.
	Upstream *url.URL
	// Routes is the route table. It is fixed for the life of the proxy,
	// and only a request's path is matched against it: no header, host or
	// request URI can choose a route or change where one goes. A path no
	// route matches is answered with 404 and forwarded nowhere. Nil means
	// one route, with prefix /, to Upstream.
	Routes *route.Table
	Log    *slog.Logger
	// Control configures llmtap's own request headers.
	Control Control
	// Transport overrides the outbound transport; nil uses NewTransport.
	Transport http.RoundTripper

	// Capture receives each completed exchange. It is called after the
	// client has the whole response, and it must not block: hand the
	// exchange to a queue. Nil disables capture and bodies are not copied.
	Capture func(*capture.Exchange)
	// MaxCaptureBytes caps the copy kept of each body. An exchange with a
	// larger request or response is relayed in full but not captured.
	MaxCaptureBytes int64
	// Counters records why exchanges were not captured. Required with Capture.
	Counters *capture.Counters
	// Match says whether a request is a generation call worth capturing and
	// which provider it belongs to. Requests it rejects are proxied without
	// their bodies being copied. Nil captures every request. The path is
	// the one the upstream is sent, with the route's prefix removed.
	Match func(method, path string) (provider string, ok bool)
	// MatchRoute is Match for a caller that needs to know the route. It
	// is used in place of Match when set.
	MatchRoute func(r route.Route, method, path string) (provider string, ok bool)
	// Headers picks the request headers an exchange keeps. Nil keeps the
	// default allowlist. Credentials must never pass it.
	Headers func(http.Header) http.Header
}

// DefaultMaxCaptureBytes is used when Options.MaxCaptureBytes is zero.
const DefaultMaxCaptureBytes = 8 << 20

// Control configures the request headers that speak to llmtap and not to
// the model.
type Control struct {
	// AgentHeader names the header that labels the agent sending a
	// request, in canonical form. Empty: no header is read or removed.
	AgentHeader string
	// Forward leaves the control headers on the forwarded request.
	Forward bool
	// Secret reports whether a value looks like something that must not
	// be stored. Such a label is refused. Nil: nothing does.
	Secret func(string) bool
}

// agent resolves the agent label of a request: its agent header when
// that is one valid label, else the route's agent. A header that is
// present and not valid leaves the request without an agent, and is
// counted: it is not quietly given the route's.
func (p *proxy) agent(h http.Header, rt route.Route) string {
	name := p.o.Control.AgentHeader
	if name == "" {
		return rt.Agent
	}
	values := h.Values(name)
	if len(values) == 0 {
		return rt.Agent
	}
	if v := values[0]; len(values) == 1 && model.ValidAgent(v) && (p.o.Control.Secret == nil || !p.o.Control.Secret(v)) {
		return v
	}
	p.o.Counters.InvalidAgent()
	return ""
}

// NewTransport returns the outbound transport. Compression is not negotiated
// behind the client's back: the client's own Accept-Encoding (narrowed, see
// narrowAcceptEncoding) is what the upstream sees, and the bytes the upstream
// sends are the bytes the client gets.
func NewTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableCompression = true
	t.MaxIdleConnsPerHost = 100 // one upstream host carries all traffic
	t.ForceAttemptHTTP2 = true
	return t
}

type startKey struct{}
type pendingKey struct{}
type routeKey struct{}

// matched is the route a request was matched to, and its path with the
// route's prefix removed.
type matched struct {
	route route.Route
	path  string
}

// pending is an exchange in flight.
type pending struct {
	ex  *capture.Exchange
	req *teeBody        // nil when the request has no body
	ctx context.Context // the client's request context
}

// New returns the proxy handler.
func New(o Options) http.Handler {
	if o.Transport == nil {
		o.Transport = NewTransport()
	}
	if o.MaxCaptureBytes <= 0 {
		o.MaxCaptureBytes = DefaultMaxCaptureBytes
	}
	if o.Headers == nil {
		o.Headers = redact.Headers{}.Filter
	}
	if o.Counters == nil {
		o.Counters = &capture.Counters{}
	}
	if o.Routes == nil {
		o.Routes = route.Single(o.Upstream)
	}
	p := &proxy{o: o}
	rp := &httputil.ReverseProxy{
		// Rewrite, unlike the legacy Director, strips inbound Forwarded and
		// X-Forwarded-* headers and adds none, so the upstream sees a request
		// indistinguishable from a direct one.
		Rewrite: func(pr *httputil.ProxyRequest) {
			m := pr.In.Context().Value(routeKey{}).(matched)
			// The upstream is sent the path without the route's prefix. The
			// escaped form is dropped: it is derived again from the path.
			pr.Out.URL.Path, pr.Out.URL.RawPath = m.path, ""
			pr.SetURL(m.route.Upstream) // overwrites scheme and host on every request
			narrowAcceptEncoding(pr.Out.Header)
			if name := o.Control.AgentHeader; name != "" && !o.Control.Forward {
				pr.Out.Header.Del(name) // llmtap's own header, not the upstream's
			}
			if m.route.StripCredentials {
				for name := range pr.Out.Header {
					if redact.DeniedHeader(name) {
						delete(pr.Out.Header, name)
					}
				}
			}
		},
		Transport:      o.Transport,
		FlushInterval:  -1, // flush every write: a token stream must not be batched
		ModifyResponse: p.modifyResponse,
		ErrorHandler:   p.badGateway,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rt, path, ok := o.Routes.Match(r.URL.Path)
		if !ok {
			p.noRoute(w, r)
			return
		}
		ctx := context.WithValue(r.Context(), startKey{}, start)
		ctx = context.WithValue(ctx, routeKey{}, matched{route: rt, path: path})
		provider, eligible := "", o.Capture != nil
		switch {
		case !eligible:
		case o.MatchRoute != nil:
			provider, eligible = o.MatchRoute(rt, r.Method, path)
		case o.Match != nil:
			provider, eligible = o.Match(r.Method, path)
		}
		if o.Capture != nil && !eligible {
			o.Counters.Skipped(capture.SkipEndpoint)
		}
		if eligible {
			stored := r.Header
			if name := o.Control.AgentHeader; name != "" && len(stored.Values(name)) > 0 {
				// A control header has a column of its own, and is never
				// one of the headers stored with a case.
				stored = stored.Clone()
				stored.Del(name)
			}
			pd := &pending{ctx: r.Context(), ex: &capture.Exchange{
				Provider:  provider,
				Route:     rt.Name,
				Private:   rt.Private,
				Agent:     p.agent(r.Header, rt),
				Method:    r.Method,
				Path:      path,
				Header:    o.Headers(stored),
				StartedAt: start,
			}}
			if r.Body != nil && r.Body != http.NoBody {
				// The transport reads the request body through the tee as it
				// sends it upstream; nothing is read ahead of the upload.
				pd.req = newTeeBody(r.Body, o.MaxCaptureBytes, nil)
				r.Body = pd.req
			}
			ctx = context.WithValue(ctx, pendingKey{}, pd)
		}
		rp.ServeHTTP(w, r.WithContext(ctx))
	})
}

type proxy struct{ o Options }

func (p *proxy) modifyResponse(resp *http.Response) error {
	p.logRequest(resp.Request, resp.StatusCode)
	pd, ok := resp.Request.Context().Value(pendingKey{}).(*pending)
	if !ok || resp.StatusCode == http.StatusSwitchingProtocols {
		return nil // an upgraded connection's body must stay writable; leave it alone
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// An error response is not a golden answer. Its body is not copied.
		p.o.Counters.Skipped(capture.SkipStatus)
		return nil
	}
	ex := pd.ex
	ex.Status = resp.StatusCode
	ex.ContentEncoding = resp.Header.Get("Content-Encoding")
	ex.ContentType = resp.Header.Get("Content-Type")
	ex.Stream = strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	ex.TTFB = time.Since(ex.StartedAt)
	resp.Body = newTeeBody(resp.Body, p.o.MaxCaptureBytes, func(body []byte, complete, oversized bool) {
		p.finish(pd, body, complete, oversized)
	})
	return nil
}

// finish runs once the response body has been relayed and closed.
func (p *proxy) finish(pd *pending, body []byte, complete, oversized bool) {
	ex := pd.ex
	ex.Latency = time.Since(ex.StartedAt)
	if pd.req != nil {
		var reqOver bool
		ex.RequestBody, reqOver = pd.req.snapshot()
		oversized = oversized || reqOver
	}
	switch {
	case !complete && pd.ctx.Err() != nil:
		p.o.Counters.Skipped(capture.SkipAborted) // the client went away mid-response
		return
	case !complete:
		p.o.Counters.Skipped(capture.SkipIncomplete) // the upstream failed mid-response
		return
	case oversized:
		p.o.Counters.Skipped(capture.SkipOversized)
		return
	}
	ex.ResponseBody = body
	p.o.Capture(ex)
}

func (p *proxy) logRequest(r *http.Request, status int) {
	ex := logging.FromRequest(r)
	ex.Status = status
	ex.RequestBytes = max(r.ContentLength, 0)
	if start, ok := r.Context().Value(startKey{}).(time.Time); ok {
		ex.TTFB = time.Since(start)
	}
	p.o.Log.Debug("request", "http", ex)
}

// badGateway answers when the upstream could not be reached. The body names
// llmtap so the failure is not mistaken for a provider error.
func (p *proxy) badGateway(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		// The client went away; there is nobody to answer.
		p.o.Log.Debug("client disconnected before the upstream answered", "path", r.URL.Path)
		return
	}
	p.logRequest(r, http.StatusBadGateway)
	m, _ := r.Context().Value(routeKey{}).(matched)
	host := ""
	if m.route.Upstream != nil {
		host = m.route.Upstream.Host
	}
	var refused *egress.Refused
	if errors.As(err, &refused) {
		// Nothing was sent. The log says which route and which host, and
		// nothing of the request.
		p.o.Counters.Skipped(capture.SkipEgressRefused)
		p.o.Log.Warn("egress refused", "route", m.route.Name, "host", refused.Host)
		writeError(w, http.StatusBadGateway, "llmtap_egress_refused", "llmtap did not connect to the upstream of route "+m.route.Name+": its address is not local, and egress is local-only")
		return
	}
	p.o.Log.Warn("upstream unreachable", "route", m.route.Name, "upstream", host, "error", err.Error())
	writeError(w, http.StatusBadGateway, "llmtap_upstream_unreachable", "llmtap could not reach the upstream "+host+": "+err.Error())
}

// noRoute answers a request whose path no route matches. It is not
// forwarded: a default upstream would make the table advisory.
func (p *proxy) noRoute(w http.ResponseWriter, r *http.Request) {
	p.o.Counters.Skipped(capture.SkipNoRoute)
	p.o.Log.Debug("no route for the path; the request was not forwarded", "method", r.Method)
	writeError(w, http.StatusNotFound, "llmtap_no_route", "llmtap has no route for this path, so the request was not forwarded; routes are declared under routes: in llmtap.yaml")
}

// writeError answers with an error body that names llmtap, in the shape
// both providers use for theirs.
func writeError(w http.ResponseWriter, status int, kind, message string) {
	body, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": kind, "message": message},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

// narrowAcceptEncoding reduces the client's Accept-Encoding to the codings
// the capture path can decode: gzip if the client offered it, otherwise
// identity. The upstream then answers with something the client asked for
// and llmtap can read. An absent header stays absent.
func narrowAcceptEncoding(h http.Header) {
	values, present := h["Accept-Encoding"]
	if !present {
		return
	}
	gzipOK := false
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			coding, params, _ := strings.Cut(part, ";")
			coding = strings.ToLower(strings.TrimSpace(coding))
			if coding != "gzip" && coding != "x-gzip" && coding != "*" {
				continue
			}
			if q := strings.TrimSpace(params); strings.HasPrefix(q, "q=") && isZero(q[2:]) {
				continue // explicitly refused
			}
			gzipOK = true
		}
	}
	if gzipOK {
		h.Set("Accept-Encoding", "gzip")
	} else {
		h.Set("Accept-Encoding", "identity")
	}
}

func isZero(q string) bool {
	q = strings.TrimSpace(q)
	return q != "" && strings.Trim(q, "0.") == ""
}
