//go:build !windows

package e2e

import (
	"bytes"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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
	cmd            *exec.Cmd
	stdout, stderr *lockedBuffer
}

// startRecord starts `llmtap record` and returns once it reports that it is listening.
func startRecord(t *testing.T, extra ...string) *recorder {
	t.Helper()
	args := append([]string{"record", "--upstream", "https://api.example.com", "--store", "cases.db", "--listen", "127.0.0.1:0"}, extra...)
	r := &recorder{cmd: exec.Command(bin, args...), stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}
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
		})
	}
}
