//go:build !windows

package e2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/store"
)

// Assembled from pieces so the file holds nothing a secret scanner stops.
var e2eKey = "sk-" + "ant-api03-" + strings.Repeat("E2eK3y00", 6)

// recordedStore records n different cases through `llmtap record` and
// returns the directory that holds cases.db and the state directory.
func recordedStore(t *testing.T, n int) string {
	t.Helper()
	r := startRecord(t, "--log-format", "json")
	addr := r.addr(t)
	for i := range n {
		body := fmt.Sprintf(`{"model":"claude-test-1","max_tokens":16,"system":"Be brief.","messages":[{"role":"user","content":"question %d"}]}`, i+1)
		if status, _ := post(t, addr, "/v1/messages", body); status != http.StatusOK {
			t.Fatalf("recording case %d: status %d", i+1, status)
		}
	}
	if code, _ := r.stop(t, syscall.SIGTERM); code != 0 {
		t.Fatalf("record exited %d:\n%s", code, r.stderr.String())
	}
	return r.cmd.Dir
}

type replayProc struct {
	cmd            *exec.Cmd
	stdout, stderr *lockedBuffer
}

// startReplay starts `llmtap replay` in dir against a fake provider.
func startReplay(t *testing.T, dir string, up *fakellm.Server, env []string, args ...string) *replayProc {
	t.Helper()
	p := &replayProc{stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}
	p.cmd = exec.Command(bin, append([]string{"replay", "--store", "cases.db", "--replay-upstream", up.URL}, args...)...)
	p.cmd.Dir, p.cmd.Env = dir, env
	p.cmd.Stdout, p.cmd.Stderr = p.stdout, p.stderr
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.cmd.Process.Kill() })
	return p
}

func (p *replayProc) wait(t *testing.T) int {
	t.Helper()
	done := make(chan struct{})
	go func() { _ = p.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("replay did not exit\n%s\n%s", p.stdout.String(), p.stderr.String())
	}
	return p.cmd.ProcessState.ExitCode()
}

func sum(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

// stored returns the only run in dir's run store, with its results.
func stored(t *testing.T, dir string) (store.Run, []store.Result) {
	t.Helper()
	rs, err := store.OpenRuns(context.Background(), filepath.Join(dir, ".llmtap", "runs.db"), store.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rs.Close() }()
	list, err := rs.Runs(context.Background(), 0)
	if err != nil || len(list) != 1 {
		t.Fatalf("%d runs in the store, want 1 (%v)", len(list), err)
	}
	results, err := rs.Results(context.Background(), list[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return list[0], results
}

// hangOn makes the fake answer at once until request number n arrives,
// which hangs; the returned channel is closed when it does.
func hangOn(up *fakellm.Server, n int32) <-chan struct{} {
	var served atomic.Int32
	reached := make(chan struct{})
	up.Respond(func(fakellm.Request) *fakellm.Response {
		if served.Add(1) == n {
			close(reached)
			return &fakellm.Response{Delay: 30 * time.Second, Body: fakellm.AnthropicMessage("too late")}
		}
		return nil
	})
	return reached
}

// TC-083, TC-084 and TC-091, through the binary: each is refused with
// exit 2 before a single request leaves.
func TestReplayRefusalsSendNothing(t *testing.T) {
	dir := recordedStore(t, 3)
	// One more case with a different prompt, so a --prompt is ambiguous.
	// (recordedStore's cases share one.) It is added by a second recording
	// into the same store.
	up := fakellm.New(t)
	rec := exec.Command(bin, "record", "--upstream", up.URL, "--store", "cases.db", "--listen", "127.0.0.1:0", "--log-format", "json")
	rec.Dir, rec.Env = dir, []string{}
	r := &recorder{upstream: up, cmd: rec, stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}
	rec.Stdout, rec.Stderr = r.stdout, r.stderr
	if err := rec.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.stderr.String(), `"listening"`) {
		if time.Now().After(deadline) {
			t.Fatalf("record did not start:\n%s", r.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status, _ := post(t, r.addr(t), "/v1/messages", `{"model":"claude-test-1","max_tokens":16,"system":"Answer at length.","messages":[{"role":"user","content":"another"}]}`); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	if code, _ := r.stop(t, syscall.SIGTERM); code != 0 {
		t.Fatalf("record exited %d", code)
	}
	if err := os.WriteFile(filepath.Join(dir, "prompt.txt"), []byte("You are terse."), 0o600); err != nil {
		t.Fatal(err)
	}

	provider := fakellm.New(t)
	key := []string{"ANTHROPIC_API_KEY=" + e2eKey}
	for name, tt := range map[string]struct {
		env  []string
		args []string
		want []string
	}{
		"TC-083 ambiguous prompt": {key, []string{"--prompt", "prompt.txt"}, []string{"2 different system prompts", "--prompt-id"}},
		"TC-084 no override":      {key, nil, []string{"--baseline", "--model"}},
		"TC-091 missing key":      {nil, []string{"--baseline"}, []string{"ant auth login", "ANTHROPIC_API_KEY"}},
	} {
		p := startReplay(t, dir, provider, tt.env, tt.args...)
		if code := p.wait(t); code != 2 {
			t.Errorf("%s: exit %d, want 2\n%s", name, code, p.stderr.String())
		}
		for _, want := range tt.want {
			if !strings.Contains(p.stderr.String(), want) {
				t.Errorf("%s: stderr lacks %q:\n%s", name, want, p.stderr.String())
			}
		}
		if p.stdout.String() != "" {
			t.Errorf("%s: stdout: %q", name, p.stdout.String())
		}
	}
	if n := len(provider.Requests()); n != 0 {
		t.Errorf("%d requests reached the provider", n)
	}
	if _, err := os.Stat(filepath.Join(dir, ".llmtap", "runs.db")); !os.IsNotExist(err) {
		t.Errorf("a run store was created by commands that were refused (%v)", err)
	}
}

// TC-089: SIGINT stops a replay cleanly. The 10 results that had arrived
// are in the run store, the run is marked incomplete, and the exit code
// is 3 (AC6.2.3). TC-079 rides along: the golden store is byte for byte
// what it was.
func TestSigintSavesPartialResults(t *testing.T) {
	dir := recordedStore(t, 30)
	before := sum(t, filepath.Join(dir, "cases.db"))
	up := fakellm.New(t)
	reached := hangOn(up, 11)

	p := startReplay(t, dir, up, []string{"ANTHROPIC_API_KEY=" + e2eKey}, "--baseline", "--concurrency", "1")
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatalf("the replay never reached its 11th request\n%s", p.stderr.String())
	}
	start := time.Now()
	if err := p.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if code := p.wait(t); code != 3 {
		t.Fatalf("exit %d, want 3\n%s\n%s", code, p.stdout.String(), p.stderr.String())
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %v to stop after SIGINT", took)
	}

	run, results := stored(t, dir)
	if run.Status != store.RunIncomplete || len(results) != 10 || run.Totals.Cases != 30 || run.Totals.Replayed != 10 {
		t.Errorf("run %s with %d results, totals %+v; want incomplete with 10 of 30", run.Status, len(results), run.Totals)
	}
	for _, want := range []string{run.ID, "incomplete", "30 cases", "10 replayed", "20 not attempted"} {
		if !strings.Contains(p.stdout.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, p.stdout.String())
		}
	}
	if strings.Contains(p.stdout.String()+p.stderr.String(), e2eKey) {
		t.Error("the API key was printed")
	}
	if sum(t, filepath.Join(dir, "cases.db")) != before {
		t.Error("the golden store changed during a replay")
	}
	for _, sidecar := range []string{"cases.db-wal", "cases.db-shm", ".llmtap/runs.db-wal", ".llmtap/runs.db-shm"} {
		if _, err := os.Stat(filepath.Join(dir, sidecar)); !os.IsNotExist(err) {
			t.Errorf("%s was left behind (%v)", sidecar, err)
		}
	}

	// TC-099: resuming sends exactly the 20 outstanding requests, and the
	// run then covers all 30 (AC6.5.1).
	again := fakellm.New(t)
	res := startReplay(t, dir, again, []string{"ANTHROPIC_API_KEY=" + e2eKey}, "--resume", run.ID)
	if code := res.wait(t); code != 0 {
		t.Fatalf("resume: exit %d\n%s\n%s", code, res.stdout.String(), res.stderr.String())
	}
	if n := len(again.Requests()); n != 20 {
		t.Errorf("%d requests on resume, want the 20 outstanding", n)
	}
	seen := map[string]bool{}
	for _, req := range append(up.Requests()[:10], again.Requests()...) {
		seen[string(req.Body)] = true
	}
	if len(seen) != 30 {
		t.Errorf("the two executions answered %d different cases between them, want 30", len(seen))
	}
	run, results = stored(t, dir)
	if run.Status != store.RunComplete || len(results) != 30 || run.Totals.Replayed != 30 {
		t.Errorf("after resume: run %s with %d results, totals %+v", run.Status, len(results), run.Totals)
	}
	if !strings.Contains(res.stdout.String(), "30 cases: 30 replayed, 0 failed") {
		t.Errorf("stdout:\n%s", res.stdout.String())
	}
	list := startRuns(t, dir)
	if !strings.Contains(list, run.ID) || !strings.Contains(list, "complete") || !strings.Contains(list, "baseline") {
		t.Errorf("llmtap runs:\n%s", list)
	}
}

// startRuns runs `llmtap runs` in dir and returns its output.
func startRuns(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command(bin, "runs")
	cmd.Dir, cmd.Env = dir, []string{}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("llmtap runs: %v", err)
	}
	return string(out)
}

// TC-080: results are committed one by one, so a replay that is killed
// outright keeps every result that had arrived (AC5.5.2). TC-079 again:
// not even a kill touches the golden store.
func TestCompletedResultsSurviveAKill(t *testing.T) {
	dir := recordedStore(t, 30)
	before := sum(t, filepath.Join(dir, "cases.db"))
	up := fakellm.New(t)
	reached := hangOn(up, 11)

	p := startReplay(t, dir, up, []string{"ANTHROPIC_API_KEY=" + e2eKey}, "--baseline", "--concurrency", "1")
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatalf("the replay never reached its 11th request\n%s", p.stderr.String())
	}
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	p.wait(t)

	run, results := stored(t, dir)
	if len(results) != 10 {
		t.Errorf("%d results survived, want the 10 that had completed", len(results))
	}
	for _, res := range results {
		if res.Status != store.ResultOK || !strings.Contains(string(res.Response), "Hello from fakellm") {
			t.Errorf("result of case %d: %+v", res.CaseID, res)
		}
	}
	// Nothing got to finish the run: it still says "running", which is how
	// an interrupted run is recognised.
	if run.Status != store.RunRunning || len(run.CaseIDs) != 30 {
		t.Errorf("run: status %s, %d case ids", run.Status, len(run.CaseIDs))
	}
	if sum(t, filepath.Join(dir, "cases.db")) != before {
		t.Error("the golden store changed")
	}
}

// TC-095: a dry run prints an estimate, exits 0 and sends nothing. It
// needs no API key (AC6.4.1).
func TestDryRunMakesNoRequests(t *testing.T) {
	dir := recordedStore(t, 5)
	up := fakellm.New(t)
	p := startReplay(t, dir, up, nil, "--dry-run", "--model", "claude-opus-5-5")
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.stderr.String())
	}
	for _, want := range []string{"Dry run: nothing was sent", "5 cases", "input tokens", "estimated replay cost: $"} {
		if !strings.Contains(p.stdout.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, p.stdout.String())
		}
	}
	if n := len(up.Requests()); n != 0 {
		t.Errorf("%d requests reached the provider", n)
	}
	if _, err := os.Stat(filepath.Join(dir, ".llmtap", "runs.db")); !os.IsNotExist(err) {
		t.Errorf("a dry run created a run store (%v)", err)
	}
}

// judgeAware answers replayed requests with a new answer and judge calls
// with a verdict: regressed for the prompt that mentions the marker.
func judgeAware(up *fakellm.Server, regress string) {
	up.Respond(func(req fakellm.Request) *fakellm.Response {
		body := string(req.Body)
		switch {
		case !strings.Contains(body, `"output_config"`):
			return &fakellm.Response{Body: fakellm.AnthropicMessage("A new answer.")}
		case regress != "" && strings.Contains(body, regress):
			return &fakellm.Response{Body: fakellm.AnthropicMessage(`{"outcome":"regressed","score":0.1,"reason":"Leaves out the delivery date."}`)}
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage(`{"outcome":"equivalent","score":0.95,"reason":"Same meaning."}`)}
	})
}

// TC-115: a judged replay with one regression exits 1, and the regressed
// line carries the judge's reason (AC7.3.4).
func TestJudgedReplayShowsTheReason(t *testing.T) {
	dir := recordedStore(t, 6)
	up := fakellm.New(t)
	judgeAware(up, "question 4")
	p := startReplay(t, dir, up, []string{"ANTHROPIC_API_KEY=" + e2eKey}, "--model", "claude-opus-5-5", "--judge")
	if code := p.wait(t); code != 1 {
		t.Fatalf("exit %d, want 1\n%s\n%s", code, p.stdout.String(), p.stderr.String())
	}
	out := p.stdout.String()
	for _, want := range []string{"5 equivalent, 0 improved, 1 regressed, 0 judge errors", "Regressed:", "score 0.10", "Leaves out the delivery date."} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Same meaning.") {
		t.Errorf("the reasons of passing cases crowd the summary:\n%s", out)
	}
	if n := len(up.Requests()); n != 12 {
		t.Errorf("%d requests, want 6 replays and 6 judge calls", n)
	}
}

// TC-111: judging a model with itself warns and goes on; --strict-judge
// refuses before anything is sent (AC7.3.1).
func TestSameModelJudge(t *testing.T) {
	dir := recordedStore(t, 2)
	up := fakellm.New(t)
	judgeAware(up, "")
	key := []string{"ANTHROPIC_API_KEY=" + e2eKey}
	p := startReplay(t, dir, up, key, "--model", "claude-x", "--judge", "--judge-model", "claude-x")
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.stderr.String())
	}
	if !strings.Contains(p.stderr.String(), "same model") || !strings.Contains(p.stdout.String(), "Warning: the judge (anthropic:claude-x) is the same model") {
		t.Errorf("no warning:\n%s\n%s", p.stdout.String(), p.stderr.String())
	}
	sent := len(up.Requests())
	p = startReplay(t, dir, up, key, "--model", "claude-x", "--judge", "--judge-model", "claude-x", "--strict-judge")
	if code := p.wait(t); code != 2 || len(up.Requests()) != sent || !strings.Contains(p.stderr.String(), "--strict-judge") {
		t.Errorf("strict: exit %d, %d new requests\n%s", code, len(up.Requests())-sent, p.stderr.String())
	}
}
