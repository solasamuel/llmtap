package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// Assembled from pieces so the file holds nothing a secret scanner stops.
var (
	replayAnthropicKey = "sk-" + "ant-api03-" + strings.Repeat("R3playK3", 6)
	replayOpenAIKey    = "sk-" + "proj-" + strings.Repeat("R3play0A", 6)
)

// replayRig is a seeded golden store (four cases, see seedStore), an empty
// state directory and a fake provider.
type replayRig struct {
	t            *testing.T
	store, state string
	up           *fakellm.Server
	env          map[string]string
}

func newReplayRig(t *testing.T) *replayRig {
	t.Helper()
	return &replayRig{t: t, store: seedStore(t), state: filepath.Join(t.TempDir(), "state"), up: fakellm.New(t),
		env: map[string]string{"ANTHROPIC_API_KEY": replayAnthropicKey, "OPENAI_API_KEY": replayOpenAIKey}}
}

func (r *replayRig) args(args ...string) []string {
	return append([]string{"replay", "--store", r.store, "--state-dir", r.state, "--replay-upstream", r.up.URL}, args...)
}

func (r *replayRig) run(args ...string) (code int, stdout, stderr string) {
	r.t.Helper()
	code, stdout, stderr = run(r.t, envOf(r.env), r.args(args...)...)
	for _, key := range []string{replayAnthropicKey, replayOpenAIKey} {
		if strings.Contains(stdout+stderr, key) {
			r.t.Errorf("an API key was printed:\n%s\n%s", stdout, stderr)
		}
	}
	return code, stdout, stderr
}

// runs returns the runs in the run store, oldest first, with their results.
func (r *replayRig) runs() ([]store.Run, map[string][]store.Result) {
	r.t.Helper()
	path := filepath.Join(r.state, "runs.db")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, nil
	}
	rs, err := store.OpenRuns(context.Background(), path, store.ReadOnly)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = rs.Close() }()
	list, err := rs.Runs(context.Background(), 0)
	if err != nil {
		r.t.Fatal(err)
	}
	results := map[string][]store.Result{}
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
	for _, run := range list {
		if results[run.ID], err = rs.Results(context.Background(), run.ID); err != nil {
			r.t.Fatal(err)
		}
	}
	return list, results
}

// last is the newest run.
func (r *replayRig) last() (store.Run, []store.Result) {
	r.t.Helper()
	list, results := r.runs()
	if len(list) == 0 {
		r.t.Fatal("no run was stored")
	}
	run := list[len(list)-1]
	return run, results[run.ID]
}

func (r *replayRig) nothingSent(what string) {
	r.t.Helper()
	if n := len(r.up.Requests()); n != 0 {
		r.t.Errorf("%s: %d requests were sent, want none", what, n)
	}
	if list, _ := r.runs(); len(list) != 0 {
		r.t.Errorf("%s: a run was stored", what)
	}
}

func checksum(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

// TC-084: with nothing to change, replay asks what is meant (AC6.1.3).
func TestReplayNeedsAnOverrideOrBaseline(t *testing.T) {
	r := newReplayRig(t)
	code, _, stderr := r.run()
	if code != exit.Usage || !strings.Contains(stderr, "--baseline") || !strings.Contains(stderr, "--model") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
	code, _, stderr = r.run("--baseline", "--model", "m-next")
	if code != exit.Usage || !strings.Contains(stderr, "--baseline") {
		t.Errorf("--baseline with an override: exit %d\n%s", code, stderr)
	}
	r.nothingSent("no override")

	code, stdout, stderr := r.run("--baseline")
	if code != exit.OK || len(r.up.Requests()) != 4 {
		t.Fatalf("--baseline: exit %d, %d requests\n%s\n%s", code, len(r.up.Requests()), stdout, stderr)
	}
	if run, _ := r.last(); !run.Override.IsZero() {
		t.Errorf("a baseline run has an override: %+v", run.Override)
	}
}

// TC-083: one prompt file is never written over different prompts
// (AC6.1.2).
func TestReplayRefusesOnePromptForSeveral(t *testing.T) {
	r := newReplayRig(t)
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(prompt, []byte("You are terse.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	careful, careless := model.PromptFingerprint(sysCareful), model.PromptFingerprint(sysCareless)

	code, _, stderr := r.run("--prompt", prompt)
	if code != exit.Usage {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, fp := range []string{careful, careless, model.NoPrompt, "--prompt-id"} {
		if !strings.Contains(stderr, fp) {
			t.Errorf("stderr does not mention %s:\n%s", fp, stderr)
		}
	}
	r.nothingSent("ambiguous prompt")

	code, stdout, stderr := r.run("--prompt", prompt, "--prompt-id", careful)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	reqs := r.up.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests, want the 2 cases with that prompt", len(reqs))
	}
	for _, req := range reqs {
		if !strings.Contains(string(req.Body), `"system":"You are terse.\n"`) || strings.Contains(string(req.Body), "careful") {
			t.Errorf("the prompt was not replaced: %s", req.Body)
		}
	}

	if code, _, stderr := r.run("--prompt", filepath.Join(t.TempDir(), "absent.txt"), "--prompt-id", careful); code != exit.Usage || !strings.Contains(stderr, "absent.txt") {
		t.Errorf("missing prompt file: exit %d\n%s", code, stderr)
	}
}

// TC-091: a missing key is found before anything is sent (AC6.2.5).
func TestReplayMissingKeyExits2BeforeAnyRequest(t *testing.T) {
	r := newReplayRig(t)
	delete(r.env, "ANTHROPIC_API_KEY")
	code, _, stderr := r.run("--model", "m-next")
	if code != exit.Usage || !strings.Contains(stderr, "ANTHROPIC_API_KEY") || strings.Contains(stderr, "OPENAI_API_KEY is not set") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
	r.nothingSent("missing key")
	if _, err := os.Stat(r.state); !os.IsNotExist(err) {
		t.Errorf("the state directory was created for a run that never started (%v)", err)
	}

	// Only the keys of the providers the selected cases need are needed.
	code, stdout, stderr := r.run("--model", "m-next", "--filter", "provider=openai")
	if code != exit.OK || len(r.up.Requests()) != 1 {
		t.Errorf("openai only: exit %d, %d requests\n%s\n%s", code, len(r.up.Requests()), stdout, stderr)
	}
}

var runIDPattern = regexp.MustCompile(`\b\d{8}T\d{6}Z-[0-9a-f]{6}\b`)

// The plain path, and TC-079: a replay sends each case with the override,
// stores the answers in the run store and leaves the golden store exactly
// as it was (AC5.5.1).
func TestReplayStoresARunAndSummarisesIt(t *testing.T) {
	r := newReplayRig(t)
	before := checksum(t, r.store)

	code, stdout, stderr := r.run("--model", "m-next", "--param", "temperature=0.2", "--param", `stop=["END"]`)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	reqs := r.up.Requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests, want 4", len(reqs))
	}
	for _, req := range reqs {
		var body struct {
			Model       string
			Temperature json.Number
			Stop        []string
			Stream      bool
		}
		if err := json.Unmarshal(req.Body, &body); err != nil || body.Model != "m-next" || body.Temperature != "0.2" || !reflect.DeepEqual(body.Stop, []string{"END"}) || body.Stream {
			t.Errorf("request: %s (%v)", req.Body, err)
		}
		if ua := req.Header.Get("User-Agent"); ua != "llmtap/"+Version {
			t.Errorf("user agent %q", ua)
		}
		key, other := req.Header.Get("X-Api-Key"), req.Header.Get("Authorization")
		if req.Path == "/v1/chat/completions" {
			key, other = strings.TrimPrefix(other, "Bearer "), key
		}
		if key == "" || other != "" || (key != replayAnthropicKey && key != replayOpenAIKey) {
			t.Errorf("%s: credentials: %v", req.Path, req.Header)
		}
	}

	run, results := r.last()
	if run.Status != store.RunComplete || !reflect.DeepEqual(run.CaseIDs, []int64{1, 2, 3, 4}) || run.Version != Version ||
		run.Override.Model == nil || *run.Override.Model != "m-next" || len(run.Override.Params) != 2 {
		t.Errorf("run: %+v", run)
	}
	if run.Totals.Cases != 4 || run.Totals.Replayed != 4 || run.Totals.ReplayErrors != 0 {
		t.Errorf("totals: %+v", run.Totals)
	}
	if len(results) != 4 {
		t.Fatalf("%d results", len(results))
	}
	for _, res := range results {
		if res.Status != store.ResultOK || !strings.Contains(string(res.Response), "Hello from fakellm") {
			t.Errorf("result: %+v", res)
		}
	}

	// The summary is the command's output: stdout, and nothing else there.
	if id := runIDPattern.FindString(stdout); id != run.ID {
		t.Errorf("stdout names run %q, the store has %q:\n%s", id, run.ID, stdout)
	}
	for _, want := range []string{"complete", "4 cases", "4 replayed", "0 failed"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	// Until a judge exists, say so: a clean replay is not a clean bill.
	if !strings.Contains(strings.ToLower(stdout), "not judged") {
		t.Errorf("stdout does not say that nothing was judged:\n%s", stdout)
	}

	// The golden store: same bytes, no sidecar files.
	if checksum(t, r.store) != before {
		t.Error("the golden store changed during a replay")
	}
	for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(r.store + sidecar); !os.IsNotExist(err) {
			t.Errorf("%s exists beside the golden store (%v)", sidecar, err)
		}
	}
	// The state directory keeps itself out of git.
	if ignore, err := os.ReadFile(filepath.Join(r.state, ".gitignore")); err != nil || string(ignore) != "*\n" {
		t.Errorf(".gitignore in the state directory: %q, %v", ignore, err)
	}
	for _, sidecar := range []string{"runs.db-wal", "runs.db-shm"} {
		if _, err := os.Stat(filepath.Join(r.state, sidecar)); !os.IsNotExist(err) {
			t.Errorf("%s was left behind (%v)", sidecar, err)
		}
	}
}

// AC6.2.4 at the command: failed cases are reported by kind and the exit
// code says the run cannot be trusted as a whole.
func TestReplayErrorsExit3(t *testing.T) {
	r := newReplayRig(t)
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if strings.Contains(string(req.Body), "Say hi") {
			return &fakellm.Response{Status: 400, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"model: m-next is not available"}}`)}
		}
		return nil
	})
	code, stdout, stderr := r.run("--model", "m-next")
	if code != exit.Runtime {
		t.Fatalf("exit %d, want 3\n%s\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"4 cases", "3 replayed", "1 failed", "rejected", "m-next is not available"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "1 of 4") || strings.Contains(stderr, "Usage:") {
		t.Errorf("stderr:\n%s", stderr)
	}
	run, results := r.last()
	if run.Status != store.RunComplete || run.Totals.ReplayErrors != 1 || len(results) != 4 || results[3].ErrorKind != "rejected" {
		t.Errorf("run %+v, results %+v", run, results)
	}
}

// AC6.1.4: the selection flags.
func TestReplaySelectionFlags(t *testing.T) {
	r := newReplayRig(t)
	for _, tt := range []struct {
		args []string
		want []int64
	}{
		{[]string{"--ids", "1,4"}, []int64{1, 4}},
		{[]string{"--ids", "4", "--ids", "2"}, []int64{2, 4}},
		{[]string{"--filter", "tag=smoke"}, []int64{1, 2}},
		{[]string{"--filter", "model=claude-a"}, []int64{1, 4}},
		{[]string{"--filter", "provider=anthropic", "--filter", "tag=billing"}, []int64{2}},
		{[]string{"--filter", "text=PARCEL"}, []int64{1}},
		{[]string{"--filter", "since=24h"}, []int64{3, 4}},
		{[]string{"--filter", "until=24h"}, []int64{1, 2}},
		{[]string{"--prompt-id", model.NoPrompt}, []int64{4}},
		{[]string{"--limit", "3"}, []int64{1, 2, 3}},
	} {
		code, stdout, stderr := r.run(append([]string{"--baseline"}, tt.args...)...)
		if code != exit.OK {
			t.Fatalf("%v: exit %d\n%s\n%s", tt.args, code, stdout, stderr)
		}
		if run, _ := r.last(); !reflect.DeepEqual(run.CaseIDs, tt.want) {
			t.Errorf("%v selected %v, want %v", tt.args, run.CaseIDs, tt.want)
		}
	}

	pick := func(seed string) []int64 {
		t.Helper()
		if code, _, stderr := r.run("--baseline", "--sample", "2", "--seed", seed); code != exit.OK {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
		run, _ := r.last()
		return run.CaseIDs
	}
	if a, b := pick("7"), pick("7"); len(a) != 2 || !reflect.DeepEqual(a, b) {
		t.Errorf("the same seed picked %v and then %v", a, b)
	}

	sent := len(r.up.Requests())
	for name, args := range map[string][]string{
		"nothing matches":    {"--filter", "tag=absent"},
		"unknown filter key": {"--filter", "colour=blue"},
		"filter without =":   {"--filter", "model"},
		"bad time":           {"--filter", "since=yesterday-ish"},
		"bad id":             {"--ids", "one"},
		"negative limit":     {"--limit", "-1"},
		"negative sample":    {"--sample", "-2"},
		"bad parameter":      {"--param", "temperature"},
		"reserved parameter": {"--param", "stream=true"},
		"bad patch":          {"--prompt-patch", "old=new"},
	} {
		if code, _, stderr := r.run(append([]string{"--baseline"}, args...)...); code != exit.Usage {
			t.Errorf("%s: exit %d, want 2\n%s", name, code, stderr)
		}
	}
	if n := len(r.up.Requests()); n != sent {
		t.Errorf("%d requests were sent by commands that were refused", n-sent)
	}
}

func TestReplaySettingsAreValidated(t *testing.T) {
	r := newReplayRig(t)
	for name, args := range map[string][]string{
		"concurrency":     {"--concurrency", "0"},
		"rate":            {"--rps", "-1"},
		"timeout":         {"--timeout", "0s"},
		"upstream scheme": {"--replay-upstream", "ftp://example.test"},
		"upstream host":   {"--replay-upstream", "http://"},
	} {
		if code, _, stderr := r.run(append([]string{"--baseline"}, args...)...); code != exit.Usage {
			t.Errorf("%s: exit %d, want 2\n%s", name, code, stderr)
		}
	}
	r.nothingSent("invalid settings")

	// The same settings from the environment and the config file.
	r.env["LLMTAP_REPLAY_CONCURRENCY"] = "1"
	r.env["LLMTAP_REPLAY_RPS"] = "200"
	if code, _, stderr := r.run("--baseline", "--timeout", "5s"); code != exit.OK || r.up.MaxInFlight() != 1 {
		t.Errorf("exit %d, max in flight %d\n%s", code, r.up.MaxInFlight(), stderr)
	}
}

// AC6.2.3 at the command: an interrupt ends the run with what it has, and
// the exit code says it is not the whole answer.
func TestReplayInterruptedExits3AndKeepsResults(t *testing.T) {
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
	code := Run(ctx, r.args("--baseline", "--concurrency", "1"), &out, &errb, envOf(r.env))
	if code != exit.Runtime {
		t.Fatalf("exit %d, want 3\n%s\n%s", code, out.String(), errb.String())
	}
	run, results := r.last()
	if run.Status != store.RunIncomplete || len(results) != 2 {
		t.Errorf("run %s with %d results, want incomplete with 2", run.Status, len(results))
	}
	if !strings.Contains(out.String(), "incomplete") || !strings.Contains(out.String(), "2 replayed") || !strings.Contains(errb.String(), "interrupted") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", out.String(), errb.String())
	}
}

// AC6.3.3 at the command: the summary says how what was sent differs from
// what was captured, so a reader knows what the run compared.
func TestReplaySummaryListsWhatChanged(t *testing.T) {
	r := newReplayRig(t)
	code, stdout, stderr := r.run("--model", "claude-b", "--temperature-zero", "--param", "max_tokens=64", "--filter", "provider=anthropic",
		"--prompt-patch", "careful=>cautious", "--ids", "1,2")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	for _, want := range []string{
		"Changed from the captured requests:",
		"model         claude-a → claude-b   1 case",
		"temperature   (unset) → 0           2 cases",
		`system prompt edited: "careful" → "cautious"`,
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "max_tokens") {
		t.Errorf("a parameter set to the value it already had is listed as a change:\n%s", stdout)
	}
	for _, req := range r.up.Requests() {
		if !strings.Contains(string(req.Body), `"temperature":0`) || !strings.Contains(string(req.Body), "a cautious assistant") {
			t.Errorf("request: %s", req.Body)
		}
	}

	// An explicit temperature wins over the pin.
	_, stdout, _ = r.run("--temperature-zero", "--param", "temperature=0.7", "--ids", "4")
	if !strings.Contains(stdout, "temperature   (unset) → 0.7") {
		t.Errorf("stdout:\n%s", stdout)
	}

	prompt := filepath.Join(t.TempDir(), "p.txt")
	if err := os.WriteFile(prompt, []byte("You are terse."), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stdout, _ = r.run("--prompt", prompt, "--ids", "1,2")
	if !strings.Contains(stdout, "system prompt replaced (2 cases, was "+model.PromptFingerprint(sysCareful)+", now "+model.PromptFingerprint("You are terse.")+")") {
		t.Errorf("stdout:\n%s", stdout)
	}
	_, stdout, _ = r.run("--baseline", "--ids", "1")
	if !strings.Contains(stdout, "Sent as captured: nothing was changed.") {
		t.Errorf("stdout:\n%s", stdout)
	}
}
