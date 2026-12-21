// Package e2e runs the built llmtap binary as a subprocess and asserts on
// stdout, stderr and exit code.
package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var bin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "llmtap-e2e")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	bin = filepath.Join(dir, "llmtap")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, "..")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building llmtap: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

type result struct {
	code           int
	stdout, stderr string
}

// llmtap runs the binary to completion in an empty directory with a clean environment.
func llmtap(t *testing.T, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("running llmtap %v: %v", args, err)
	}
	return result{cmd.ProcessState.ExitCode(), out.String(), errb.String()}
}

// TC-002
func TestHelpListsEveryCommand(t *testing.T) {
	r := llmtap(t, "--help")
	if r.code != 0 {
		t.Fatalf("exit = %d, want 0", r.code)
	}
	for _, name := range []string{"record", "replay", "cases", "prompts", "stats", "export", "import", "scan", "runs", "report", "mcp", "version"} {
		if !strings.Contains(r.stdout, "\n  "+name+" ") {
			t.Errorf("help does not list %q", name)
		}
	}
}

// TC-003
func TestUnknownFlagAndMissingStoreExit2(t *testing.T) {
	for _, args := range [][]string{{"record", "--nope"}, {"replay"}} {
		r := llmtap(t, args...)
		if r.code != 2 {
			t.Errorf("%v: exit = %d, want 2", args, r.code)
		}
		if r.stdout != "" {
			t.Errorf("%v: stdout must be empty, got %q", args, r.stdout)
		}
		if !strings.Contains(r.stderr, "Usage:") {
			t.Errorf("%v: stderr lacks usage:\n%s", args, r.stderr)
		}
	}
}
