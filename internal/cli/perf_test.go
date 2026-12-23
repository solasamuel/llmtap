package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/store"
)

// The performance tests run in two sizes. By default they are a smoke
// test with loose thresholds, small enough for every CI run. With
// LLMTAP_PERF=full (make perf) they run at the sizes of the test plan and
// hold the budgets of AC10.3.1 to AC10.3.3.
func perfFull() bool { return os.Getenv("LLMTAP_PERF") == "full" }

// recording is `llmtap record` running in this process in front of a fake
// provider, with everything that a real session has: capture, redaction
// and the store.
type recording struct {
	t      *testing.T
	up     *fakellm.Server
	addr   string
	cancel context.CancelFunc
	done   chan int
	stderr *syncBuffer
	store  string // the golden store the session writes
}

// stored is how many cases the session's store holds now.
func (r *recording) stored() int {
	r.t.Helper()
	g, err := store.OpenGolden(context.Background(), r.store, store.ReadOnly)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	n, err := g.Count(context.Background(), store.Filter{})
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

// settle waits until the store holds n cases. Captures are stored by two
// workers, off the request path, so two exchanges sent one after the
// other can be stored in either order: a test that goes on to name cases
// by id waits for each one before sending the next.
func (r *recording) settle(n int) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for r.stored() < n {
		if time.Now().After(deadline) {
			r.t.Fatalf("the store never held %d cases:\n%s", n, r.stderr.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func storeOf(t *testing.T, r *recording) string {
	t.Helper()
	return r.store
}

func startRecording(t *testing.T, env map[string]string, args ...string) *recording {
	t.Helper()
	up := fakellm.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	r := &recording{t: t, up: up, cancel: cancel, done: make(chan int, 1), stderr: &syncBuffer{}}
	dir := t.TempDir()
	r.store = dir + "/cases.db"
	args = append([]string{"record", "--upstream", up.URL, "--store", dir + "/cases.db", "--state-dir", dir + "/state",
		"--listen", "127.0.0.1:0", "--log-format", "json"}, args...)
	go func() { r.done <- Run(ctx, args, io.Discard, r.stderr, envOf(env)) }()
	waitListening(t, r.stderr)
	r.addr = listeningAddr(t, r.stderr.String())
	t.Cleanup(func() { cancel() })
	return r
}

// stop ends the session and returns its capture summary.
func (r *recording) stop() string {
	r.t.Helper()
	r.cancel()
	select {
	case code := <-r.done:
		if code != exit.OK {
			r.t.Fatalf("record exited %d:\n%s", code, r.stderr.String())
		}
	case <-time.After(30 * time.Second):
		r.t.Fatal("record did not stop")
	}
	return r.stderr.String()
}

// client is an HTTP client of its own, so that the two paths being
// compared never share connections.
func perfClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		MaxIdleConns: 256, MaxIdleConnsPerHost: 256,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
	}}
}

// call sends one generation request and returns how long the first byte
// of the body took, and how long the whole response took.
func call(c *http.Client, base string, i int, stream bool) (ttfb, total time.Duration, err error) {
	body := fmt.Sprintf(`{"model":"claude-test-1","max_tokens":64,"stream":%v,"messages":[{"role":"user","content":"question %d"}]}`, stream, i)
	req, err := http.NewRequest(http.MethodPost, base+"/v1/messages", strings.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("content-type", "application/json")
	start := time.Now()
	resp, err := c.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	var first [1]byte
	if _, err := io.ReadFull(resp.Body, first[:]); err != nil {
		return 0, 0, err
	}
	ttfb = time.Since(start)
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return 0, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	return ttfb, time.Since(start), nil
}

func percentile(d []time.Duration, p float64) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[min(len(s)-1, int(p*float64(len(s))))]
}

// TC-147: the latency the proxy adds, measured by sending the same calls
// straight to a local provider and through `llmtap record`, turn about so
// that drift in the machine affects both alike (AC10.3.1).
func TestPerfLatencyOverhead(t *testing.T) {
	plain, streamed := 400, 100
	// Budgets: added p50, added p99, added time to first byte of a stream.
	p50, p99, first := 5*time.Millisecond, 50*time.Millisecond, 5*time.Millisecond
	if raceEnabled {
		p50, p99, first = 15*time.Millisecond, 150*time.Millisecond, 15*time.Millisecond
	}
	if perfFull() {
		if raceEnabled {
			t.Skip("the latency budget is measured without the race detector")
		}
		plain, streamed = 10_000, 1_000
		p50, p99, first = time.Millisecond, 5*time.Millisecond, time.Millisecond
	}
	r := startRecording(t, nil, "--no-dedup")
	direct, proxied := perfClient(), perfClient()
	measure := func(n int, stream bool) (d, p []time.Duration, dFirst, pFirst []time.Duration) {
		for i := range 20 { // warm both paths: connections, code, the store
			_, _, _ = call(direct, r.up.URL, -i, stream)
			_, _, _ = call(proxied, "http://"+r.addr, -i, stream)
		}
		for i := range n {
			f1, t1, err1 := call(direct, r.up.URL, i, stream)
			f2, t2, err2 := call(proxied, "http://"+r.addr, i, stream)
			if err1 != nil || err2 != nil {
				t.Fatalf("call %d: %v, %v", i, err1, err2)
			}
			d, p, dFirst, pFirst = append(d, t1), append(p, t2), append(dFirst, f1), append(pFirst, f2)
		}
		return
	}
	d, p, _, _ := measure(plain, false)
	add50, add99 := percentile(p, 0.5)-percentile(d, 0.5), percentile(p, 0.99)-percentile(d, 0.99)
	t.Logf("non-streaming, %d calls: direct p50 %s p99 %s; proxied p50 %s p99 %s; added p50 %s p99 %s",
		plain, percentile(d, 0.5), percentile(d, 0.99), percentile(p, 0.5), percentile(p, 0.99), add50, add99)
	if add50 > p50 || add99 > p99 {
		t.Errorf("the proxy adds %s at p50 and %s at p99; the budget is %s and %s", add50, add99, p50, p99)
	}
	_, _, df, pf := measure(streamed, true)
	addFirst := percentile(pf, 0.5) - percentile(df, 0.5)
	t.Logf("streaming, %d calls: time to first byte direct p50 %s, proxied p50 %s; added %s", streamed, percentile(df, 0.5), percentile(pf, 0.5), addFirst)
	if addFirst > first {
		t.Errorf("the proxy adds %s to the first byte of a stream; the budget is %s", addFirst, first)
	}
	summary := r.stop()
	if want := fmt.Sprintf(`captured      %d`, plain+streamed+40); !strings.Contains(summary, want) || !strings.Contains(summary, "dropped       0") || !strings.Contains(summary, "errors        0") {
		t.Errorf("not every call was captured (want %q):\n%s", want, summary[max(0, len(summary)-300):])
	}
}

func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// TC-148: with 100 streams open at once, each holding nearly a full
// capture buffer, the heap stays under in-flight times the capture cap,
// plus a fixed allowance; a stream past the cap gives its copy up at once
// (AC10.3.2).
// onceEach runs a function at most once for each key.
type onceEach struct{ seen sync.Map }

func (o *onceEach) Do(key int, f func()) {
	if _, loaded := o.seen.LoadOrStore(key, true); !loaded {
		f()
	}
}

func TestPerfMemoryUnderConcurrentStreams(t *testing.T) {
	const (
		streams  = 100
		limit    = 256 << 10 // capture.max_bytes for the test
		overhead = 16 << 20  // everything that is not a capture buffer: 100 connections on both sides, the test's own client and fake
	)
	for name, size := range map[string]int{"under the cap": 200 << 10, "over the cap": 1 << 20} {
		// Now and then a burst of a hundred connections through two
		// loopback hops loses a stream, with any reverse proxy, and then
		// fewer than a hundred are open. The measurement means nothing
		// then, so the streams are set up again; the bounds on the heap
		// are the same on every attempt.
		measure := func(t *testing.T, last bool) (measured bool) {
			r := startRecording(t, map[string]string{"LLMTAP_CAPTURE_MAX_BYTES": fmt.Sprint(limit)}, "--no-dedup")
			// A stream that sends its bulk at once and then stays open.
			bulk := "event: content_block_delta\ndata: " + strings.Repeat("x", size) + "\n\n"
			hold := make(chan struct{})
			var arrived sync.WaitGroup
			arrived.Add(streams)
			var once onceEach
			r.up.Respond(func(req fakellm.Request) *fakellm.Response {
				return &fakellm.Response{Chunks: []fakellm.Chunk{{Data: bulk}, {Data: "event: message_stop\ndata: {}\n\n", Delay: time.Hour}}}
			})
			before := heapInUse()
			c := perfClient()
			var wg sync.WaitGroup
			ctx, cancel := context.WithCancel(context.Background())
			// Whatever happens below, the streams are let go: a failed
			// assertion must not leave a hundred connections open for
			// the servers' cleanup to wait on.
			release := sync.OnceFunc(func() { close(hold); cancel(); wg.Wait() })
			defer release()
			for i := range streams {
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer once.Do(i, arrived.Done)
					body := fmt.Sprintf(`{"model":"claude-test-1","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"stream %d"}]}`, i)
					// A hundred connections opened in one burst through
					// two loopback hops now and then lose one before its
					// stream starts, with any reverse proxy. Such a stream
					// is opened again: the test is about the memory held
					// by a hundred open streams, not about the burst.
					for attempt := 1; ctx.Err() == nil; attempt++ {
						req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+r.addr+"/v1/messages", strings.NewReader(body))
						resp, err := c.Do(req)
						if err == nil {
							// Read the bulk, then wait with the stream open.
							var n int64
							if n, err = io.CopyN(io.Discard, resp.Body, int64(len(bulk))); err == nil {
								once.Do(i, arrived.Done)
								<-hold
								_ = resp.Body.Close()
								return
							}
							err = fmt.Errorf("ended early: status %d, %d bytes: %w", resp.StatusCode, n, err)
							_ = resp.Body.Close()
						}
						t.Logf("stream %d, attempt %d: %v", i, attempt, err)
						if attempt == 5 {
							return
						}
					}
				}()
			}
			arrived.Wait()
			if n := r.up.MaxInFlight(); n < streams {
				if last {
					t.Fatalf("only %d streams were open at once, want %d", n, streams)
				}
				t.Logf("only %d streams were open at once, want %d: setting them up again", n, streams)
				release()
				r.stop()
				return false
			}
			held := heapInUse()
			grew := int64(held) - int64(before)
			bound := int64(streams*limit + overhead)
			t.Logf("%s: heap grew by %.1f MiB with %d streams open (bound %.1f MiB)", name, float64(grew)/(1<<20), streams, float64(bound)/(1<<20))
			if grew > bound {
				t.Errorf("heap grew by %d bytes, over in-flight times the cap plus overhead (%d)", grew, bound)
			}
			if size > limit && grew > overhead {
				t.Errorf("streams past the cap still hold %d bytes; their copies should have been given up", grew)
			}
			release()
			r.stop()
			return true
		}
		t.Run(name, func(t *testing.T) {
			const attempts = 4
			for attempt := 1; attempt <= attempts; attempt++ {
				if measure(t, attempt == attempts) {
					return
				}
			}
		})
	}
}

// TC-149: a steady load leaves nothing behind: every request is answered
// and captured, no error is counted, and when record has stopped the
// goroutines it started are gone (AC10.3.3). The full run is 50 requests
// a second for ten minutes; the smoke run is a few seconds.
func TestPerfSoakLeavesNoGoroutines(t *testing.T) {
	duration, rate := 3*time.Second, 50
	if perfFull() {
		duration = 10 * time.Minute
		if d, err := time.ParseDuration(os.Getenv("LLMTAP_SOAK")); err == nil {
			duration = d
		}
	}
	settle := func() int {
		n := runtime.NumGoroutine()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			runtime.GC()
			if m := runtime.NumGoroutine(); m >= n {
				if time.Sleep(200 * time.Millisecond); runtime.NumGoroutine() >= m {
					return runtime.NumGoroutine()
				}
			} else {
				n = m
			}
		}
		return runtime.NumGoroutine()
	}
	before := settle()

	r := startRecording(t, nil, "--no-dedup")
	c := perfClient()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed []error
		sent   int
	)
	tick := time.NewTicker(time.Second / time.Duration(rate))
	for end := time.Now().Add(duration); time.Now().Before(end); {
		<-tick.C
		sent++
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, _, err := call(c, "http://"+r.addr, i, i%4 == 0); err != nil {
				mu.Lock()
				failed = append(failed, err)
				mu.Unlock()
			}
		}(sent)
	}
	tick.Stop()
	wg.Wait()
	if len(failed) > 0 {
		t.Errorf("%d of %d requests failed; the first: %v", len(failed), sent, failed[0])
	}
	summary := r.stop()
	if want := fmt.Sprintf("captured      %d", sent); !strings.Contains(summary, want) || !strings.Contains(summary, "dropped       0") || !strings.Contains(summary, "errors        0") {
		t.Errorf("after %d requests (want %q):\n%s", sent, want, summary[max(0, len(summary)-300):])
	}
	c.CloseIdleConnections()
	r.up.Close()
	after := settle()
	t.Logf("soak: %d requests over %s at %d a second; goroutines %d before, %d after", sent, duration, rate, before, after)
	if after > before {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		t.Errorf("%d goroutines before the soak and %d after it: something leaked\n%s", before, after, bytes.TrimSpace(buf))
	}
}
