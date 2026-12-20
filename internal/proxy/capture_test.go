package proxy

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/capture"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/redact"
)

// capturing returns an option that collects captured exchanges on a channel.
func capturing(counters *capture.Counters, maxBytes int64) (func(*Options), chan *capture.Exchange) {
	ch := make(chan *capture.Exchange, 64)
	return func(o *Options) {
		o.MaxCaptureBytes = maxBytes
		o.Counters = counters
		o.Capture = func(ex *capture.Exchange) { ch <- ex }
	}, ch
}

func next(t *testing.T, ch chan *capture.Exchange) *capture.Exchange {
	t.Helper()
	select {
	case ex := <-ch:
		return ex
	case <-time.After(3 * time.Second):
		t.Fatal("no exchange was captured")
		return nil
	}
}

func none(t *testing.T, ch chan *capture.Exchange) {
	t.Helper()
	select {
	case ex := <-ch:
		t.Fatalf("unexpected capture: %s %s", ex.Method, ex.Path)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestCapturedExchangeHoldsWhatWasSentAndReceived(t *testing.T) {
	up := fakellm.New(t)
	opt, ch := capturing(&capture.Counters{}, 1<<20)
	proxy := start(t, up.URL, opt)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	got := do(t, "POST", proxy+"/v1/messages?beta=1", body, map[string]string{
		"x-api-key": "sk-ant-secret", "Authorization": "Bearer secret", "Cookie": "s=secret",
		"anthropic-version": "2023-06-01", "Content-Type": "application/json",
	})
	ex := next(t, ch)
	if ex.Method != "POST" || ex.Path != "/v1/messages" || ex.Status != 200 || ex.Stream {
		t.Errorf("exchange = %+v", ex)
	}
	if string(ex.RequestBody) != body || !bytes.Equal(ex.ResponseBody, got.body) {
		t.Errorf("bodies differ from the wire:\n req  %q\n resp %q", ex.RequestBody, ex.ResponseBody)
	}
	if ex.Latency <= 0 || ex.TTFB <= 0 || ex.TTFB > ex.Latency || ex.StartedAt.IsZero() {
		t.Errorf("timings: ttfb %v latency %v", ex.TTFB, ex.Latency)
	}
	// AC2.1.2: credentials are not retained. Only headers known to be safe are kept.
	if ex.Header.Get("anthropic-version") != "2023-06-01" || ex.Header.Get("Content-Type") != "application/json" {
		t.Errorf("safe headers missing: %v", ex.Header)
	}
	for _, h := range []string{"x-api-key", "Authorization", "Cookie"} {
		if ex.Header.Get(h) != "" {
			t.Errorf("exchange retains %s", h)
		}
	}
}

// TC-019: SSE chunks reach the client as the upstream emits them (AC2.2.1).
func TestFirstStreamChunkIsNotDelayed(t *testing.T) {
	up := fakellm.New(t)
	chunks := []fakellm.Chunk{{Data: "data: 1\n\n"}}
	for _, d := range []string{"2", "3", "4", "5"} {
		chunks = append(chunks, fakellm.Chunk{Data: "data: " + d + "\n\n", Delay: 100 * time.Millisecond})
	}
	up.On("POST", "/v1/messages", fakellm.Response{Chunks: chunks})
	opt, ch := capturing(&capture.Counters{}, 1<<20)
	proxy := start(t, up.URL, opt)

	start := time.Now()
	resp, err := http.Post(proxy+"/v1/messages", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	first := time.Since(start)
	rest, _ := io.ReadAll(br)
	total := time.Since(start)

	if total < 400*time.Millisecond {
		t.Fatalf("stream took %v; the fake should need at least 400ms", total)
	}
	if first > 150*time.Millisecond {
		t.Fatalf("first chunk after %v of a %v stream: the response was buffered", first, total)
	}
	ex := next(t, ch)
	if !ex.Stream || !strings.HasSuffix(string(ex.ResponseBody), string(rest)) || strings.Count(string(ex.ResponseBody), "data: ") != 5 {
		t.Errorf("captured stream = %q (stream=%v)", ex.ResponseBody, ex.Stream)
	}
	if ex.TTFB > 150*time.Millisecond || ex.Latency < 400*time.Millisecond {
		t.Errorf("ttfb %v, latency %v", ex.TTFB, ex.Latency)
	}
}

// TC-021: the request body is forwarded as it arrives, not after it is complete (AC2.2.2).
func TestRequestUploadIsNotBuffered(t *testing.T) {
	up := fakellm.New(t)
	opt, ch := capturing(&capture.Counters{}, 1<<20)
	proxy := start(t, up.URL, opt)

	pr, pw := io.Pipe()
	var finishedSending time.Time
	go func() {
		_, _ = pw.Write([]byte(`{"model":"m",`))
		time.Sleep(300 * time.Millisecond)
		_, _ = pw.Write([]byte(`"messages":[]}`))
		finishedSending = time.Now()
		_ = pw.Close()
	}()
	resp, err := http.Post(proxy+"/v1/messages", "application/json", pr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	req := up.Requests()[0]
	if lead := finishedSending.Sub(req.FirstByteAt); lead < 200*time.Millisecond {
		t.Fatalf("upstream saw its first byte only %v before the client finished sending: the upload was buffered", lead)
	}
	if ex := next(t, ch); string(ex.RequestBody) != `{"model":"m","messages":[]}` {
		t.Errorf("captured request = %q", ex.RequestBody)
	}
}

// TC-022: past the cap the client still gets every byte; the exchange is skipped and counted (AC2.2.3).
func TestOversizedBodiesAreSkippedAndTheClientIsUnaffected(t *testing.T) {
	up := fakellm.New(t)
	big := bytes.Repeat([]byte("0123456789abcdef"), 64*1024) // 1 MiB
	up.On("POST", "/v1/big", fakellm.Response{Body: big})
	counters := &capture.Counters{}
	opt, ch := capturing(counters, 4096)
	proxy := start(t, up.URL, opt)

	if got := do(t, "POST", proxy+"/v1/big", `{}`, nil); !bytes.Equal(got.body, big) {
		t.Fatalf("client received %d of %d bytes", len(got.body), len(big))
	}
	none(t, ch)
	if n := counters.Snapshot().Skipped[capture.SkipOversized]; n != 1 {
		t.Fatalf("skipped[oversized] = %d, want 1", n)
	}

	// An oversized request is skipped too, and still reaches the upstream whole.
	do(t, "POST", proxy+"/v1/messages", string(big), nil)
	none(t, ch)
	if n := counters.Snapshot().Skipped[capture.SkipOversized]; n != 2 {
		t.Fatalf("skipped[oversized] = %d, want 2", n)
	}
	if reqs := up.Requests(); !bytes.Equal(reqs[len(reqs)-1].Body, big) {
		t.Fatal("the oversized request did not reach the upstream intact")
	}
}

func TestWithoutACaptureHookNothingIsTeed(t *testing.T) {
	up := fakellm.New(t)
	proxy := start(t, up.URL)
	if got := do(t, "POST", proxy+"/v1/messages", `{}`, nil); got.status != 200 {
		t.Fatalf("status %d", got.status)
	}
}

// TC-023: capture work happens off the request path. A handler that is
// stuck for seconds adds nothing to what the client waits (AC2.3.1).
func TestStalledCaptureDoesNotSlowTheProxy(t *testing.T) {
	up := fakellm.New(t)
	counters := &capture.Counters{}
	stall := make(chan struct{})
	pipeline := capture.NewPipeline(4, 1, func(context.Context, *capture.Exchange) error {
		<-stall // a store that never returns
		return nil
	}, counters, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { close(stall) })
	proxy := start(t, up.URL, func(o *Options) {
		o.Counters = counters
		o.Capture = func(ex *capture.Exchange) { pipeline.TryEnqueue(ex) }
	})

	do(t, "POST", proxy+"/v1/messages", `{}`, nil) // warm the connection
	var worst time.Duration
	for range 20 {
		begin := time.Now()
		if got := do(t, "POST", proxy+"/v1/messages", `{}`, nil); got.status != 200 {
			t.Fatalf("status %d", got.status)
		}
		worst = max(worst, time.Since(begin))
	}
	if worst > 250*time.Millisecond {
		t.Fatalf("slowest request took %v with the capture handler stalled", worst)
	}
	s := counters.Snapshot()
	if s.Captured != 0 || s.Dropped == 0 {
		t.Fatalf("captured %d, dropped %d: with a stalled handler and a queue of 4 most exchanges must be dropped", s.Captured, s.Dropped)
	}
}

// The header filter decides what an exchange keeps: a configured extra
// header is kept, and a credential never is (AC4.1.1, AC4.1.2).
func TestConfiguredHeaderFilterDecidesWhatAnExchangeKeeps(t *testing.T) {
	up := fakellm.New(t)
	opt, ch := capturing(&capture.Counters{}, 1<<20)
	filter, err := redact.NewHeaders([]string{"x-trace"})
	if err != nil {
		t.Fatal(err)
	}
	proxy := start(t, up.URL, opt, func(o *Options) { o.Headers = filter.Filter })

	do(t, "POST", proxy+"/v1/messages", `{"model":"m","messages":[]}`, map[string]string{
		"x-api-key": "sk-ant-secret", "x-trace": "t-1", "x-other": "o", "anthropic-beta": "b-1",
	})
	ex := next(t, ch)
	if ex.Header.Get("x-trace") != "t-1" || ex.Header.Get("anthropic-beta") != "b-1" {
		t.Errorf("allowed headers missing: %v", ex.Header)
	}
	if ex.Header.Get("x-api-key") != "" || ex.Header.Get("x-other") != "" {
		t.Errorf("exchange retains a header that is not allowed: %v", ex.Header)
	}
}

// TC-153: every way a client authenticates to the Claude API passes
// through unchanged, and none of it is kept (AC11.1.1).
func TestClaudeCredentialsPassThroughAndAreNotKept(t *testing.T) {
	up := fakellm.New(t)
	opt, ch := capturing(&capture.Counters{}, 1<<20)
	proxy := start(t, up.URL, opt)
	bearer := "Bearer " + "sk-" + "ant-oat01-" + strings.Repeat("T0ken", 8)
	sent := map[string]string{
		"authorization": bearer, "x-api-key": "sk-" + "ant-api03-" + strings.Repeat("K3y00", 8),
		"anthropic-workspace-id": "wrkspc_01AbCdEf", "anthropic-version": "2023-06-01", "anthropic-beta": "oauth-2025-04-20",
	}
	do(t, "POST", proxy+"/v1/messages", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, sent)
	got := up.Requests()[0].Header
	for name, value := range sent {
		if got.Get(name) != value {
			t.Errorf("upstream got %s = %q, want it unchanged", name, got.Get(name))
		}
	}
	ex := next(t, ch)
	for _, name := range []string{"authorization", "x-api-key", "anthropic-workspace-id"} {
		if ex.Header.Get(name) != "" {
			t.Errorf("the exchange keeps %s", name)
		}
	}
	if ex.Header.Get("anthropic-version") == "" || ex.Header.Get("anthropic-beta") == "" {
		t.Errorf("the version and beta headers were not kept: %v", ex.Header)
	}
}
