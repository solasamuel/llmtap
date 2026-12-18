// Package proxy is llmtap's capturing reverse proxy. It forwards every
// request to one fixed upstream and returns the upstream's response
// unchanged. The client must not be able to tell it is there.
package proxy

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/solasamuel/llmtap/internal/logging"
)

// Options configures the proxy.
type Options struct {
	// Upstream is where every request goes. It is fixed for the life of the
	// proxy: nothing in a request can change it.
	Upstream *url.URL
	Log      *slog.Logger
	// Transport overrides the outbound transport; nil uses NewTransport.
	Transport http.RoundTripper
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

// New returns the proxy handler.
func New(o Options) http.Handler {
	if o.Transport == nil {
		o.Transport = NewTransport()
	}
	p := &proxy{o: o}
	rp := &httputil.ReverseProxy{
		// Rewrite, unlike the legacy Director, strips inbound Forwarded and
		// X-Forwarded-* headers and adds none, so the upstream sees a request
		// indistinguishable from a direct one.
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(o.Upstream) // overwrites scheme and host on every request
			narrowAcceptEncoding(pr.Out.Header)
		},
		Transport:      o.Transport,
		FlushInterval:  -1, // flush every write: a token stream must not be batched
		ModifyResponse: p.modifyResponse,
		ErrorHandler:   p.badGateway,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), startKey{}, time.Now())))
	})
}

type proxy struct{ o Options }

func (p *proxy) modifyResponse(resp *http.Response) error {
	p.logRequest(resp.Request, resp.StatusCode)
	return nil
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
	p.o.Log.Warn("upstream unreachable", "upstream", p.o.Upstream.Host, "error", err.Error())
	body, _ := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]string{
			"type":    "llmtap_upstream_unreachable",
			"message": "llmtap could not reach the upstream " + p.o.Upstream.Host + ": " + err.Error(),
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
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
