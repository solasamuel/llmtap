package proxy

import (
	"bufio"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/capture"
	"github.com/solasamuel/llmtap/internal/fakellm"
)

func matching(o *Options) {
	reg := adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}
	o.Match = func(method, path string) (string, bool) {
		a, err := reg.Detect(method, path, "")
		if err != nil {
			return "", false
		}
		return a.Name(), true
	}
}

func waitSkipped(t *testing.T, c *capture.Counters, r capture.SkipReason, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for c.Snapshot().Skipped[r] != want {
		if time.Now().After(deadline) {
			t.Fatalf("skipped[%s] = %d, want %d (%+v)", r, c.Snapshot().Skipped[r], want, c.Snapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TC-033: only 2xx responses on generation endpoints become cases; the rest
// is proxied untouched and counted by reason (AC2.5.1, AC2.5.3).
func TestIneligibleExchangesAreProxiedButNotCaptured(t *testing.T) {
	up := fakellm.New(t)
	up.On("POST", "/v1/messages",
		fakellm.Response{Status: 429, Header: http.Header{"Retry-After": {"3"}}, Body: []byte(`{"type":"error","error":{"type":"rate_limit_error"}}`)},
		fakellm.Response{Status: 500, Body: []byte(`{"type":"error","error":{"type":"api_error"}}`)},
		fakellm.Response{Body: fakellm.AnthropicMessage("fine")},
	)
	up.On("POST", "/v1/messages/count_tokens", fakellm.Response{Body: []byte(`{"input_tokens":7}`)})
	up.On("POST", "/v1/embeddings", fakellm.Response{Body: []byte(`{"data":[]}`)})
	counters := &capture.Counters{}
	opt, ch := capturing(counters, 1<<20)
	proxy := start(t, up.URL, opt, matching)

	if r := do(t, "POST", proxy+"/v1/messages", `{}`, nil); r.status != 429 || r.header.Get("Retry-After") != "3" || !strings.Contains(string(r.body), "rate_limit_error") {
		t.Errorf("429 not relayed intact: %d %q", r.status, r.body)
	}
	if r := do(t, "POST", proxy+"/v1/messages", `{}`, nil); r.status != 500 || !strings.Contains(string(r.body), "api_error") {
		t.Errorf("500 not relayed intact: %d %q", r.status, r.body)
	}
	if r := do(t, "GET", proxy+"/v1/models", "", nil); r.status != 200 || !strings.Contains(string(r.body), "fake-model") {
		t.Errorf("models not relayed: %d %q", r.status, r.body)
	}
	if r := do(t, "POST", proxy+"/v1/messages/count_tokens", `{}`, nil); string(r.body) != `{"input_tokens":7}` {
		t.Errorf("count_tokens not relayed: %q", r.body)
	}
	if r := do(t, "POST", proxy+"/v1/embeddings", `{}`, nil); string(r.body) != `{"data":[]}` {
		t.Errorf("embeddings not relayed: %q", r.body)
	}
	none(t, ch)
	s := counters.Snapshot()
	if s.Skipped[capture.SkipStatus] != 2 || s.Skipped[capture.SkipEndpoint] != 3 || s.TotalSkipped() != 5 {
		t.Fatalf("skipped = %v; want status 2, endpoint 3", s.Skipped)
	}

	// The same endpoint with a 200 is captured, tagged with its provider.
	do(t, "POST", proxy+"/v1/messages", `{"model":"m"}`, nil)
	if ex := next(t, ch); ex.Provider != "anthropic" || ex.Status != 200 {
		t.Fatalf("exchange = %+v", ex)
	}
	do(t, "POST", proxy+"/v1/chat/completions", `{"model":"m"}`, nil)
	if ex := next(t, ch); ex.Provider != "openai" {
		t.Fatalf("provider = %q, want openai", ex.Provider)
	}
}

func TestBodiesOfIneligibleEndpointsAreNotCopied(t *testing.T) {
	up := fakellm.New(t)
	big := strings.Repeat("x", 64*1024)
	up.On("POST", "/v1/files", fakellm.Response{Body: []byte(big)})
	counters := &capture.Counters{}
	opt, ch := capturing(counters, 16) // a cap this small would mark any copied body oversized
	proxy := start(t, up.URL, opt, matching)
	if r := do(t, "POST", proxy+"/v1/files", big, nil); string(r.body) != big {
		t.Fatal("body not relayed")
	}
	none(t, ch)
	if s := counters.Snapshot(); s.Skipped[capture.SkipOversized] != 0 || s.Skipped[capture.SkipEndpoint] != 1 {
		t.Fatalf("skipped = %v; the endpoint is ineligible, so nothing should have been copied or measured", s.Skipped)
	}
}

// TC-034: a client that disconnects mid-stream leaves no case behind (AC2.5.2).
func TestClientAbortDiscardsTheCapture(t *testing.T) {
	up := fakellm.New(t)
	chunks := []fakellm.Chunk{{Data: "data: 1\n\n"}, {Data: "data: 2\n\n", Delay: 50 * time.Millisecond}}
	for range 20 {
		chunks = append(chunks, fakellm.Chunk{Data: "data: more\n\n", Delay: 50 * time.Millisecond})
	}
	up.On("POST", "/v1/messages", fakellm.Response{Chunks: chunks})
	counters := &capture.Counters{}
	opt, ch := capturing(counters, 1<<20)
	proxy := start(t, up.URL, opt, matching)

	resp, err := http.Post(proxy+"/v1/messages", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	for range 4 { // two events, each a data line and a blank line
		if _, err := br.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	_ = resp.Body.Close() // walk away mid-stream

	waitSkipped(t, counters, capture.SkipAborted, 1)
	none(t, ch)
}

// An upstream that dies mid-response is not the client's doing: it is
// counted as incomplete, and still never captured.
func TestUpstreamTruncationIsIncomplete(t *testing.T) {
	up := fakellm.New(t)
	up.On("POST", "/v1/messages", fakellm.Response{Chunks: []fakellm.Chunk{{Data: "data: partial\n\n"}}, Truncate: true})
	counters := &capture.Counters{}
	opt, ch := capturing(counters, 1<<20)
	proxy := start(t, up.URL, opt, matching)

	resp, err := http.Post(proxy+"/v1/messages", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	_, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr == nil {
		t.Error("the client should see the truncation, exactly as it would without the proxy")
	}
	waitSkipped(t, counters, capture.SkipIncomplete, 1)
	none(t, ch)
	if n := counters.Snapshot().Skipped[capture.SkipAborted]; n != 0 {
		t.Errorf("skipped[aborted] = %d; the client did not abort", n)
	}
}
