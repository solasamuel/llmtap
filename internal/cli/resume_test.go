package cli

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/store"
)

// TC-099 in small: a resumed run sends only what is outstanding, under
// the override the run was started with, and ends covering every case
// (AC6.5.1).
func TestResumeSendsOnlyWhatIsOutstanding(t *testing.T) {
	r := newReplayRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var served atomic.Int32
	r.up.Respond(func(fakellm.Request) *fakellm.Response {
		if served.Add(1) == 3 {
			cancel()
			return &fakellm.Response{Delay: 3e9, Body: fakellm.AnthropicMessage("too late")}
		}
		return nil
	})
	var out, errb syncBuffer
	if code := Run(ctx, r.args("--model", "m-next", "--param", "temperature=0.3", "--concurrency", "1"), &out, &errb, envOf(r.env)); code != exit.Runtime {
		t.Fatalf("exit %d\n%s", code, errb.String())
	}
	first, results := r.last()
	if first.Status != store.RunIncomplete || len(results) != 2 {
		t.Fatalf("setup: run %s with %d results", first.Status, len(results))
	}
	// The interrupted run says how to go on.
	if !strings.Contains(errb.String(), "--resume "+first.ID) {
		t.Errorf("stderr does not say how to resume:\n%s", errb.String())
	}

	r.up = fakellm.New(t)
	code, stdout, stderr := r.run("--resume", first.ID)
	if code != exit.OK {
		t.Fatalf("resume: exit %d\n%s\n%s", code, stdout, stderr)
	}
	reqs := r.up.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests on resume, want the 2 outstanding", len(reqs))
	}
	for _, req := range reqs {
		if !strings.Contains(string(req.Body), `"model":"m-next"`) || !strings.Contains(string(req.Body), `"temperature":0.3`) {
			t.Errorf("the resumed request lost the run's override: %s", req.Body)
		}
	}
	list, _ := r.runs()
	run, results := r.last()
	if len(list) != 1 || run.ID != first.ID || run.Status != store.RunComplete || len(results) != 4 || run.Totals.Replayed != 4 {
		t.Errorf("%d runs; run %s %s with %d results, totals %+v", len(list), run.ID, run.Status, len(results), run.Totals)
	}
	for _, want := range []string{first.ID, "complete", "4 cases", "4 replayed", "model"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}

	// Resuming a run with nothing outstanding sends nothing and says so.
	code, stdout, _ = r.run("--resume", first.ID)
	if code != exit.OK || len(r.up.Requests()) != 2 || !strings.Contains(stdout, "nothing left to replay") {
		t.Errorf("second resume: exit %d, %d requests\n%s", code, len(r.up.Requests()), stdout)
	}
}

// AC6.5.1: cases that failed are tried again.
func TestResumeRetriesFailedCases(t *testing.T) {
	r := newReplayRig(t)
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if strings.Contains(string(req.Body), "Cancel order 7") {
			return &fakellm.Response{Status: 400, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`)}
		}
		return nil
	})
	if code, _, _ := r.run("--baseline"); code != exit.Runtime {
		t.Fatalf("setup: exit %d", code)
	}
	first, _ := r.last()

	r.up = fakellm.New(t)
	code, stdout, stderr := r.run("--resume", first.ID)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	reqs := r.up.Requests()
	if len(reqs) != 1 || !strings.Contains(string(reqs[0].Body), "Cancel order 7") {
		t.Fatalf("%d requests, want only the failed case", len(reqs))
	}
	run, results := r.last()
	if run.Totals.Replayed != 4 || run.Totals.ReplayErrors != 0 || results[1].Status != store.ResultOK || results[1].Error != "" {
		t.Errorf("totals %+v, case 2: %+v", run.Totals, results[1])
	}
	if !strings.Contains(stdout, "0 failed") {
		t.Errorf("stdout:\n%s", stdout)
	}
}

func TestResumeRefusals(t *testing.T) {
	r := newReplayRig(t)
	if code, _, stderr := r.run("--resume", "20260101T000000Z-abcdef"); code != exit.Usage || !strings.Contains(stderr, "20260101T000000Z-abcdef") {
		t.Errorf("no run store: exit %d\n%s", code, stderr)
	}
	if code, _, _ := r.run("--baseline", "--ids", "1"); code != exit.OK {
		t.Fatal("setup")
	}
	run, _ := r.last()
	sent := len(r.up.Requests())
	for name, args := range map[string][]string{
		"unknown run":      {"--resume", "20260101T000000Z-abcdef"},
		"with an override": {"--resume", run.ID, "--model", "other"},
		"with --baseline":  {"--resume", run.ID, "--baseline"},
		"with a selection": {"--resume", run.ID, "--ids", "2"},
		"with a sample":    {"--resume", run.ID, "--sample", "2"},
		"with --dry-run":   {"--resume", run.ID, "--dry-run"},
	} {
		if code, _, stderr := r.run(args...); code != exit.Usage {
			t.Errorf("%s: exit %d, want 2\n%s", name, code, stderr)
		}
	}
	// A key is needed to resume, as it is to start.
	r.env = map[string]string{}
	if code, _, _ := r.run("--resume", run.ID); code != exit.OK {
		t.Errorf("a finished run needs no key to be found finished: exit %d", code)
	}
	if n := len(r.up.Requests()); n != sent {
		t.Errorf("%d requests were sent", n-sent)
	}
}

// AC6.5.2: `llmtap runs` lists what has been run, newest first.
func TestRunsCommand(t *testing.T) {
	r := newReplayRig(t)
	list := func(args ...string) (int, string, string) {
		return run(t, noEnv, append([]string{"runs", "--state-dir", r.state}, args...)...)
	}
	code, stdout, stderr := list()
	if code != exit.OK || !strings.Contains(stdout, "No runs") {
		t.Errorf("no run store: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if _, stdout, _ := list("--json"); strings.TrimSpace(stdout) != `{"runs":[]}` {
		t.Errorf("no run store, --json: %s", stdout)
	}

	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if strings.Contains(string(req.Body), "Say hi") {
			return &fakellm.Response{Status: 500}
		}
		return nil
	})
	r.run("--model", "claude-opus-5-5", "--ids", "1,2")
	r.run("--baseline")
	r.run("--prompt-patch", "careful=>cautious", "--temperature-zero", "--ids", "1")
	runs, _ := r.runs()
	if len(runs) != 3 {
		t.Fatalf("%d runs", len(runs))
	}

	code, stdout, stderr = list()
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "RUN") {
		t.Fatalf("table:\n%s", stdout)
	}
	for i, want := range [][]string{
		{runs[2].ID, "complete", "prompt patch", "temperature"},
		{runs[1].ID, "complete", "baseline"},
		{runs[0].ID, "complete", "model=claude-opus-5-5", "$0.000"},
	} {
		for _, w := range want {
			if !strings.Contains(lines[i+1], w) {
				t.Errorf("line %d lacks %q: %s", i+1, w, lines[i+1])
			}
		}
	}
	if !strings.Contains(lines[2], "4") || !strings.Contains(lines[2], "1") {
		t.Errorf("counts: %s", lines[2])
	}

	_, stdout, _ = list("--json", "--limit", "2")
	var doc struct {
		Runs []store.Run `json:"runs"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil || len(doc.Runs) != 2 || doc.Runs[0].ID != runs[2].ID ||
		doc.Runs[1].Totals.ReplayErrors != 1 || len(doc.Runs[1].CaseIDs) != 4 {
		t.Errorf("--json: %v\n%s", err, stdout)
	}
	if code, _, _ := list("--limit", "-1"); code != exit.Usage {
		t.Errorf("negative limit: exit %d", code)
	}
	if code, _, _ := list("extra"); code != exit.Usage {
		t.Errorf("an argument: exit %d", code)
	}
}
