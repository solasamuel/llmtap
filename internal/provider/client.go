// Package provider is llmtap's outbound HTTP client: it sends a replayed
// request to a provider with the right credential, waits out rate limits
// and passing failures, and describes what went wrong in terms the rest of
// llmtap can count.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/solasamuel/llmtap/internal/egress"
)

// UserAgent is sent with every request. The command line sets it to
// "llmtap/<version>". It names the tool and nothing about the user.
var UserAgent = "llmtap/dev"

// DefaultAnthropicVersion is sent for a case that was stored without an
// anthropic-version header.
const DefaultAnthropicVersion = "2023-06-01"

// Retry timing. A wait is between half of and the whole of
// baseBackoff·2ⁿ, never more than maxBackoff. A provider that asks for
// longer than maxRetryAfter is not waited for.
const (
	defaultRetries = 4
	baseBackoff    = 500 * time.Millisecond
	maxBackoff     = 30 * time.Second
	maxRetryAfter  = 60 * time.Second
	maxResponse    = 64 << 20
	maxMessage     = 300
)

// spec is what the client knows about a provider's API.
type spec struct {
	baseURL string
	keyEnv  string
	// auth puts the credential on a request.
	auth func(h http.Header, key string)
	// forward lists the stored request headers that are sent again.
	forward []string
	// defaults are sent when the case has no such header.
	defaults map[string]string
}

var specs = map[string]spec{
	"anthropic": {
		baseURL:  "https://api.anthropic.com",
		keyEnv:   "ANTHROPIC_API_KEY",
		auth:     func(h http.Header, key string) { h.Set("X-Api-Key", key) },
		forward:  []string{"Anthropic-Version", "Anthropic-Beta"},
		defaults: map[string]string{"Anthropic-Version": DefaultAnthropicVersion},
	},
	"openai": {
		baseURL: "https://api.openai.com",
		keyEnv:  "OPENAI_API_KEY",
		auth:    func(h http.Header, key string) { h.Set("Authorization", "Bearer "+key) },
	},
}

// DefaultBaseURL is the provider's own API, or nil for a provider the
// client does not know.
func DefaultBaseURL(provider string) *url.URL {
	s, ok := specs[provider]
	if !ok {
		return nil
	}
	u, _ := url.Parse(s.baseURL)
	return u
}

// KeyEnv names the environment variable that holds a provider's API key,
// or "" for a provider the client does not know.
func KeyEnv(provider string) string { return specs[provider].keyEnv }

// Kind classifies a failed request.
type Kind string

const (
	KindTimeout     Kind = "timeout"      // no response within the timeout
	KindNetwork     Kind = "network"      // could not connect, or the connection broke
	KindRateLimited Kind = "rate_limited" // 429, still, after retrying
	KindServerError Kind = "server_error" // 5xx and other passing failures, still, after retrying
	KindAuth        Kind = "auth"         // 401 or 403: the key was refused
	KindRejected    Kind = "rejected"     // any other response that will not change if asked again
	KindCancelled   Kind = "cancelled"    // the caller gave up
	// KindEgressRefused: the connection was not opened, because the
	// address is not local and egress is local-only.
	KindEgressRefused Kind = "egress_refused"
)

// Error is a request that did not produce a response.
type Error struct {
	Kind     Kind
	Status   int // HTTP status, or 0 if there was none
	Message  string
	Attempts int
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(string(e.Kind))
	if e.Status != 0 {
		fmt.Fprintf(&b, " (HTTP %d)", e.Status)
	}
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	if e.Attempts > 1 {
		fmt.Fprintf(&b, " (after %d attempts)", e.Attempts)
	}
	return b.String()
}

// Request is one call to a provider.
type Request struct {
	Provider string // adapter name
	Endpoint string // path, such as /v1/messages
	// Headers are the headers stored with the case. Only the provider's
	// own versioning headers among them are sent.
	Headers map[string][]string
	// Override replaces stored headers, for the provider's versioning
	// headers only: nothing else in it is sent.
	Override http.Header
	Body     []byte
	// Target sends the request somewhere other than the provider's own
	// base URL and credential, such as a configured route. Nil: the
	// client's BaseURL and Keys for the provider.
	Target *Target
}

// Target is where a request goes and what credential it carries.
type Target struct {
	BaseURL *url.URL
	// NoAuth sends no credential at all. Otherwise Key is sent in the
	// provider's own way; an empty Key means the client's credential for
	// the provider.
	NoAuth bool
	Key    string
	// Timeout bounds each attempt on this target. 0: the client's.
	Timeout time.Duration
}

// Response is a successful reply.
type Response struct {
	Body     []byte
	Attempts int
	Latency  time.Duration // of the attempt that succeeded
}

// Client sends requests to providers. The zero value is not usable: set
// BaseURL and Keys for every provider that will be called.
type Client struct {
	BaseURL map[string]*url.URL // by provider
	Keys    map[string]string   // by provider
	// Bearer marks a provider whose credential in Keys is an OAuth access
	// token, sent as "Authorization: Bearer" where the provider's API key
	// would have its own header.
	Bearer map[string]bool
	// Timeout bounds each attempt, from sending the request to reading the
	// last byte of the response. Zero means no bound.
	Timeout time.Duration
	// Retries is how many times a request is sent again after a 429, a
	// 5xx or a network error. Zero means the default; negative means none.
	Retries int
	// HTTP, Sleep and Rand are for tests.
	HTTP  *http.Client
	Sleep func(ctx context.Context, d time.Duration) error
	Rand  func() float64
}

func (c *Client) retries() int {
	switch {
	case c.Retries == 0:
		return defaultRetries
	case c.Retries < 0:
		return 0
	}
	return c.Retries
}

// defaultHTTP does not follow redirects: a request carries an API key, and
// it goes to the host it was addressed to and no other.
var defaultHTTP = HTTPClient(nil)

// HTTPClient returns an HTTP client as the Client uses by default, with
// its transport changed by edit: for a dialler that checks where it
// connects, say. It does not follow redirects either.
func HTTPClient(edit func(*http.Transport)) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 64
	if edit != nil {
		edit(t)
	}
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// backoff is the wait before retry number n, counted from 0.
func (c *Client) backoff(n int) time.Duration {
	full := maxBackoff
	if n < 16 && baseBackoff<<n < maxBackoff {
		full = baseBackoff << n
	}
	r := rand.Float64
	if c.Rand != nil {
		r = c.Rand
	}
	return full/2 + time.Duration(r()*float64(full/2))
}

// retryAfter reads a Retry-After header: a number of seconds or a date.
func retryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(secs * float64(time.Second)), true
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0), true
	}
	return 0, false
}

// Do sends a request and returns the response body of a 2xx reply. Any
// other outcome is an *Error.
//
// A 429, a 5xx, a 408, a 409 and a network error are tried again, after
// the wait the provider asks for or else an exponential backoff with
// jitter. A timeout is not: a generation that hung once will usually hang
// again, and each attempt may be billed. Nothing else is retried either.
func (c *Client) Do(ctx context.Context, req Request) (Response, error) {
	s, known := specs[req.Provider]
	base := c.BaseURL[req.Provider]
	key, bearer, noAuth := c.Keys[req.Provider], c.Bearer[req.Provider], false
	if t := req.Target; t != nil {
		base, noAuth = t.BaseURL, t.NoAuth
		if t.Key != "" {
			key, bearer = t.Key, false
		}
		if t.Timeout > 0 && t.Timeout != c.Timeout {
			own := *c // the target's timeout, for this request only
			own.Timeout = t.Timeout
			c = &own
		}
	}
	switch {
	case !known:
		return Response{}, &Error{Kind: KindRejected, Message: fmt.Sprintf("llmtap cannot call provider %q", req.Provider)}
	case base == nil:
		return Response{}, &Error{Kind: KindRejected, Message: "no base URL for " + req.Provider}
	case key == "" && !noAuth:
		return Response{}, &Error{Kind: KindAuth, Message: "no credential for " + req.Provider}
	case !strings.HasPrefix(req.Endpoint, "/"):
		return Response{}, &Error{Kind: KindRejected, Message: "the case's endpoint is not a path"}
	}
	target := base.JoinPath(req.Endpoint).String()

	header := http.Header{}
	for name, value := range s.defaults {
		header.Set(name, value)
	}
	stored := http.Header(req.Headers)
	for _, name := range s.forward {
		if values := stored.Values(name); len(values) > 0 {
			header[name] = append([]string(nil), values...)
		}
		if values := req.Override.Values(name); len(values) > 0 {
			header[name] = append([]string(nil), values...)
		}
	}
	header.Set("Content-Type", "application/json")
	header.Set("User-Agent", UserAgent)
	switch {
	case noAuth:
	case bearer:
		header.Set("Authorization", "Bearer "+key)
	default:
		s.auth(header, key)
	}

	for attempt := 1; ; attempt++ {
		body, latency, err := c.attempt(ctx, target, header, req.Body)
		if err == nil {
			return Response{Body: body, Attempts: attempt, Latency: latency}, nil
		}
		err.Attempts = attempt
		err.Message = c.clean(err.Message)
		if key != "" {
			err.Message = strings.ReplaceAll(err.Message, key, "[api key]")
		}
		if ctx.Err() != nil {
			return Response{}, &Error{Kind: KindCancelled, Attempts: attempt}
		}
		if !err.retry || attempt > c.retries() {
			return Response{}, &err.Error
		}
		wait := c.backoff(attempt - 1)
		if asked, ok := err.retryAfter, err.hasRetryAfter; ok {
			if asked > maxRetryAfter {
				err.Message = fmt.Sprintf("the provider asked to wait %s, longer than llmtap waits (%s)", asked.Round(time.Second), maxRetryAfter)
				return Response{}, &err.Error
			}
			wait = asked
		}
		if c.sleep(ctx, wait) != nil {
			return Response{}, &Error{Kind: KindCancelled, Attempts: attempt}
		}
	}
}

// failure is an Error with what the retry loop needs to know about it.
type failure struct {
	Error
	retry         bool
	retryAfter    time.Duration
	hasRetryAfter bool
}

func (c *Client) attempt(ctx context.Context, target string, header http.Header, body []byte) ([]byte, time.Duration, *failure) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, 0, &failure{Error: Error{Kind: KindRejected, Message: "the request could not be built"}}
	}
	hr.Header = header.Clone()
	start := time.Now()
	resp, err := c.http().Do(hr)
	if err != nil {
		return nil, 0, c.transportFailure(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, 0, c.transportFailure(ctx, err)
	}
	latency := time.Since(start)

	status := resp.StatusCode
	if status >= 200 && status < 300 {
		if len(got) > maxResponse {
			return nil, 0, &failure{Error: Error{Kind: KindRejected, Status: status, Message: "the response is larger than llmtap accepts"}}
		}
		return got, latency, nil
	}
	f := &failure{Error: Error{Status: status, Message: providerMessage(got)}}
	f.retryAfter, f.hasRetryAfter = retryAfter(resp.Header, time.Now())
	switch {
	case status == http.StatusTooManyRequests:
		f.Kind, f.retry = KindRateLimited, true
	case status >= 500, status == http.StatusRequestTimeout, status == http.StatusConflict:
		f.Kind, f.retry = KindServerError, true
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		f.Kind = KindAuth
	case status >= 300 && status < 400:
		f.Kind, f.Message = KindRejected, "the server answered with a redirect, which llmtap does not follow with an API key"
	default:
		f.Kind = KindRejected
	}
	return nil, 0, f
}

func (c *Client) transportFailure(ctx context.Context, err error) *failure {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return &failure{Error: Error{Kind: KindTimeout, Message: fmt.Sprintf("no complete response within %s", c.Timeout)}}
	}
	// A connection the egress check refused is refused every time.
	var refused *egress.Refused
	if errors.As(err, &refused) {
		return &failure{Error: Error{Kind: KindEgressRefused, Message: refused.Error()}}
	}
	// The URL is left out: the reason is what matters, and it is the same
	// for every case.
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return &failure{Error: Error{Kind: KindNetwork, Message: err.Error()}, retry: true}
}

// providerMessage picks the reason out of a provider's error body:
// {"error": {"type": ..., "message": ...}} on both APIs.
func providerMessage(body []byte) string {
	var doc struct {
		Error struct {
			Type    string `json:"type"`
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &doc) != nil || (doc.Error.Type == "" && doc.Error.Message == "") {
		return ""
	}
	if doc.Error.Type == "" {
		return doc.Error.Message
	}
	return doc.Error.Type + ": " + doc.Error.Message
}

// clean makes a message safe to show and to store: no API key, one line,
// bounded length.
func (c *Client) clean(msg string) string {
	for _, key := range c.Keys {
		if key != "" {
			msg = strings.ReplaceAll(msg, key, "[api key]")
		}
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if r := []rune(msg); len(r) > maxMessage {
		msg = string(r[:maxMessage]) + "…"
	}
	return msg
}
