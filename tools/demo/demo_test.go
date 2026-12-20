package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TC-143: the demo captures traffic, replays it with a changed prompt and
// catches the regression, offline, with no API key, in under 30 seconds
// (AC10.1.2).
func TestDemoCatchesTheRegression(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the demo stops record with an interrupt signal")
	}
	bin := filepath.Join(t.TempDir(), "llmtap")
	if out, err := exec.Command("go", "build", "-o", bin, "../..").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	// No key of the user's may be needed, or used.
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	dir := t.TempDir()
	var out bytes.Buffer
	start := time.Now()
	err := run(&out, bin, dir)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("the demo failed: %v\n%s", err, out.String())
	}
	if took > 30*time.Second {
		t.Errorf("the demo took %s, want under 30s", took)
	}
	text := out.String()
	for _, want := range []string{
		"$ llmtap record", "$ llmtap cases", "$ llmtap replay",
		"8 cases", // captured
		"2 regressed",
		"30-day",                     // the judge's reason names what was lost
		"exit status 1",              // the gate
		"[REDACTED:email:",           // redaction is shown
		"llmtap report",              // where to go next
		"No API key was used",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the output lacks %q", want)
		}
	}
	if strings.Contains(text, "dana.reyes@example.com") {
		t.Error("the customer's address is printed unredacted")
	}
	if t.Failed() {
		t.Logf("output:\n%s", text)
	}
	// What the demo leaves is a store to explore, and the two prompts.
	for _, name := range []string{"cases.db", "prompts/support-v1.md", "prompts/support-v2.md", ".llmtap/runs.db"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s was not left in the demo directory: %v", name, err)
		}
	}
}
