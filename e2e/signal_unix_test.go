//go:build !windows

package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/fakellm"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type recorder struct {
	upstream       *fakellm.Server
	cmd            *exec.Cmd
	stdout, stderr *lockedBuffer
}

// startRecord starts `llmtap record` and returns once it reports that it is listening.
func startRecord(t *testing.T, extra ...string) *recorder {
	t.Helper()
	up := fakellm.New(t)
	args := append([]string{"record", "--upstream", up.URL, "--store", "cases.db", "--listen", "127.0.0.1:0"}, extra...)
	r := &recorder{upstream: up, cmd: exec.Command(bin, args...), stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}
	r.cmd.Dir = t.TempDir()
	r.cmd.Env = []string{}
	r.cmd.Stdout, r.cmd.Stderr = r.stdout, r.stderr
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.cmd.Process.Kill() })
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.stderr.String(), "listening") {
		if time.Now().After(deadline) {
			t.Fatalf("record never reported listening; stderr:\n%s", r.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	return r
}

// stop sends sig and returns the exit code and how long the process took to exit.
func (r *recorder) stop(t *testing.T, sig syscall.Signal) (int, time.Duration) {
	t.Helper()
	start := time.Now()
	if err := r.cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = r.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("record did not exit within 5s of the signal")
	}
	return r.cmd.ProcessState.ExitCode(), time.Since(start)
}

// TC-004
func TestSignalsStopRecordCleanly(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			r := startRecord(t)
			code, took := r.stop(t, sig)
			if code != 0 {
				t.Fatalf("exit = %d, want 0; stderr:\n%s", code, r.stderr.String())
			}
			if took > time.Second {
				t.Errorf("took %v to exit, want under 1s", took)
			}
			if !strings.Contains(r.stderr.String(), "capture summary") {
				t.Errorf("no capture summary on stderr:\n%s", r.stderr.String())
			}
		})
	}
}

// addr returns the address record reported it is listening on.
func (r *recorder) addr(t *testing.T) string {
	t.Helper()
	for _, line := range strings.Split(r.stderr.String(), "\n") {
		var entry struct{ Msg, Addr string }
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Msg == "listening" {
			return entry.Addr
		}
	}
	t.Fatalf("no listening line in stderr:\n%s", r.stderr.String())
	return ""
}

const canary = "CANARY-51c0de"

// sendCanaryRequests sends n requests carrying the canary in a header, the
// query string and the body.
func sendCanaryRequests(t *testing.T, addr string, n int) {
	t.Helper()
	for range n {
		req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/messages?key="+canary,
			strings.NewReader(`{"messages":[{"role":"user","content":"`+canary+`"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-api-key", "sk-ant-"+canary)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
}

// TC-009: stdout stays empty during record; everything goes to stderr.
func TestStdoutStaysEmptyDuringRecord(t *testing.T) {
	r := startRecord(t, "--log-format", "json")
	sendCanaryRequests(t, r.addr(t), 3)
	if code, _ := r.stop(t, syscall.SIGTERM); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if out := r.stdout.String(); out != "" {
		t.Errorf("stdout = %q, want empty", out)
	}
	if !strings.Contains(r.stderr.String(), "capture summary") {
		t.Errorf("summary missing from stderr:\n%s", r.stderr.String())
	}
}

// TC-008 (lifecycle part): at debug level, request logs carry no header
// value, query string or body. The proxy-path half of TC-008 arrives with E2.
func TestDebugLogsCarryNoCanary(t *testing.T) {
	r := startRecord(t, "--log-format", "json", "--log-level", "debug")
	sendCanaryRequests(t, r.addr(t), 3)
	r.stop(t, syscall.SIGTERM)
	logs := r.stderr.String()
	if strings.Contains(logs, canary) {
		t.Fatalf("stderr leaks the canary:\n%s", logs)
	}
	if n := strings.Count(logs, `"msg":"request"`); n != 3 {
		t.Errorf("want 3 request log lines at debug level, got %d:\n%s", n, logs)
	}
}

// TC-025: SIGTERM lets in-flight work finish and drains the capture queue (AC2.3.3).
func TestSigtermDrainsTheCaptureQueue(t *testing.T) {
	r := startRecord(t, "--log-format", "json")
	addr := r.addr(t)
	client := &http.Client{Timeout: 5 * time.Second}
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Post("http://"+addr+"/v1/messages", "application/json", strings.NewReader(`{"model":"m","messages":[]}`))
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()
	if code, _ := r.stop(t, syscall.SIGTERM); code != 0 {
		t.Fatalf("exit = %d; stderr:\n%s", code, r.stderr.String())
	}
	if !strings.Contains(r.stderr.String(), "captured      50\n") {
		t.Fatalf("summary should report all 50 exchanges:\n%s", r.stderr.String())
	}
}

// End to end over the whole capture path: streamed and plain responses are
// captured, an error response and a non-generation endpoint are skipped, and
// the summary says so by reason (AC1.3.3, AC2.5.1, AC2.5.3).
func TestSummaryCountsCapturedAndSkippedByReason(t *testing.T) {
	r := startRecord(t, "--log-format", "json")
	r.upstream.On("POST", "/v1/chat/completions", fakellm.Response{Status: 429, Body: []byte(`{"error":{"type":"rate_limit"}}`)})
	base := "http://" + r.addr(t)
	client := &http.Client{Timeout: 5 * time.Second}
	send := func(method, path, body string) string {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-api-key", "sk-ant-"+canary)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if got := send("POST", "/v1/messages", `{"model":"m","messages":[]}`); !strings.Contains(got, "Hello from fakellm.") {
		t.Errorf("plain response = %q", got)
	}
	if got := send("POST", "/v1/messages", `{"model":"m","stream":true,"messages":[]}`); !strings.Contains(got, "event: message_stop") {
		t.Errorf("streamed response = %q", got)
	}
	send("POST", "/v1/chat/completions", `{"model":"m"}`)
	send("GET", "/v1/models", "")

	if code, _ := r.stop(t, syscall.SIGTERM); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	logs := r.stderr.String()
	for _, want := range []string{"captured      2\n", "skipped       2 (status 1, endpoint 1)\n", "errors        0\n", "dropped       0\n"} {
		if !strings.Contains(logs, want) {
			t.Errorf("summary lacks %q:\n%s", strings.TrimSpace(want), logs)
		}
	}
	if strings.Contains(logs, canary) {
		t.Error("stderr leaks the API key")
	}
}

// post sends one request through the proxy and returns the status and body.
func post(t *testing.T, addr, path, body string) (int, string) {
	t.Helper()
	resp, err := http.Post("http://"+addr+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// TC-038: what an adapter cannot represent is a counted skip, a malformed
// request is a counted error, and in every case the client gets the
// upstream's response (AC3.1.3).
func TestRecordNormalisesAndCountsWhatItCannot(t *testing.T) {
	r := startRecord(t, "--log-format", "json")
	r.upstream.On("POST", "/v1/embeddings", fakellm.Response{Body: []byte(`{"object":"list","data":[]}`)})
	addr := r.addr(t)

	for name, req := range map[string][2]string{
		"anthropic":            {"/v1/messages", `{"model":"claude-test-1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		"openai stream":        {"/v1/chat/completions", `{"model":"gpt-test-1","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		"no adapter":           {"/v1/embeddings", `{"model":"embed-1","input":"hi"}`},
		"several choices":      {"/v1/chat/completions", `{"model":"gpt-test-1","n":3,"messages":[{"role":"user","content":"hi"}]}`},
		"request has no model": {"/v1/messages", `{"messages":[{"role":"user","content":"hi"}]}`},
	} {
		if status, body := post(t, addr, req[0], req[1]); status != http.StatusOK || body == "" {
			t.Errorf("%s: client got %d %q, want the upstream's 200 response", name, status, body)
		}
	}
	if code, _ := r.stop(t, syscall.SIGTERM); code != 0 {
		t.Fatalf("exit = %d; stderr:\n%s", code, r.stderr.String())
	}
	summary := r.stderr.String()
	for _, want := range []string{"captured      2", "skipped       2", "endpoint 1", "unsupported 1", "errors        1", "normalise 1"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}
}

// The redaction salt lives in a state directory beside the project, with a
// .gitignore that keeps everything in it out of version control (AC4.2.3).
func TestRecordKeepsItsSaltInAnIgnoredStateDirectory(t *testing.T) {
	r := startRecord(t)
	if code, _ := r.stop(t, syscall.SIGTERM); code != 0 {
		t.Fatalf("exit = %d; stderr:\n%s", code, r.stderr.String())
	}
	salt, err := os.ReadFile(filepath.Join(r.cmd.Dir, ".llmtap", "salt"))
	if err != nil || len(strings.TrimSpace(string(salt))) != 64 {
		t.Errorf("salt = %d bytes, %v; want 64 hex characters", len(salt), err)
	}
	if ignore, err := os.ReadFile(filepath.Join(r.cmd.Dir, ".llmtap", ".gitignore")); err != nil || string(ignore) != "*\n" {
		t.Errorf(".gitignore = %q, %v", ignore, err)
	}
	if strings.Contains(r.stderr.String(), strings.TrimSpace(string(salt))) {
		t.Error("the salt was logged")
	}

	// --state-dir moves it.
	elsewhere := filepath.Join(t.TempDir(), "state")
	r = startRecord(t, "--state-dir", elsewhere)
	if code, _ := r.stop(t, syscall.SIGTERM); code != 0 {
		t.Fatalf("exit = %d; stderr:\n%s", code, r.stderr.String())
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "salt")); err != nil {
		t.Errorf("no salt under --state-dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.cmd.Dir, ".llmtap")); err == nil {
		t.Error("the default state directory was created although --state-dir was given")
	}
}
