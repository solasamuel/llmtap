package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
		"30-day",           // the judge's reason names what was lost
		"exit status 1",    // the gate
		"[REDACTED:email:", // redaction is shown
		"llmtap report",    // where to go next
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

var runID = regexp.MustCompile(`\b\d{8}T\d{6}Z-[0-9a-f]{6}\b`)

// TC-275: the local regression demo runs the walk-through of
// docs/local-regression.md offline against a fake llama-server, with no
// API key, in under a minute: a capture summary, a noise floor, a model
// swap replayed and then judged as a second step, and a prompt change
// gated on one agent's cases. Every command it shows is in the document
// as written (AC15.4.1, AC15.4.2).
func TestLocalDemoFollowsTheRecipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the demo stops record with an interrupt signal")
	}
	bin := filepath.Join(t.TempDir(), "llmtap")
	if out, err := exec.Command("go", "build", "-o", bin, "../..").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	dir := t.TempDir()
	var out bytes.Buffer
	start := time.Now()
	err := runLocal(&out, bin, dir)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("the demo failed: %v\n%s", err, out.String())
	}
	if took > time.Minute {
		t.Errorf("the demo took %s, want under a minute", took)
	}
	text := out.String()
	for _, want := range []string{
		"captured      9",       // the capture summary
		"Noise floor: 0%",       // measured before anything is changed
		"--expect-served",       // the model swap
		"$ llmtap judge ",       // judged as a second step
		"$ llmtap stats --run ", // speed beside the verdicts
		"--filter agent=planner",
		"1 regressed",
		"exit status 1", // the one-agent gate
		"egress=local",  // the vault's cases are private
		"No API key was used",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the output lacks %q", want)
		}
	}

	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "local-regression.md"))
	if err != nil {
		t.Fatal(err)
	}
	recipe := string(doc)
	commands := 0
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "$ llmtap ") {
			continue
		}
		commands++
		written := runID.ReplaceAllString(strings.TrimPrefix(line, "$ "), "RUN_ID")
		if !strings.Contains(recipe, written) {
			t.Errorf("the demo runs a command that is not in docs/local-regression.md as written: %s", written)
		}
	}
	if commands < 7 {
		t.Errorf("the demo shows %d llmtap commands, want the whole walk-through", commands)
	}
	for _, want := range []string{"make demo-local", "--tag week-", "judge-check", "private: true", "--max-duration"} {
		if !strings.Contains(recipe, want) {
			t.Errorf("docs/local-regression.md lacks %q", want)
		}
	}
	makefile, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil || !strings.Contains(string(makefile), "\ndemo-local:") {
		t.Errorf("the Makefile has no demo-local target (%v)", err)
	}
	if t.Failed() {
		t.Logf("output:\n%s", text)
	}
}
