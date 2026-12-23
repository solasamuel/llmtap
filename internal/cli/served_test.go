package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// Three things a llama-server can be serving. The directory is the part
// that must never be kept.
const modelDir = "/home/someone/models/"

func llamaA() fakellm.Llama {
	return fakellm.Llama{Model: "qwen3.5-4b", ModelPath: modelDir + "q4.gguf", Build: "b100-aaaa", ChatTemplate: "{{ a }}", Size: 2813000000, NParams: 4022468096}
}

func llamaB() fakellm.Llama {
	return fakellm.Llama{Model: "qwen3.5-4b", ModelPath: modelDir + "q8.gguf", Build: "b200-bbbb", ChatTemplate: "{{ a }}", Size: 4500000000, NParams: 4022468096}
}

func llamaC() fakellm.Llama {
	return fakellm.Llama{Model: "gemma-4b", ModelPath: modelDir + "g.gguf", Build: "b300-cccc", ChatTemplate: "{{ c }}", Size: 3100000000, NParams: 3900000000}
}

func llamaConfig(local *fakellm.Server, more string) string {
	return localRoute(local, "    kind: llama-server\n"+more)
}

// count is how many requests the fake has had for a method and path.
func requestCount(s *fakellm.Server, method, path string) (n int) {
	for _, r := range s.Requests() {
		if r.Method == method && r.Path == path {
			n++
		}
	}
	return n
}

func chats(s *fakellm.Server) int { return requestCount(s, "POST", "/v1/chat/completions") }

// recordLlama starts record on a llama-server route and waits for the
// start-up reading of the identity.
func recordLlama(t *testing.T, local *fakellm.Server, more string, args ...string) *routedSession {
	t.Helper()
	s := startRouted(t, llamaConfig(local, more), nil, args...)
	deadline := time.Now().Add(3 * time.Second)
	for requestCount(local, "GET", "/v1/models") == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the identity was not read at start-up:\n%s", s.stderr.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	return s
}

// ask sends one question and waits for its case to be stored, so that
// cases have the ids of the order they were asked in.
func (s *routedSession) ask(question string) {
	s.t.Helper()
	before := s.stored()
	defer func() { s.settle(before + 1) }()
	body := fmt.Sprintf(`{"model":"qwen-requested","messages":[{"role":"user","content":%q}]}`, question)
	if code := s.post("/local/v1/chat/completions", body, nil); code != 200 {
		s.t.Fatalf("status %d", code)
	}
}

// captured records n cases under what local is serving and stops.
func captured(t *testing.T, local *fakellm.Server, n int, more string) *routedSession {
	t.Helper()
	s := recordLlama(t, local, more)
	for i := range n {
		s.ask(fmt.Sprintf("question number %d", i+1))
	}
	if summary := s.stop(); !strings.Contains(summary, fmt.Sprintf("captured      %d", n)) {
		t.Fatalf("capture summary:\n%s", summary)
	}
	return s
}

func (s *routedSession) replay(args ...string) (int, string, string) {
	s.t.Helper()
	return run(s.t, noEnv, append([]string{"replay", "--config", s.config, "--store", s.store, "--state-dir", s.state}, args...)...)
}

func fileOf(c model.Case) string {
	if c.ServedModel == nil {
		return ""
	}
	return c.ServedModel.FileBase
}

// TC-243: the identity is read at start-up and again when a reply shows
// that the server now serves something else. The reading is done by the
// capture worker: the exchange that reveals the change is not held up by
// it, and it costs one more /props request (AC14.3.1).
func TestServedIdentityFollowsTheServer(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := recordLlama(t, local, "", "--no-dedup")
	s.ask("one")
	s.ask("two")

	const propsDelay = 700 * time.Millisecond
	b := llamaB()
	b.PropsDelay = propsDelay
	local.ServeLlama(b)
	// Timed without waiting for the case to be stored: that is the part
	// that waits for the reading, and the client is not kept for it.
	start := time.Now()
	if code := s.post("/local/v1/chat/completions", `{"model":"qwen-requested","messages":[{"role":"user","content":"three"}]}`, nil); code != 200 {
		t.Fatalf("status %d", code)
	}
	if took := time.Since(start); took > propsDelay/2 {
		t.Errorf("the exchange that revealed the change took %s: it waited for the identity to be read", took)
	}
	s.settle(3)
	s.ask("four")
	logs := s.stop()
	if !strings.Contains(logs, "captured      4") {
		t.Fatalf("capture summary:\n%s", logs)
	}

	for id, want := range map[int]string{1: "q4.gguf", 2: "q4.gguf", 3: "q8.gguf", 4: "q8.gguf"} {
		c := shownCase(t, s.store, id)
		if fileOf(c) != want {
			t.Errorf("case %d was captured under %q, want %q", id, fileOf(c), want)
		}
		if c.ServedModel != nil && (c.ServedModel.ServedName != "qwen3.5-4b" || c.ServedModel.FileSize == nil || c.ServedModel.ChatTemplateSHA256 == "") {
			t.Errorf("case %d: identity %+v", id, c.ServedModel)
		}
	}
	if n := requestCount(local, "GET", "/props"); n != 2 {
		t.Errorf("%d /props requests, want 2: one at start-up and one for the change", n)
	}
	data, err := os.ReadFile(s.store)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "someone") || strings.Contains(logs, "someone") {
		t.Error("the directory of the model file was stored or logged")
	}
	listed := casesJSON(t, s.store)
	if served, _ := listed[0]["served_model"].(map[string]any); served == nil || served["file_base"] == nil {
		t.Errorf("cases --json has no served identity: %v", listed[0])
	}
}

// A route that is not of kind llama-server is never asked what it serves,
// and a server that cannot be asked never stops record.
func TestOnlyLlamaServerRoutesAreProbed(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := startRouted(t, localRoute(local, ""), nil)
	s.ask("one")
	s.stop()
	if n := requestCount(local, "GET", "/props") + requestCount(local, "GET", "/v1/models"); n != 0 {
		t.Errorf("a generic route was probed %d times", n)
	}
	if c := shownCase(t, s.store, 1); c.ServedModel != nil {
		t.Errorf("a generic route gave an identity: %+v", c.ServedModel)
	}

	// The same server behind a llama-server route, but it does not answer
	// /props: the case is stored with no identity.
	plain := fakellm.New(t)
	plain.On("GET", "/props", fakellm.Response{Status: 404, Body: []byte(`{}`)})
	s = startRouted(t, llamaConfig(plain, ""), nil)
	s.ask("one")
	if logs := s.stop(); !strings.Contains(logs, "captured      1") {
		t.Fatalf("record did not carry on:\n%s", logs)
	}
	if c := shownCase(t, s.store, 1); c.ServedModel != nil {
		t.Errorf("an identity from a server that gave none: %+v", c.ServedModel)
	}

	// A route with a credential of its own asks with that credential.
	keyed := fakellm.New(t)
	keyed.ServeLlama(llamaA())
	key := "local-" + "llama-key"
	config := strings.Replace(llamaConfig(keyed, ""), "auth: none", "auth: env:LOCAL_LLAMA_KEY", 1)
	s = startRouted(t, config, map[string]string{"LOCAL_LLAMA_KEY": key})
	s.ask("one")
	if logs := s.stop(); strings.Contains(logs, key) {
		t.Error("the route's key was logged")
	}
	for _, r := range keyed.Requests() {
		if r.Method == "GET" && r.Header.Get("Authorization") != "Bearer "+key {
			t.Errorf("%s was asked without the route's credential", r.Path)
		}
	}
	if c := shownCase(t, s.store, 1); fileOf(c) != "q4.gguf" {
		t.Errorf("identity %+v", c.ServedModel)
	}
}

// TC-245: cases point at the identity they were captured under, the run
// at the identity it replayed against, and the report prints both
// (AC14.3.3).
func TestRunRecordsItsTargetIdentity(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := captured(t, local, 2, "")
	local.ServeLlama(llamaB())

	code, stdout, stderr := s.replay("--expect-served", "q8.gguf")
	if code != exit.OK {
		t.Fatalf("replay: exit %d\n%s\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"qwen3.5-4b", "q4.gguf", "b100-aaaa", "q8.gguf", "b200-bbbb"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the report does not print %q:\n%s", want, stdout)
		}
	}
	rig := &replayRig{t: t, state: s.state}
	run, results := rig.last()
	if run.TargetIdentity == nil || run.TargetIdentity.FileBase != "q8.gguf" || run.Override.ExpectServed != "q8.gguf" || len(results) != 2 {
		t.Errorf("run target %+v, override %+v, %d results", run.TargetIdentity, run.Override, len(results))
	}
	for id := 1; id <= 2; id++ {
		if c := shownCase(t, s.store, id); fileOf(c) != "q4.gguf" {
			t.Errorf("case %d points at %q", id, fileOf(c))
		}
	}

	// Without --expect-served the target is read and recorded all the
	// same, and the report says the model is the one the cases came from.
	local.ServeLlama(llamaA())
	code, stdout, stderr = s.replay("--baseline")
	if code != exit.OK {
		t.Fatalf("baseline: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if run, _ := rig.last(); run.TargetIdentity == nil || run.TargetIdentity.FileBase != "q4.gguf" {
		t.Errorf("baseline run target %+v", run.TargetIdentity)
	}
	if !strings.Contains(stdout, "the same") {
		t.Errorf("the report does not say the identities are the same:\n%s", stdout)
	}
	if strings.Contains(stdout+stderr, "someone") {
		t.Error("the directory of the model file was printed")
	}
}

// TC-246: --expect-served is an override on its own. Against the
// expected model the requests go out unchanged and the run completes;
// against another model, or against the model the cases were captured
// under, replay exits 2 and sends nothing (AC14.3.4).
func TestExpectServed(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := captured(t, local, 3, "")
	rig := &replayRig{t: t, state: s.state}
	original := map[string]bool{}
	for _, r := range local.Requests() {
		if r.Method == "POST" {
			original[canonicalJSON(t, r.Body)] = true
		}
	}

	local.ServeLlama(llamaB())
	before := len(local.Requests())
	code, stdout, stderr := s.replay("--expect-served", "q8.gguf")
	if code != exit.OK {
		t.Fatalf("against the expected model: exit %d\n%s\n%s", code, stdout, stderr)
	}
	sent := 0
	for _, r := range local.Requests()[before:] {
		if r.Method != "POST" {
			continue
		}
		sent++
		if !original[canonicalJSON(t, r.Body)] {
			t.Errorf("a replayed request differs from every captured one: %s", r.Body)
		}
	}
	if run, _ := rig.last(); sent != 3 || run.Status != store.RunComplete {
		t.Errorf("%d requests sent, run %s", sent, run.Status)
	}
	// The expectation may also be the served name.
	if code, _, stderr := s.replay("--expect-served", "qwen3.5-4b"); code != exit.OK {
		t.Errorf("expectation by served name: exit %d\n%s", code, stderr)
	}

	refused := func(what string, want ...string) {
		t.Helper()
		runsBefore, _ := rig.runs()
		before := chats(local)
		code, stdout, stderr := s.replay("--expect-served", "q8.gguf")
		if what == "captured" {
			code, stdout, stderr = s.replay("--expect-served", "q4.gguf")
		}
		if code != exit.Usage {
			t.Errorf("%s: exit %d, want 2\n%s\n%s", what, code, stdout, stderr)
		}
		for _, w := range want {
			if !strings.Contains(stderr, w) {
				t.Errorf("%s: the message does not say %q:\n%s", what, w, stderr)
			}
		}
		if chats(local) != before {
			t.Errorf("%s: a request was sent", what)
		}
		if runsAfter, _ := rig.runs(); len(runsAfter) != len(runsBefore) {
			t.Errorf("%s: a run was stored", what)
		}
		if strings.Contains(stderr, "someone") {
			t.Errorf("%s: the directory of the model file was printed", what)
		}
	}
	local.ServeLlama(llamaC())
	refused("another model", "q8.gguf", "g.gguf")
	local.ServeLlama(llamaA())
	refused("captured", "nothing", "q4.gguf")

	// A hash is an expectation only where the model file is hashed.
	if code, _, stderr := s.replay("--expect-served", strings.Repeat("ab", 32)); code != exit.Usage || !strings.Contains(stderr, "gguf_sha256") {
		t.Errorf("a hash against an unhashed identity: exit %d\n%s", code, stderr)
	}
	// It is an override, so it cannot be combined with --baseline.
	if code, _, _ := s.replay("--expect-served", "q8.gguf", "--baseline"); code != exit.Usage {
		t.Errorf("--expect-served with --baseline: exit %d, want 2", code)
	}
	// A server that cannot be asked cannot be checked.
	local.ServeLlama(llamaB())
	local.Respond(func(r fakellm.Request) *fakellm.Response {
		if r.Path == "/props" {
			return &fakellm.Response{Status: 500, Body: []byte(`{}`)}
		}
		return nil
	})
	before = chats(local)
	if code, _, stderr := s.replay("--expect-served", "q8.gguf"); code != exit.Runtime || chats(local) != before {
		t.Errorf("an unreadable identity: exit %d, want 3 and nothing sent\n%s", code, stderr)
	}
}

// --expect-served needs a llama-server route to check.
func TestExpectServedNeedsALlamaServerRoute(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := startRouted(t, localRoute(local, ""), nil)
	s.ask("one")
	s.stop()
	before := chats(local)
	code, _, stderr := s.replay("--expect-served", "q8.gguf")
	if code != exit.Usage || !strings.Contains(stderr, "llama-server") || chats(local) != before {
		t.Errorf("exit %d, want 2 naming the kind of route needed, nothing sent\n%s", code, stderr)
	}
}

// canonicalJSON is a request body with its keys in order and without
// "stream": a replay is never streamed, and says so in every request.
func canonicalJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	delete(v, "stream")
	out, _ := json.Marshal(v)
	return string(out)
}

// TC-247: when the served model changes during a run, no further case
// starts, the answer that came from the other model is not kept, the run
// is incomplete (exit 3) and the report names both identities. The run
// can be resumed once the expected model is back (AC14.3.4).
func TestServedChangeStopsTheRun(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := captured(t, local, 10, "replay:\n  concurrency: 1\n")
	rig := &replayRig{t: t, state: s.state}

	var replayed atomic.Int64
	local.Respond(func(r fakellm.Request) *fakellm.Response {
		if r.Method == "POST" && replayed.Add(1) == 4 {
			local.ServeLlama(llamaB()) // the fourth answer comes from another model
		}
		return nil
	})
	code, stdout, stderr := s.replay("--baseline")
	if code != exit.Runtime {
		t.Fatalf("exit %d, want 3\n%s\n%s", code, stdout, stderr)
	}
	if n := replayed.Load(); n != 4 {
		t.Errorf("%d requests were sent, want 4: none after the change was seen", n)
	}
	run, results := rig.last()
	if run.Status != store.RunIncomplete || len(results) != 3 {
		t.Errorf("run %s with %d results, want incomplete with the 3 answers of the first model", run.Status, len(results))
	}
	if run.TargetIdentity == nil || run.TargetIdentity.FileBase != "q4.gguf" || run.ChangedIdentity == nil || run.ChangedIdentity.FileBase != "q8.gguf" {
		t.Errorf("run target %+v, changed to %+v", run.TargetIdentity, run.ChangedIdentity)
	}
	out := stdout + stderr
	for _, want := range []string{"q4.gguf", "b100-aaaa", "q8.gguf", "b200-bbbb", "changed during the run"} {
		if !strings.Contains(out, want) {
			t.Errorf("the output does not say %q:\n%s", want, out)
		}
	}

	// Resuming against the other model is refused; with the first model
	// back, the run finishes.
	local.Respond(nil)
	before := chats(local)
	if code, _, stderr := s.replay("--resume", run.ID); code != exit.Usage || chats(local) != before || !strings.Contains(stderr, "q8.gguf") {
		t.Errorf("resume against another model: exit %d, want 2 and nothing sent\n%s", code, stderr)
	}
	local.ServeLlama(llamaA())
	if code, stdout, stderr := s.replay("--resume", run.ID); code != exit.OK {
		t.Fatalf("resume: exit %d\n%s\n%s", code, stdout, stderr)
	}
	run, results = rig.last()
	if run.Status != store.RunComplete || len(results) != 10 || run.ChangedIdentity != nil {
		t.Errorf("resumed run %s with %d results, changed %+v", run.Status, len(results), run.ChangedIdentity)
	}
}

// TC-248: `llmtap served` prints what each llama-server route serves now
// and each identity the store holds with its case count. A route of
// another kind is sent nothing (AC14.3.5).
func TestServedCommand(t *testing.T) {
	local, hosted := fakellm.New(t), fakellm.New(t)
	local.ServeLlama(llamaA())
	config := llamaConfig(local, fmt.Sprintf(`  - name: hosted
    prefix: /hosted
    upstream: %s
`, hosted.URL))
	s := startRouted(t, config, nil, "--no-dedup")
	s.ask("one")
	s.ask("two")
	local.ServeLlama(llamaB())
	s.ask("three")
	if summary := s.stop(); !strings.Contains(summary, "captured      3") {
		t.Fatalf("capture summary:\n%s", summary)
	}
	local.ServeLlama(llamaC())

	args := []string{"served", "--config", s.config, "--store", s.store, "--state-dir", s.state}
	code, stdout, stderr := run(t, noEnv, args...)
	if code != exit.OK {
		t.Fatalf("served: exit %d\n%s\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"local", "gemma-4b", "g.gguf", "b300-cccc", "q4.gguf", "q8.gguf", "2 cases", "1 case"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("served does not print %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout+stderr, "someone") {
		t.Errorf("the directory of the model file was printed:\n%s", stdout)
	}

	code, stdout, stderr = run(t, noEnv, append(args, "--json")...)
	if code != exit.OK {
		t.Fatalf("served --json: exit %d\n%s", code, stderr)
	}
	var doc struct {
		Routes []struct {
			Route    string             `json:"route"`
			Identity *model.ServedModel `json:"identity"`
			Error    string             `json:"error"`
		} `json:"routes"`
		Stored []struct {
			Identity model.ServedModel `json:"identity"`
			Cases    int               `json:"cases"`
		} `json:"stored"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if len(doc.Routes) != 1 || doc.Routes[0].Route != "local" || doc.Routes[0].Identity == nil || doc.Routes[0].Identity.FileBase != "g.gguf" {
		t.Errorf("routes %+v", doc.Routes)
	}
	if len(doc.Stored) != 2 || doc.Stored[0].Identity.FileBase != "q4.gguf" || doc.Stored[0].Cases != 2 || doc.Stored[1].Identity.FileBase != "q8.gguf" || doc.Stored[1].Cases != 1 {
		t.Errorf("stored %+v", doc.Stored)
	}
	if n := len(hosted.Requests()); n != 0 {
		t.Errorf("the hosted route was sent %d requests", n)
	}

	// A server that is down is reported, and the stored identities are
	// still listed.
	local.Close()
	code, stdout, _ = run(t, noEnv, args...)
	if code != exit.OK || !strings.Contains(stdout, "could not be read") || !strings.Contains(stdout, "q4.gguf") {
		t.Errorf("with the server down: exit %d\n%s", code, stdout)
	}
}
