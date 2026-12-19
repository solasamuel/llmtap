package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/capture"
	"github.com/solasamuel/llmtap/internal/config"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/proxy"
	"github.com/solasamuel/llmtap/internal/redact"
	"github.com/solasamuel/llmtap/internal/store"
)

// Canaries, each in a form the rules are meant to catch. They are
// assembled from pieces so the file holds nothing a secret scanner stops.
var canaries = map[string]string{
	"api key":        "sk-" + "ant-api03-" + "CANARY51c0de" + strings.Repeat("Xy9", 12),
	"bearer token":   "CANARYbearer0123456789abcdef",
	"cookie":         "CANARYcookie=51c0de",
	"email":          "canary-51c0de@example.com",
	"card":           "4111 1111 1111 1111",
	"ssn (key rule)": "078-05-1120",
	"order (regex)":  "ORD-51005100",
	"query string":   "CANARYquery51c0de",
	"dropped header": "CANARYheader51c0de",
}

// TC-059: traffic carrying canaries in every place a request and response
// can carry them goes through record's own proxy and capture path into the
// golden store, and none of them is in any case handed to the store, in any
// byte of the database files, or in the logs (AC4.3.2).
func TestNoCanaryReachesTheStoreOrTheLogs(t *testing.T) {
	up := fakellm.New(t)
	c := canaries
	leakyText := "Reply to " + c["email"] + " about " + c["order (regex)"] + " paid with " + c["card"] + " using " + c["api key"] + "."
	up.On("POST", "/v1/messages",
		fakellm.Response{Body: fakellm.AnthropicMessage(leakyText)},
		fakellm.Response{Chunks: fakellm.AnthropicStream(leakyText)})
	up.On("POST", "/v1/chat/completions",
		fakellm.Response{Body: fakellm.OpenAIChat(leakyText)},
		fakellm.Response{Chunks: fakellm.OpenAIStream(leakyText)})

	var logs syncBuffer
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Redact = config.Redact{
		AllowHeaders: []string{"x-trace"},
		Keys:         []string{"ssn"},
		Patterns:     []config.Pattern{{Name: "order", Regex: `ORD-\d{8}`}},
	}
	a := &app{stderr: &logs, cfg: cfg, log: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}

	// The sink is record's own: the golden store. What goes into it is also
	// kept as JSON, to check the content case by case.
	dbPath := filepath.Join(t.TempDir(), "cases.db")
	golden, err := store.OpenGolden(context.Background(), dbPath, store.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = golden.Close() }()
	save := a.storeSink(golden)
	var mu sync.Mutex
	var stored [][]byte
	sink := func(ctx context.Context, r redact.Redacted) error {
		b, err := json.Marshal(r.Case())
		if err != nil {
			return err
		}
		mu.Lock()
		stored = append(stored, b)
		mu.Unlock()
		return save(ctx, r)
	}
	upstream, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	counters := &capture.Counters{}
	pipeline, opts, err := a.newCapture(upstream, counters, sink)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(proxy.New(opts))
	defer srv.Close()

	args, _ := json.Marshal(map[string]string{"to": c["email"], "ssn": c["ssn (key rule)"], "auth": "Bearer " + c["bearer token"]})
	anthropicBody := func(stream bool) string {
		b, _ := json.Marshal(map[string]any{
			"model": "claude-test-1", "max_tokens": 64, "stream": stream,
			"system":   "Customer " + c["email"] + ", card " + c["card"] + ", key " + c["api key"],
			"metadata": map[string]string{"user_id": c["email"]},
			"messages": []any{
				map[string]any{"role": "user", "content": "Order " + c["order (regex)"] + ". Authorization: Bearer " + c["bearer token"]},
				map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "t1", "name": "send", "input": json.RawMessage(args)}}},
				map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "sent to " + c["email"]}}},
			},
		})
		return string(b)
	}
	openaiBody := func(stream bool) string {
		b, _ := json.Marshal(map[string]any{
			"model": "gpt-test-1", "stream": stream, "user": c["email"],
			"messages": []any{
				map[string]any{"role": "system", "content": "Customer " + c["email"] + ", card " + c["card"] + ", key " + c["api key"]},
				map[string]any{"role": "user", "content": "Order " + c["order (regex)"]},
				map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "c1", "type": "function", "function": map[string]string{"name": "send", "arguments": string(args)}}}},
				map[string]any{"role": "tool", "tool_call_id": "c1", "content": string(args)},
			},
		})
		return string(b)
	}
	send := func(path, body string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path+"?key="+c["query string"], strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", c["api key"])
		req.Header.Set("Authorization", "Bearer "+c["bearer token"])
		req.Header.Set("Cookie", c["cookie"])
		req.Header.Set("X-Not-Allowed", c["dropped header"])
		req.Header.Set("X-Trace", "trace for "+c["email"]) // allowed by config, still scanned
		req.Header.Set("anthropic-version", "2023-06-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d, %v", path, resp.StatusCode, err)
		}
		// The client is not redacted: it gets what the upstream sent.
		if !bytes.Contains(b, []byte("example.com")) {
			t.Errorf("%s: the client's response was altered: %s", path, b)
		}
	}
	send("/v1/messages", anthropicBody(false))
	send("/v1/messages", anthropicBody(true))
	send("/v1/chat/completions", openaiBody(false))
	send("/v1/chat/completions", openaiBody(true))

	if err := pipeline.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap := counters.Snapshot()
	if snap.Captured != 4 || len(stored) != 4 || snap.TotalErrors() != 0 || snap.TotalSkipped() != 0 {
		t.Fatalf("captured %d, stored %d, counters:\n%s\nlogs:\n%s", snap.Captured, len(stored), snap, logs.String())
	}
	// The upstream did receive the credentials: the proxy is transparent.
	if got := up.Requests()[0].Header.Get("x-api-key"); got != c["api key"] {
		t.Errorf("upstream x-api-key = %q", got)
	}

	for i, b := range stored {
		for name, canary := range canaries {
			if bytes.Contains(b, []byte(canary)) {
				t.Errorf("stored case %d holds the %s canary:\n%s", i, name, b)
			}
		}
		// Redaction leaves a trace, so an empty case cannot pass this test.
		for _, want := range []string{"[REDACTED:api_key]", "[REDACTED:email:", "[REDACTED:card:", "[REDACTED:ssn:", "[REDACTED:order:", "[REDACTED:bearer]", `"Anthropic-Version":["2023-06-01"]`, `"X-Trace":["trace for [REDACTED:email:`} {
			if !bytes.Contains(b, []byte(want)) {
				t.Errorf("stored case %d lacks %s:\n%s", i, want, b)
			}
		}
		for _, header := range []string{"X-Api-Key", "Authorization", "Cookie", "X-Not-Allowed"} {
			if bytes.Contains(b, []byte(`"`+header+`"`)) {
				t.Errorf("stored case %d holds the %s header", i, header)
			}
		}
	}
	for name, canary := range canaries {
		if strings.Contains(logs.String(), canary) {
			t.Errorf("the logs hold the %s canary:\n%s", name, logs.String())
		}
	}

	// TC-059 as written: no canary in any byte of the database, its
	// write-ahead log or its shared-memory file. Scanned twice: while the
	// store is open, when the cases are still in the log, and after it is
	// closed, when they are in the main file.
	scan := func(when string, files ...string) {
		t.Helper()
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Errorf("%s: %v", when, err)
				continue
			}
			for name, canary := range canaries {
				if bytes.Contains(b, []byte(canary)) {
					t.Errorf("%s: %s holds the %s canary", when, filepath.Base(f), name)
				}
			}
			// The scan must be of the bytes that hold the cases.
			if !strings.HasSuffix(f, "-shm") && !bytes.Contains(b, []byte("[REDACTED:email:")) {
				t.Errorf("%s: %s holds no redacted case, so scanning it proves nothing", when, filepath.Base(f))
			}
		}
	}
	scan("open", dbPath+"-wal", dbPath+"-shm")
	if err := golden.Close(); err != nil {
		t.Fatal(err)
	}
	scan("closed", dbPath)
	for _, gone := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there after the store was closed (%v)", filepath.Base(gone), err)
		}
	}
	// Free pages can keep old bytes; a store this test filled has none.
	ro, err := store.OpenGolden(context.Background(), dbPath, store.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	for id := int64(1); id <= 4; id++ {
		if _, err := ro.Case(context.Background(), id); err != nil {
			t.Errorf("case %d is not in the store: %v", id, err)
		}
	}
}

func TestStoreSinkReportsDuplicates(t *testing.T) {
	a := &app{stderr: io.Discard, cfg: config.Default(), log: slog.New(slog.DiscardHandler)}
	a.cfg.StateDir = t.TempDir()
	a.cfg.Capture.Tags = []string{"smoke"}
	golden, err := store.OpenGolden(context.Background(), filepath.Join(t.TempDir(), "cases.db"), store.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = golden.Close() }()
	up := fakellm.New(t)
	upstream, _ := url.Parse(up.URL)
	counters := &capture.Counters{}
	pipeline, opts, err := a.newCapture(upstream, counters, a.storeSink(golden))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(proxy.New(opts))
	defer srv.Close()
	// The proxy hands an exchange over once the client has had the whole
	// response, so read it all, and wait for the hand-over before closing.
	send := func(url string) int {
		t.Helper()
		resp, err := http.Post(url+"/v1/messages", "application/json", strings.NewReader(`{"model":"claude-test-1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	settled := func(c *capture.Counters, n int64) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
			if s := c.Snapshot(); s.Captured+s.Deduplicated+s.Dropped+s.TotalErrors()+s.TotalSkipped() >= n {
				return
			}
		}
		t.Fatalf("the capture path did not handle %d exchanges:\n%s", n, c.Snapshot())
	}
	for range 3 {
		send(srv.URL)
	}
	settled(counters, 3)
	if err := pipeline.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if snap := counters.Snapshot(); snap.Captured != 1 || snap.Deduplicated != 2 || snap.TotalErrors() != 0 {
		t.Fatalf("counters:\n%s", snap)
	}
	c, err := golden.Case(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if c.HitCount != 3 || len(c.Tags) != 1 || c.Tags[0] != "smoke" {
		t.Errorf("hit_count %d, tags %v", c.HitCount, c.Tags)
	}

	// A store that fails is a counted error at the store stage, not a crash.
	if err := golden.Close(); err != nil {
		t.Fatal(err)
	}
	counters = &capture.Counters{}
	pipeline, opts, err = a.newCapture(upstream, counters, a.storeSink(golden))
	if err != nil {
		t.Fatal(err)
	}
	srv2 := httptest.NewServer(proxy.New(opts))
	defer srv2.Close()
	if status := send(srv2.URL); status != http.StatusOK {
		t.Errorf("the client got %d when the store failed; capture must never affect the request", status)
	}
	settled(counters, 1)
	if err := pipeline.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if snap := counters.Snapshot(); snap.Errors[capture.StageStore] != 1 || snap.Captured != 0 {
		t.Errorf("counters after a store failure:\n%s", snap)
	}
}

func TestRecordCreatesTheSaltInTheStateDirectory(t *testing.T) {
	dir := t.TempDir() + "/state"
	a := &app{stderr: io.Discard, cfg: config.Default(), log: slog.New(slog.DiscardHandler)}
	a.cfg.StateDir = dir
	p, _, err := a.newCapture(&url.URL{Scheme: "http", Host: "127.0.0.1:1"}, &capture.Counters{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Close(context.Background())
	if salt, err := redact.LoadSalt(dir); err != nil || len(salt) != 32 {
		t.Errorf("salt: %d bytes, %v", len(salt), err)
	}
}
