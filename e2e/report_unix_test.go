//go:build !windows

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/fakellm"
)

// runIn runs the built binary in dir, with an empty environment, and
// waits for it.
func runIn(t *testing.T, dir string, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env = dir, []string{}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	_ = cmd.Run()
	if cmd.ProcessState == nil {
		t.Fatalf("llmtap %v did not run", args)
	}
	return result{cmd.ProcessState.ExitCode(), out.String(), errb.String()}
}

// TC-100, TC-122 to TC-124 end to end: a judged replay with a regression
// exits 1 and writes its report files; `llmtap report` then renders the
// same report from the stores, twice, without a request, and applies the
// gate it is given.
func TestReportOfAPastRun(t *testing.T) {
	dir := recordedStore(t, 6)
	up := fakellm.New(t)
	judgeAware(up, "question 4")
	key := []string{"ANTHROPIC_API_KEY=" + e2eKey}
	p := startReplay(t, dir, up, key, "--model", "claude-opus-5-5", "--judge",
		"--report-json", "r.json", "--report-junit", "r.xml", "--report-md", "r.md")
	if code := p.wait(t); code != 1 {
		t.Fatalf("exit %d, want 1\n%s\n%s", code, p.stdout.String(), p.stderr.String())
	}
	first := p.stdout.String()
	if !strings.Contains(first, "Gate: failed, exit 1: 1 of 6 judged cases regressed") || strings.Contains(first, "\x1b") {
		t.Errorf("report:\n%s", first)
	}
	sent := len(up.Requests())

	// No API key and no upstream: a report needs neither.
	for range 2 {
		again := runIn(t, dir, "report", "--store", "cases.db")
		if again.code != 1 || again.stdout != first {
			t.Errorf("report: exit %d, and it differs from what replay printed:\n%s\n%s", again.code, again.stdout, again.stderr)
		}
	}
	if got := runIn(t, dir, "report", "--store", "cases.db", "--fail-on", "none"); got.code != 0 || !strings.Contains(got.stdout, "Gate: passed") {
		t.Errorf("report --fail-on none: exit %d\n%s", got.code, got.stdout)
	}
	if n := len(up.Requests()); n != sent {
		t.Errorf("report sent %d requests", n-sent)
	}

	var rep struct {
		SchemaVersion int `json:"schema_version"`
		Counts        struct{ Cases, Regressed, Equivalent int }
		Gate          struct{ Exit int }
	}
	data, err := os.ReadFile(filepath.Join(dir, "r.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &rep); err != nil || rep.SchemaVersion != 1 || rep.Counts.Cases != 6 || rep.Counts.Regressed != 1 || rep.Counts.Equivalent != 5 || rep.Gate.Exit != 1 {
		t.Errorf("JSON report: %v, %+v", err, rep)
	}
	var junit struct {
		Suite struct {
			Tests    int `xml:"tests,attr"`
			Failures int `xml:"failures,attr"`
		} `xml:"testsuite"`
	}
	if data, err = os.ReadFile(filepath.Join(dir, "r.xml")); err != nil {
		t.Fatal(err)
	}
	if err := xml.Unmarshal(data, &junit); err != nil || junit.Suite.Tests != 6 || junit.Suite.Failures != 1 {
		t.Errorf("JUnit report: %v, %+v", err, junit)
	}
	if data, err = os.ReadFile(filepath.Join(dir, "r.md")); err != nil || !strings.Contains(string(data), "1 regressed of 6 judged") {
		t.Errorf("Markdown report: %v\n%s", err, data)
	}
}

// TC-127 and TC-128: errors alone exit 3 with the errors listed; a replay
// without a judge exits 0 and says that nothing was judged (AC8.3.3,
// AC8.3.4).
func TestGateExitCodes(t *testing.T) {
	dir := recordedStore(t, 4)
	key := []string{"ANTHROPIC_API_KEY=" + e2eKey}

	up := fakellm.New(t)
	up.Respond(func(req fakellm.Request) *fakellm.Response {
		body := string(req.Body)
		switch {
		case strings.Contains(body, `"output_config"`):
			return &fakellm.Response{Body: fakellm.AnthropicMessage(`{"outcome":"equivalent","score":0.95,"reason":"Same meaning."}`)}
		case strings.Contains(body, "question 2") || strings.Contains(body, "question 3"):
			return &fakellm.Response{Status: 400, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"not today"}}`)}
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage("A new answer.")}
	})
	p := startReplay(t, dir, up, key, "--model", "claude-opus-5-5", "--judge")
	if code := p.wait(t); code != 3 {
		t.Fatalf("errors only: exit %d, want 3\n%s\n%s", code, p.stdout.String(), p.stderr.String())
	}
	for _, want := range []string{"2 failed", "Failed cases:", "not today", "Gate: failed, exit 3: 2 of 4 cases could not be replayed"} {
		if !strings.Contains(p.stdout.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, p.stdout.String())
		}
	}
	p = startReplay(t, dir, up, key, "--model", "claude-opus-5-5", "--judge", "--max-errors", "2")
	if code := p.wait(t); code != 0 {
		t.Errorf("--max-errors 2: exit %d\n%s", code, p.stdout.String())
	}

	p = startReplay(t, dir, fakellm.New(t), key, "--model", "claude-opus-5-5")
	if code := p.wait(t); code != 0 || !strings.Contains(p.stdout.String(), "Not judged") || !strings.Contains(p.stdout.String(), "Gate: not applied") {
		t.Errorf("no judge: exit %d\n%s", code, p.stdout.String())
	}
}

// TC-131: stats as JSON, and against a run.
func TestStats(t *testing.T) {
	dir := recordedStore(t, 3)
	got := runIn(t, dir, "stats", "--store", "cases.db", "--json")
	var out struct {
		Models []struct {
			Model string `json:"model"`
			Cases int    `json:"cases"`
		} `json:"models"`
		Total struct {
			Cases int `json:"cases"`
		} `json:"total"`
	}
	if err := json.Unmarshal([]byte(got.stdout), &out); got.code != 0 || err != nil || len(out.Models) != 1 || out.Models[0].Cases != 3 || out.Total.Cases != 3 {
		t.Fatalf("stats --json: exit %d, %v\n%s\n%s", got.code, err, got.stdout, got.stderr)
	}

	p := startReplay(t, dir, fakellm.New(t), []string{"ANTHROPIC_API_KEY=" + e2eKey}, "--model", "claude-opus-5-5")
	if code := p.wait(t); code != 0 {
		t.Fatalf("replay: exit %d\n%s", code, p.stderr.String())
	}
	run, _ := stored(t, dir)
	got = runIn(t, dir, "stats", "--store", "cases.db", "--run", run.ID)
	for _, want := range []string{run.ID, "3 of 3 cases compared", "CAPTURED", "REPLAYED", out.Models[0].Model + " → claude-opus-5-5"} {
		if !strings.Contains(got.stdout, want) {
			t.Errorf("stats --run lacks %q:\n%s\n%s", want, got.stdout, got.stderr)
		}
	}
}
