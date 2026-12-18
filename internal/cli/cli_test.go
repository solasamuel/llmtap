package cli

import (
	"bytes"
	"context"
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

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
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
	waitFor(t, "record to listen", func() bool { return strings.Contains(errb.String(), "listening") })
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
}

func TestRecordListenFailureIsARuntimeFailure(t *testing.T) {
	code, _, _ := run(t, noEnv, "record", "--upstream", "https://api.example.com", "--store", "cases.db", "--listen", "256.0.0.1:1")
	if code != exit.Runtime {
		t.Fatalf("exit = %d, want 3", code)
	}
}
