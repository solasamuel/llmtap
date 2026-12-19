package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
)

// syncBuffer is a bytes.Buffer safe to read while a command is still writing.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func noEnv(string) (string, bool) { return "", false }

func envOf(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func run(t *testing.T, env func(string) (string, bool), args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb syncBuffer
	code = Run(context.Background(), args, &out, &errb, env)
	return code, out.String(), errb.String()
}

// waitListening blocks until record has logged that it is listening.
func waitListening(t *testing.T, stderr *syncBuffer) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(stderr.String(), "listening") {
		if time.Now().After(deadline) {
			t.Fatalf("record never reported listening:\n%s", stderr.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// AC1.1.1
func TestHelpListsEveryCommand(t *testing.T) {
	code, stdout, _ := run(t, noEnv, "--help")
	if code != exit.OK {
		t.Fatalf("exit = %d, want 0", code)
	}
	for _, name := range []string{"record", "replay", "cases", "prompts", "stats", "export", "import", "scan", "runs", "report", "mcp", "version"} {
		if !strings.Contains(stdout, "\n  "+name+" ") {
			t.Errorf("help does not list %q:\n%s", name, stdout)
		}
	}
}

// AC1.1.2
func TestUsageErrorsExit2WithUsageOnStderr(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"unknown flag", []string{"record", "--nope"}},
		{"unknown command", []string{"frobnicate"}},
		{"unexpected argument", []string{"version", "extra"}},
		{"replay without a store", []string{"replay"}},
		{"record without an upstream", []string{"record", "--store", "cases.db"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := run(t, noEnv, tt.args...)
			if code != exit.Usage {
				t.Fatalf("exit = %d, want 2; stderr:\n%s", code, stderr)
			}
			if stdout != "" {
				t.Errorf("stdout must be empty, got %q", stdout)
			}
			if !strings.Contains(stderr, "Usage:") {
				t.Errorf("stderr lacks usage:\n%s", stderr)
			}
		})
	}
}

func TestVersion(t *testing.T) {
	old := Version
	Version = "v9.9.9"
	t.Cleanup(func() { Version = old })
	code, stdout, _ := run(t, noEnv, "version")
	if code != exit.OK || !strings.Contains(stdout, "llmtap v9.9.9") {
		t.Fatalf("exit %d, stdout %q", code, stdout)
	}
}

func TestUnimplementedCommandIsARuntimeFailure(t *testing.T) {
	code, _, stderr := run(t, noEnv, "stats")
	if code != exit.Runtime {
		t.Fatalf("exit = %d, want 3", code)
	}
	if !strings.Contains(stderr, "not implemented") {
		t.Errorf("stderr = %q", stderr)
	}
	if strings.Contains(stderr, "Usage:") {
		t.Errorf("a runtime failure must not print usage:\n%s", stderr)
	}
}

// AC1.1.4: cancelling the root context (what SIGINT/SIGTERM do) stops record cleanly.
func TestRecordStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"record", "--upstream", "https://api.example.com", "--store", "cases.db", "--listen", "127.0.0.1:0"}, &out, &errb, noEnv)
	}()
	waitListening(t, &errb)
	cancel()
	select {
	case code := <-done:
		if code != exit.OK {
			t.Fatalf("exit = %d, want 0; stderr:\n%s", code, errb.String())
		}
	case <-time.After(time.Second):
		t.Fatal("record did not stop within 1s of cancellation")
	}
	if out.String() != "" {
		t.Errorf("stdout must be empty, got %q", out.String())
	}
	// AC1.3.3: the capture summary is printed on shutdown, on stderr.
	for _, want := range []string{"capture summary", "captured      0", "deduplicated  0", "dropped       0", "skipped       0", "errors        0"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errb.String())
		}
	}
}

// AC1.3.1: logs are structured, on stderr, and honour --log-level and --log-format.
func TestRecordLogsStructuredToStderr(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"record", "--upstream", "https://api.example.com", "--store", "cases.db", "--listen", "127.0.0.1:0", "--log-format", "json"}, &out, &errb, noEnv)
	}()
	waitListening(t, &errb)
	first := strings.SplitN(errb.String(), "\n", 2)[0]
	var line map[string]any
	if err := json.Unmarshal([]byte(first), &line); err != nil {
		t.Fatalf("first log line is not JSON: %q", first)
	}
	if line["msg"] != "listening" || line["addr"] == nil || line["upstream"] != "https://api.example.com" {
		t.Errorf("line = %v", line)
	}
	cancel()
	<-done
	if out.String() != "" {
		t.Errorf("stdout must be empty, got %q", out.String())
	}
}

func TestLogLevelFiltersRecordLogs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"record", "--upstream", "https://api.example.com", "--store", "cases.db", "--listen", "127.0.0.1:0", "--log-level", "error"}, &out, &errb, noEnv)
	}()
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done
	if strings.Contains(errb.String(), "listening") {
		t.Errorf("info log shown at --log-level error:\n%s", errb.String())
	}
	if !strings.Contains(errb.String(), "capture summary") {
		t.Errorf("the summary is a result, not a log line, and must always print:\n%s", errb.String())
	}
}

func TestRecordListenFailureIsARuntimeFailure(t *testing.T) {
	code, _, _ := run(t, noEnv, "record", "--upstream", "https://api.example.com", "--store", "cases.db", "--listen", "256.0.0.1:1")
	if code != exit.Runtime {
		t.Fatalf("exit = %d, want 3", code)
	}
}

// F1.2: the CLI resolves flags, environment and file through one config.
func TestPrintConfigShowsPrecedence(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/llmtap.yaml"
	if err := os.WriteFile(file, []byte("listen: 127.0.0.1:1111\nstore: file.db\nupstream: https://file.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := envOf(map[string]string{"LLMTAP_LISTEN": "127.0.0.1:2222", "LLMTAP_STORE": "env.db", "OPENAI_API_KEY": "sk-canary"})
	code, stdout, stderr := run(t, env, "record", "--config", file, "--listen", "127.0.0.1:3333", "--print-config")
	if code != exit.OK {
		t.Fatalf("exit = %d; stderr:\n%s", code, stderr)
	}
	for _, want := range []string{"listen: 127.0.0.1:3333", "store: env.db", "upstream: https://file.example.com", "openai: set"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("--print-config lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout+stderr, "canary") {
		t.Error("--print-config leaks an API key")
	}
}

func TestInvalidConfigExits2BeforeAnyWork(t *testing.T) {
	code, stdout, stderr := run(t, noEnv, "record", "--upstream", "ftp://example.com", "--store", "cases.db", "--listen", "127.0.0.1:0")
	if code != exit.Usage {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr, "upstream") || strings.Contains(stderr, "listening") {
		t.Errorf("stderr = %q", stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q", stdout)
	}
}

func TestStoreAndUpstreamMayComeFromEnvironment(t *testing.T) {
	env := envOf(map[string]string{"LLMTAP_STORE": "cases.db"})
	// The store named in the environment is the one replay looks for: the
	// complaint is that it is not there, not that none was named.
	code, _, stderr := run(t, env, "replay", "--baseline")
	if code == exit.OK || strings.Contains(stderr, "--store is required") || !strings.Contains(stderr, "cases.db") {
		t.Fatalf("replay with LLMTAP_STORE: exit = %d, stderr = %q", code, stderr)
	}
}

func TestAPIKeyFlagIsRejected(t *testing.T) {
	code, _, stderr := run(t, noEnv, "replay", "--store", "cases.db", "--anthropic-api-key", "sk-ant-canary")
	if code != exit.Usage {
		t.Fatalf("exit = %d, want 2", code)
	}
	if strings.Contains(stderr, "canary") {
		t.Errorf("stderr echoes the key: %q", stderr)
	}
}

func TestVersionIgnoresBrokenConfig(t *testing.T) {
	code, _, _ := run(t, envOf(map[string]string{"LLMTAP_LISTEN": "nonsense"}), "version")
	if code != exit.OK {
		t.Fatalf("exit = %d, want 0", code)
	}
}

// listeningAddr returns the address from record's JSON "listening" log line.
func listeningAddr(t *testing.T, stderr string) string {
	t.Helper()
	for _, line := range strings.Split(stderr, "\n") {
		var entry struct{ Msg, Addr string }
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Msg == "listening" {
			return entry.Addr
		}
	}
	t.Fatalf("no listening line in:\n%s", stderr)
	return ""
}

// AC1.1.4 regression: HTTP clients pre-dial connections they have not used
// yet. net/http's Shutdown waits 5s for such connections, which made record
// take over 5s to exit on SIGTERM. A connection that has sent no request
// carries no in-flight work and must not delay shutdown.
func TestRecordShutdownIsNotDelayedByUnusedConnections(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"record", "--upstream", "https://api.example.com", "--store", "cases.db", "--listen", "127.0.0.1:0", "--log-format", "json"}, &out, &errb, noEnv)
	}()
	waitListening(t, &errb)

	conn, err := net.Dial("tcp", listeningAddr(t, errb.String()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	time.Sleep(50 * time.Millisecond) // let the server accept it

	cancel()
	select {
	case code := <-done:
		if code != exit.OK {
			t.Fatalf("exit = %d, want 0; stderr:\n%s", code, errb.String())
		}
	case <-time.After(time.Second):
		t.Fatal("record did not stop within 1s while a client held an unused connection")
	}
}

// TC-015: binding beyond loopback is allowed but warned about (AC2.1.3).
// The loopback default itself is asserted in internal/config.
func TestNonLoopbackListenWarns(t *testing.T) {
	for listen, wantWarning := range map[string]bool{"127.0.0.1:0": false, "localhost:0": false, "0.0.0.0:0": true, ":0": true} {
		ctx, cancel := context.WithCancel(context.Background())
		var out, errb syncBuffer
		done := make(chan int, 1)
		go func() {
			done <- Run(ctx, []string{"record", "--upstream", "https://api.example.com", "--store", "cases.db", "--listen", listen}, &out, &errb, noEnv)
		}()
		waitListening(t, &errb)
		cancel()
		<-done
		if got := strings.Contains(errb.String(), "not a loopback address"); got != wantWarning {
			t.Errorf("--listen %s: warning shown = %v, want %v\n%s", listen, got, wantWarning, errb.String())
		}
	}
}

// --no-dedup and --tag are the flag layer of capture.dedup and capture.tags.
func TestNoDedupAndTagFlags(t *testing.T) {
	code, stdout, stderr := run(t, noEnv, "record", "--upstream", "https://api.example.com", "--store", "cases.db", "--print-config")
	if code != exit.OK || !strings.Contains(stdout, "dedup: true") || !strings.Contains(stdout, "tags: []") {
		t.Fatalf("defaults: exit %d\n%s%s", code, stdout, stderr)
	}
	code, stdout, stderr = run(t, noEnv, "record", "--upstream", "https://api.example.com", "--store", "cases.db", "--no-dedup", "--tag", "smoke,billing", "--print-config")
	if code != exit.OK || !strings.Contains(stdout, "dedup: false") || !strings.Contains(stdout, "- smoke") || !strings.Contains(stdout, "- billing") {
		t.Fatalf("flags: exit %d\n%s%s", code, stdout, stderr)
	}
	code, stdout, _ = run(t, envOf(map[string]string{"LLMTAP_CAPTURE_DEDUP": "false", "LLMTAP_CAPTURE_TAGS": "nightly"}), "record", "--upstream", "https://api.example.com", "--store", "cases.db", "--print-config")
	if code != exit.OK || !strings.Contains(stdout, "dedup: false") || !strings.Contains(stdout, "- nightly") {
		t.Fatalf("environment: exit %d\n%s", code, stdout)
	}
	// A tag the store would refuse is refused before any work starts.
	code, _, stderr = run(t, noEnv, "record", "--upstream", "https://api.example.com", "--store", "cases.db", "--tag", "two words")
	if code != exit.Usage || !strings.Contains(stderr, "capture.tags") || strings.Contains(stderr, "listening") {
		t.Fatalf("a bad tag: exit %d\n%s", code, stderr)
	}
}

// A --store that is not a golden store is a usage error, found before the
// proxy starts listening, and the file is left alone.
func TestRecordRefusesAStoreThatIsNotOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	if err := os.WriteFile(path, []byte(strings.Repeat("just some notes\n", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := run(t, noEnv, "record", "--upstream", "https://api.example.com", "--store", path, "--listen", "127.0.0.1:0")
	if code != exit.Usage || !strings.Contains(stderr, "notes.db") || strings.Contains(stderr, "listening") {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if b, _ := os.ReadFile(path); !strings.HasPrefix(string(b), "just some notes") {
		t.Error("the file was changed")
	}
}
