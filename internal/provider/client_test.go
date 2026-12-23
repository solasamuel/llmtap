package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"net"
	"net/netip"

	"github.com/solasamuel/llmtap/internal/egress"
	"github.com/solasamuel/llmtap/internal/fakellm"
)

var ctx = context.Background()

// Assembled from pieces so the file holds nothing a secret scanner stops.
var (
	anthropicKey = "sk-" + "ant-api03-" + strings.Repeat("Te5tKey0", 6)
	openaiKey    = "sk-" + "proj-" + strings.Repeat("0penA1k3", 6)
)

// sleeps records what the client waited for instead of waiting.
type sleeps struct {
	mu sync.Mutex
	d  []time.Duration
}

func (s *sleeps) sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.d = append(s.d, d)
	s.mu.Unlock()
	return ctx.Err()
}

func (s *sleeps) all() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.d...)
}

func client(t *testing.T, up *fakellm.Server) (*Client, *sleeps) {
	t.Helper()
	base, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := &sleeps{}
	return &Client{
		BaseURL: map[string]*url.URL{"anthropic": base, "openai": base},
		Keys:    map[string]string{"anthropic": anthropicKey, "openai": openaiKey},
		Timeout: 5 * time.Second,
		Sleep:   s.sleep,
	}, s
}

func messages() Request {
	return Request{Provider: "anthropic", Endpoint: "/v1/messages", Body: []byte(`{}`)}
}

func wantKind(t *testing.T, err error, kind Kind) *Error {
	t.Helper()
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("error = %v, want a *provider.Error of kind %s", err, kind)
	}
	if pe.Kind != kind {
		t.Fatalf("kind = %s (%v), want %s", pe.Kind, err, kind)
	}
	return pe
}

// T6.2.1: each provider gets its own credential, in its own header, and
// the API version the case was captured with.
func TestAuthAndVersionHeaders(t *testing.T) {
	up := fakellm.New(t)
	c, _ := client(t, up)

	resp, err := c.Do(ctx, Request{
		Provider: "anthropic", Endpoint: "/v1/messages", Body: []byte(`{"model":"m","max_tokens":8,"messages":[]}`),
		Headers: map[string][]string{
			"Anthropic-Version": {"2024-10-22"}, "Anthropic-Beta": {"a-2026", "b-2026"},
			"X-Trace": {"kept with the case, but not ours to send"}, "Content-Type": {"text/plain"},
		},
	})
	if err != nil || resp.Attempts != 1 || !strings.Contains(string(resp.Body), "Hello from fakellm") {
		t.Fatalf("%+v, %v", resp, err)
	}
	got := up.Requests()[0]
	if got.Path != "/v1/messages" || got.Method != http.MethodPost || string(got.Body) != `{"model":"m","max_tokens":8,"messages":[]}` {
		t.Errorf("request: %s %s %s", got.Method, got.Path, got.Body)
	}
	for header, want := range map[string]string{
		"X-Api-Key": anthropicKey, "Anthropic-Version": "2024-10-22", "Content-Type": "application/json",
		"Authorization": "", "X-Trace": "",
	} {
		if v := got.Header.Get(header); v != want {
			t.Errorf("%s = %q, want %q", header, v, want)
		}
	}
	if beta := got.Header.Values("Anthropic-Beta"); len(beta) != 2 || beta[1] != "b-2026" {
		t.Errorf("anthropic-beta = %v", beta)
	}
	if ua := got.Header.Get("User-Agent"); !strings.HasPrefix(ua, "llmtap/") {
		t.Errorf("user agent = %q", ua)
	}

	// A case with no stored version still needs one.
	if _, err := c.Do(ctx, messages()); err != nil {
		t.Fatal(err)
	}
	if v := up.Requests()[1].Header.Get("Anthropic-Version"); v != DefaultAnthropicVersion {
		t.Errorf("default anthropic-version = %q", v)
	}

	if _, err := c.Do(ctx, Request{Provider: "openai", Endpoint: "/v1/chat/completions", Body: []byte(`{"model":"m","messages":[]}`),
		Headers: map[string][]string{"Anthropic-Version": {"2024-10-22"}}}); err != nil {
		t.Fatal(err)
	}
	got = up.Requests()[2]
	if got.Header.Get("Authorization") != "Bearer "+openaiKey || got.Header.Get("X-Api-Key") != "" || got.Header.Get("Anthropic-Version") != "" || got.Path != "/v1/chat/completions" {
		t.Errorf("openai request headers: %v", got.Header)
	}
}

func TestBaseURLWithAPathPrefix(t *testing.T) {
	up := fakellm.New(t)
	up.On("POST", "/gateway/anthropic/v1/messages", fakellm.Response{Body: fakellm.AnthropicMessage("via gateway")})
	c, _ := client(t, up)
	c.BaseURL["anthropic"], _ = url.Parse(up.URL + "/gateway/anthropic/")
	resp, err := c.Do(ctx, messages())
	if err != nil || !strings.Contains(string(resp.Body), "via gateway") {
		t.Fatalf("%s, %v", resp.Body, err)
	}
}

func TestRefusesWhatItCannotSend(t *testing.T) {
	up := fakellm.New(t)
	c, _ := client(t, up)
	delete(c.Keys, "openai")
	for name, req := range map[string]Request{
		"no key":           {Provider: "openai", Endpoint: "/v1/chat/completions", Body: []byte(`{}`)},
		"unknown provider": {Provider: "acme", Endpoint: "/v1/generate", Body: []byte(`{}`)},
		"no endpoint":      {Provider: "anthropic", Body: []byte(`{}`)},
		"absolute URL":     {Provider: "anthropic", Endpoint: "https://elsewhere.example/v1/messages", Body: []byte(`{}`)},
	} {
		if _, err := c.Do(ctx, req); err == nil {
			t.Errorf("%s: sent", name)
		}
	}
	if n := len(up.Requests()); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}

// TC-087: 429 with Retry-After waits that long and tries again; a 400 is
// not retried (AC6.2.2).
func TestRetryPolicy(t *testing.T) {
	t.Run("429 then 200", func(t *testing.T) {
		up := fakellm.New(t)
		up.On("POST", "/v1/messages",
			fakellm.Response{Status: 429, Header: http.Header{"Retry-After": {"1"}}, Body: []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)},
			fakellm.Response{Body: fakellm.AnthropicMessage("after the wait")})
		c, s := client(t, up)
		resp, err := c.Do(ctx, messages())
		if err != nil || resp.Attempts != 2 || !strings.Contains(string(resp.Body), "after the wait") {
			t.Fatalf("%+v, %v", resp, err)
		}
		if got := s.all(); len(got) != 1 || got[0] < time.Second || got[0] > 2*time.Second {
			t.Errorf("waited %v, want once, for at least the 1s the provider asked for", got)
		}
		if n := len(up.Requests()); n != 2 {
			t.Errorf("%d requests, want 2", n)
		}
	})

	t.Run("400 is final", func(t *testing.T) {
		up := fakellm.New(t)
		up.On("POST", "/v1/messages", fakellm.Response{Status: 400, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"temperature is not supported for this model"}}`)})
		c, s := client(t, up)
		_, err := c.Do(ctx, messages())
		pe := wantKind(t, err, KindRejected)
		if pe.Status != 400 || pe.Attempts != 1 || !strings.Contains(err.Error(), "temperature is not supported") || !strings.Contains(err.Error(), "invalid_request_error") {
			t.Errorf("%+v: %v", pe, err)
		}
		if len(up.Requests()) != 1 || len(s.all()) != 0 {
			t.Errorf("%d requests, %d waits; want exactly 1 request", len(up.Requests()), len(s.all()))
		}
	})

	t.Run("other statuses", func(t *testing.T) {
		for status, want := range map[int]struct {
			kind     Kind
			requests int
		}{
			401: {KindAuth, 1}, 403: {KindAuth, 1}, 404: {KindRejected, 1}, 413: {KindRejected, 1}, 422: {KindRejected, 1},
			408: {KindServerError, 3}, 409: {KindServerError, 3}, 429: {KindRateLimited, 3}, 500: {KindServerError, 3}, 502: {KindServerError, 3}, 503: {KindServerError, 3}, 529: {KindServerError, 3},
			302: {KindRejected, 1},
		} {
			up := fakellm.New(t)
			up.On("POST", "/v1/messages", fakellm.Response{Status: status, Header: http.Header{"Location": {"http://127.0.0.1:1/elsewhere"}}, Body: []byte(`not json`)})
			c, _ := client(t, up)
			c.Retries = 2
			_, err := c.Do(ctx, messages())
			pe := wantKind(t, err, want.kind)
			if n := len(up.Requests()); n != want.requests || pe.Attempts != want.requests || pe.Status != status {
				t.Errorf("status %d: %d requests, error %+v; want %d requests", status, n, pe, want.requests)
			}
		}
	})
}

func TestBackoffGrowsIsJitteredAndIsCapped(t *testing.T) {
	up := fakellm.New(t)
	up.On("POST", "/v1/messages", fakellm.Response{Status: 503})
	c, s := client(t, up)
	c.Retries = 9
	_, err := c.Do(ctx, messages())
	_ = wantKind(t, err, KindServerError)
	waits := s.all()
	if len(waits) != 9 || len(up.Requests()) != 10 {
		t.Fatalf("%d waits and %d requests; want 9 and 10", len(waits), len(up.Requests()))
	}
	for i, d := range waits {
		full := min(baseBackoff<<i, maxBackoff)
		if d < full/2 || d > full {
			t.Errorf("wait %d = %v, want between %v and %v", i+1, d, full/2, full)
		}
	}
	if waits[8] > maxBackoff {
		t.Errorf("the last wait %v exceeds the cap %v", waits[8], maxBackoff)
	}
	// Jitter: with nine waits, at least one is off the exact power of two.
	exact := 0
	for i, d := range waits {
		if d == min(baseBackoff<<i, maxBackoff) {
			exact++
		}
	}
	if exact == len(waits) {
		t.Error("no wait was jittered")
	}
	// The default is a handful of retries, not none and not dozens.
	d, _ := client(t, up)
	if n := d.retries(); n < 2 || n > 8 {
		t.Errorf("default retries = %d", n)
	}
}

func TestRetryAfterForms(t *testing.T) {
	for header, want := range map[string]time.Duration{
		"3":   3 * time.Second,
		"0":   0,
		"1.5": 1500 * time.Millisecond,
		time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat): 10 * time.Second,
	} {
		got, ok := retryAfter(http.Header{"Retry-After": {header}}, time.Now())
		if !ok || got < want-2*time.Second || got > want+time.Second {
			t.Errorf("Retry-After %q = %v, %v; want about %v", header, got, ok, want)
		}
	}
	for _, bad := range []string{"", "soon", "-5"} {
		if _, ok := retryAfter(http.Header{"Retry-After": {bad}}, time.Now()); ok {
			t.Errorf("Retry-After %q was understood", bad)
		}
	}

	// A provider that asks for longer than llmtap will wait ends the case
	// now, instead of holding a worker for minutes.
	up := fakellm.New(t)
	up.On("POST", "/v1/messages", fakellm.Response{Status: 429, Header: http.Header{"Retry-After": {"3600"}}})
	c, s := client(t, up)
	_, err := c.Do(ctx, messages())
	pe := wantKind(t, err, KindRateLimited)
	if len(up.Requests()) != 1 || len(s.all()) != 0 || !strings.Contains(pe.Error(), "1h0m0s") {
		t.Errorf("%d requests, waits %v, error %v", len(up.Requests()), s.all(), pe)
	}
}

func TestNetworkErrorsAreRetried(t *testing.T) {
	up := fakellm.New(t)
	// The connection is cut twice, then the reply arrives.
	up.On("POST", "/v1/messages",
		fakellm.Response{Truncate: true}, fakellm.Response{Truncate: true},
		fakellm.Response{Body: fakellm.AnthropicMessage("third time")})
	c, s := client(t, up)
	resp, err := c.Do(ctx, messages())
	if err != nil || resp.Attempts != 3 || len(s.all()) != 2 {
		t.Fatalf("%+v, %v, waits %v", resp, err, s.all())
	}

	gone := fakellm.New(t)
	c, _ = client(t, gone)
	gone.Close()
	c.Retries = 2
	_, err = c.Do(ctx, messages())
	if pe := wantKind(t, err, KindNetwork); pe.Attempts != 3 {
		t.Errorf("%+v", pe)
	}
}

// TC-088 at the level of the client: a request that hangs ends as a
// timeout, and is not sent again (AC6.2.3).
func TestTimeout(t *testing.T) {
	up := fakellm.New(t)
	up.On("POST", "/v1/messages", fakellm.Response{Delay: 2 * time.Second, Body: fakellm.AnthropicMessage("too late")})
	c, s := client(t, up)
	c.Timeout = 60 * time.Millisecond
	start := time.Now()
	_, err := c.Do(ctx, messages())
	pe := wantKind(t, err, KindTimeout)
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %v to give up on a 60ms timeout", took)
	}
	if pe.Attempts != 1 || len(s.all()) != 0 || !strings.Contains(pe.Error(), "60ms") {
		t.Errorf("%+v, waits %v", pe, s.all())
	}
}

func TestCancellation(t *testing.T) {
	up := fakellm.New(t)
	up.On("POST", "/v1/messages", fakellm.Response{Delay: 2 * time.Second, Body: fakellm.AnthropicMessage("too late")})
	c, _ := client(t, up)
	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	_, err := c.Do(cctx, messages())
	_ = wantKind(t, err, KindCancelled)
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %v to notice the cancellation", took)
	}

	// Cancelled while waiting to retry: no further request.
	busy := fakellm.New(t)
	busy.On("POST", "/v1/messages", fakellm.Response{Status: 503})
	c, _ = client(t, busy)
	cctx, cancel = context.WithCancel(ctx)
	c.Sleep = func(context.Context, time.Duration) error { cancel(); return context.Canceled }
	_, err = c.Do(cctx, messages())
	_ = wantKind(t, err, KindCancelled)
	if n := len(busy.Requests()); n != 1 {
		t.Errorf("%d requests after cancellation, want 1", n)
	}
}

// A redirect is not followed: the credential goes to the host it was
// meant for and nowhere else.
func TestRedirectsAreNotFollowed(t *testing.T) {
	var elsewhere []http.Header
	var mu sync.Mutex
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		elsewhere = append(elsewhere, r.Header.Clone())
		mu.Unlock()
		_, _ = w.Write(fakellm.AnthropicMessage("from elsewhere"))
	}))
	defer other.Close()
	up := fakellm.New(t)
	up.On("POST", "/v1/messages", fakellm.Response{Status: 307, Header: http.Header{"Location": {other.URL + "/v1/messages"}}})
	c, _ := client(t, up)
	_, err := c.Do(ctx, messages())
	_ = wantKind(t, err, KindRejected)
	mu.Lock()
	defer mu.Unlock()
	if len(elsewhere) != 0 {
		t.Errorf("the request, with its key, followed a redirect to another host: %v", elsewhere)
	}
}

// Errors are shown to people and written to the run store. They never
// carry the key, and a long provider message is cut.
func TestErrorsDoNotCarryTheKeyAndAreBounded(t *testing.T) {
	up := fakellm.New(t)
	up.On("POST", "/v1/messages", fakellm.Response{Status: 401, Body: []byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key: ` + anthropicKey + ` ` + strings.Repeat("x", 5000) + `"}}`)})
	c, _ := client(t, up)
	_, err := c.Do(ctx, messages())
	pe := wantKind(t, err, KindAuth)
	if strings.Contains(err.Error(), anthropicKey) || strings.Contains(pe.Message, "Te5tKey0") {
		t.Errorf("the error carries the key: %v", err)
	}
	if len(err.Error()) > 600 {
		t.Errorf("the error is %d bytes long", len(err.Error()))
	}
	if !strings.Contains(err.Error(), "authentication_error") {
		t.Errorf("the error lost the provider's reason: %v", err)
	}
}

func TestDefaultBaseURLs(t *testing.T) {
	if got := DefaultBaseURL("anthropic"); got == nil || got.String() != "https://api.anthropic.com" {
		t.Errorf("anthropic: %v", got)
	}
	if got := DefaultBaseURL("openai"); got == nil || got.String() != "https://api.openai.com" {
		t.Errorf("openai: %v", got)
	}
	if got := DefaultBaseURL("acme"); got != nil {
		t.Errorf("acme: %v", got)
	}
	if KeyEnv("anthropic") != "ANTHROPIC_API_KEY" || KeyEnv("openai") != "OPENAI_API_KEY" || KeyEnv("acme") != "" {
		t.Error("KeyEnv")
	}
}

// AC11.1.2: a credential that is an OAuth token is sent as a bearer
// header, and no API key header goes with it.
func TestBearerCredential(t *testing.T) {
	up := fakellm.New(t)
	c, _ := client(t, up)
	c.Bearer = map[string]bool{"anthropic": true}
	if _, err := c.Do(ctx, messages()); err != nil {
		t.Fatal(err)
	}
	h := up.Requests()[0].Header
	if h.Get("Authorization") != "Bearer "+anthropicKey || h.Get("X-Api-Key") != "" {
		t.Errorf("Authorization %q, X-Api-Key %q", h.Get("Authorization"), h.Get("X-Api-Key"))
	}
}

// AC11.1.4: a request may replace the versioning headers stored with its
// case, and nothing else.
func TestHeaderOverride(t *testing.T) {
	up := fakellm.New(t)
	c, _ := client(t, up)
	req := messages()
	req.Headers = map[string][]string{"Anthropic-Version": {"2023-06-01"}, "Anthropic-Beta": {"a-1", "b-2"}}
	req.Override = http.Header{"Anthropic-Version": {"2026-10-21"}, "X-Api-Key": {"other"}, "X-Extra": {"1"}}
	if _, err := c.Do(ctx, req); err != nil {
		t.Fatal(err)
	}
	h := up.Requests()[0].Header
	if h.Get("Anthropic-Version") != "2026-10-21" || strings.Join(h.Values("Anthropic-Beta"), ",") != "a-1,b-2" {
		t.Errorf("version %q, beta %v", h.Get("Anthropic-Version"), h.Values("Anthropic-Beta"))
	}
	if h.Get("X-Api-Key") != anthropicKey || h.Get("X-Extra") != "" {
		t.Errorf("an override reached a header it may not set: %v", h)
	}
	req.Override = http.Header{"Anthropic-Beta": {"c-3"}}
	if _, err := c.Do(ctx, req); err != nil {
		t.Fatal(err)
	}
	if h := up.Requests()[1].Header; strings.Join(h.Values("Anthropic-Beta"), ",") != "c-3" || h.Get("Anthropic-Version") != "2023-06-01" {
		t.Errorf("beta %v, version %q", h.Values("Anthropic-Beta"), h.Get("Anthropic-Version"))
	}
}

// TC-262, at the client: a connection refused by the egress check is its
// own kind of failure and is not tried again: asking twice would be
// refused twice (AC14.7.1).
func TestEgressRefusalIsNotRetried(t *testing.T) {
	up := fakellm.New(t)
	c, s := client(t, up)
	dials := 0
	c.HTTP = HTTPClient(func(tr *http.Transport) {
		tr.DialContext = func(context.Context, string, string) (net.Conn, error) {
			dials++
			return nil, &egress.Refused{Host: "cloud.test", Addr: netip.MustParseAddr("203.0.113.9")}
		}
	})
	_, err := c.Do(ctx, messages())
	pe := wantKind(t, err, KindEgressRefused)
	if pe.Attempts > 1 || dials != 1 || len(s.all()) != 0 || len(up.Requests()) != 0 {
		t.Errorf("%+v after %d dials and waits %v", pe, dials, s.all())
	}
	if !strings.Contains(pe.Error(), "egress_refused") || !strings.Contains(pe.Error(), "cloud.test") {
		t.Errorf("the error: %v", pe)
	}
}
