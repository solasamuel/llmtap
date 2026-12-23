package cli

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/store"
)

// TC-249, end to end: cases, replies and the cap check on a free route.
// A free route's cases cost $0.00 (free route), never unknown, and a
// cost cap needs no --allow-unknown-cost for them; a case with the same
// model from another route still has no price (AC14.4.1).
func TestFreeRouteCostsNothing(t *testing.T) {
	local, plain := fakellm.New(t), fakellm.New(t)
	local.ServeLlama(llamaA())
	plain.ServeLlama(llamaA())
	config := llamaConfig(local, fmt.Sprintf(`    price: free
  - name: plain
    prefix: /plain
    upstream: %s
    auth: none
`, plain.URL))
	s := startRouted(t, config, nil)
	s.ask("one")
	s.ask("two")
	if code := s.post("/plain/v1/chat/completions", `{"model":"qwen-requested","messages":[{"role":"user","content":"three"}]}`, nil); code != 200 {
		t.Fatalf("status %d", code)
	}
	s.settle(3)
	// A stream without usage: no token counts, and still free.
	if code := s.post("/local/v1/chat/completions", `{"model":"qwen-requested","stream":true,"messages":[{"role":"user","content":"four"}]}`, nil); code != 200 {
		t.Fatalf("status %d", code)
	}
	if summary := s.stop(); !strings.Contains(summary, "captured      4") {
		t.Fatalf("capture summary:\n%s", summary)
	}

	listed := casesJSON(t, s.store, "--config", s.config)
	for i, wantFree := range []bool{true, true, false, true} {
		cost, isNumber := listed[i]["cost_usd"].(float64)
		if wantFree && (!isNumber || cost != 0) {
			t.Errorf("case %d on the free route: cost_usd %v, want 0", i+1, listed[i]["cost_usd"])
		}
		if !wantFree && listed[i]["cost_usd"] != nil {
			t.Errorf("case %d on a priced route with an unlisted model: cost_usd %v, want null", i+1, listed[i]["cost_usd"])
		}
	}
	for id, want := range map[string]string{"1": "$0.00 (free route)", "4": "$0.00 (free route)", "3": "unknown"} {
		_, stdout, _ := run(t, noEnv, "cases", "show", id, "--config", s.config, "--store", s.store)
		if !strings.Contains(stdout, want) {
			t.Errorf("cases show %s does not say %q:\n%s", id, want, stdout)
		}
	}
	_, stdout, _ := run(t, noEnv, "stats", "--config", s.config, "--store", s.store)
	if !strings.Contains(stdout, "free route") {
		t.Errorf("stats does not say the free cases are free:\n%s", stdout)
	}

	// The cap check: the free cases pass, the unpriced one does not.
	before := chats(local) + chats(plain)
	code, _, stderr := s.replay("--baseline", "--max-cost", "1")
	if code != exit.Usage || !strings.Contains(stderr, "qwen-requested") || chats(local)+chats(plain) != before {
		t.Errorf("a cap over an unpriced case: exit %d, want 2 naming the model, nothing sent\n%s", code, stderr)
	}
	code, stdout, stderr = s.replay("--baseline", "--max-cost", "1", "--ids", "1,2,4")
	if code != exit.OK {
		t.Fatalf("a cap over free cases: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "$0.00 (free route)") || strings.Contains(stdout, "unknown") {
		t.Errorf("the report does not show the replies as free:\n%s", stdout)
	}
	rig := &replayRig{t: t, state: s.state}
	_, results := rig.last()
	for _, res := range results {
		if res.CostUSD == nil || *res.CostUSD != 0 || !res.Free {
			t.Errorf("case %d: cost %v free %v", res.CaseID, res.CostUSD, res.Free)
		}
	}
	_, stdout, _ = s.replay("--baseline", "--dry-run", "--ids", "1,2,4")
	if !strings.Contains(stdout, "$0.00 (free route)") {
		t.Errorf("the dry run does not show the cost as free:\n%s", stdout)
	}
}

// overlaps is the highest number of the fake's requests, among those
// keep selects, that were being served at the same moment.
func overlaps(s *fakellm.Server, keep func(fakellm.Request) bool) int {
	type edge struct {
		at    time.Time
		delta int
	}
	var edges []edge
	for _, r := range s.Requests() {
		if keep(r) && !r.EndedAt.IsZero() {
			edges = append(edges, edge{r.DoneAt, 1}, edge{r.EndedAt, -1})
		}
	}
	// Ends before starts at the same instant.
	for i := 1; i < len(edges); i++ {
		for j := i; j > 0 && (edges[j].at.Before(edges[j-1].at) || (edges[j].at.Equal(edges[j-1].at) && edges[j].delta < edges[j-1].delta)); j-- {
			edges[j], edges[j-1] = edges[j-1], edges[j]
		}
	}
	highest, now := 0, 0
	for _, e := range edges {
		now += e.delta
		highest = max(highest, now)
	}
	return highest
}

// TC-250: a route's concurrency and timeout apply to its cases. The
// concurrency used is the lower of the route's setting and the slots the
// server says it has; a case that outlasts the timeout fails as a
// timeout after one attempt and the others complete (AC14.4.2).
func TestRouteConcurrencyAndTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		slots int
		route string
	}{
		"capped by the server's slots":      {1, "    concurrency: 4\n    timeout: 300ms\n"},
		"capped by the route's concurrency": {4, "    concurrency: 1\n    timeout: 300ms\n"},
	} {
		t.Run(name, func(t *testing.T) {
			local := fakellm.New(t)
			serving := llamaA()
			serving.Slots = tc.slots
			local.ServeLlama(serving)
			s := captured(t, local, 6, tc.route)
			serving.DecodeRate = 100 // each answer now takes a few tens of milliseconds
			local.ServeLlama(serving)
			const slow = "question number 3"
			local.Respond(func(r fakellm.Request) *fakellm.Response {
				if r.Method == "POST" && strings.Contains(string(r.Body), slow) {
					return &fakellm.Response{Body: fakellm.OpenAIChat("too late"), Delay: 2 * time.Second}
				}
				return nil
			})
			recorded := len(local.Requests())
			code, stdout, stderr := s.replay("--baseline", "--concurrency", "4")
			rig := &replayRig{t: t, state: s.state}
			run, results := rig.last()
			// A case that could not be replayed fails the gate: exit 3.
			if code != exit.Runtime || run.Status != store.RunComplete || len(results) != 6 {
				t.Fatalf("exit %d, run %s, %d results\n%s\n%s", code, run.Status, len(results), stdout, stderr)
			}
			timeouts, attempts := 0, 0
			for _, res := range results {
				switch {
				case res.Status == store.ResultOK:
				case res.ErrorKind == "timeout":
					timeouts++
				default:
					t.Errorf("case %d failed as %s: %s", res.CaseID, res.ErrorKind, res.Error)
				}
			}
			for _, r := range local.Requests()[recorded:] {
				if r.Method == "POST" && strings.Contains(string(r.Body), slow) {
					attempts++
				}
			}
			if timeouts != 1 || attempts != 1 {
				t.Errorf("%d timeouts after %d attempts at the slow case, want 1 and 1", timeouts, attempts)
			}
			at := local.Requests()[recorded].DoneAt
			if n := overlaps(local, func(r fakellm.Request) bool {
				return r.Method == "POST" && !r.DoneAt.Before(at) && !strings.Contains(string(r.Body), slow)
			}); n != 1 {
				t.Errorf("%d requests were in flight at once, want 1", n)
			}
		})
	}
}

// TC-251: once a run has taken --max-duration, no new case starts and the
// request in flight is abandoned without a result. The run is incomplete,
// the exit code is 3, and --resume replays exactly the cases that have no
// result (AC14.4.3).
func TestMaxDurationStopsAndResumes(t *testing.T) {
	local := fakellm.New(t)
	serving := llamaA()
	local.ServeLlama(serving)
	s := captured(t, local, 10, "replay:\n  concurrency: 1\n")
	serving.Reply, serving.DecodeRate = "one two three four", 10 // 400 ms an answer
	local.ServeLlama(serving)

	before := chats(local)
	started := time.Now()
	code, stdout, stderr := s.replay("--baseline", "--max-duration", "1s")
	took := time.Since(started)
	if code != exit.Runtime {
		t.Fatalf("exit %d, want 3\n%s\n%s", code, stdout, stderr)
	}
	if took > 3*time.Second {
		t.Errorf("the run took %s with a limit of 1s: the request in flight was waited for", took)
	}
	rig := &replayRig{t: t, state: s.state}
	run, results := rig.last()
	sent := chats(local) - before
	if run.Status != store.RunIncomplete || len(results) == 0 || len(results) >= 10 {
		t.Fatalf("run %s with %d results", run.Status, len(results))
	}
	if sent != len(results)+1 {
		t.Errorf("%d requests sent for %d results: want one more, the one in flight at the limit, with no result", sent, len(results))
	}
	if out := stdout + stderr; !strings.Contains(out, "time limit") || !strings.Contains(out, "--resume") {
		t.Errorf("the output does not say why the run stopped and how to go on:\n%s", out)
	}

	serving.DecodeRate = 0
	local.ServeLlama(serving)
	done, before := len(results), chats(local)
	if code, stdout, stderr := s.replay("--resume", run.ID); code != exit.OK {
		t.Fatalf("resume: exit %d\n%s\n%s", code, stdout, stderr)
	}
	run, results = rig.last()
	if run.Status != store.RunComplete || len(results) != 10 || chats(local)-before != 10-done {
		t.Errorf("resumed run %s, %d results, %d requests sent; want complete, 10, %d", run.Status, len(results), chats(local)-before, 10-done)
	}
	// The limit can come from the configuration or the environment too.
	if code, _, stderr := run2(t, map[string]string{"LLMTAP_MAX_DURATION": "soon"}, s, "--baseline"); code != exit.Usage || !strings.Contains(stderr, "max_duration") {
		t.Errorf("a time limit that is not a duration: exit %d\n%s", code, stderr)
	}
}

func run2(t *testing.T, env map[string]string, s *routedSession, args ...string) (int, string, string) {
	t.Helper()
	return run(t, envOf(env), append([]string{"replay", "--config", s.config, "--store", s.store, "--state-dir", s.state}, args...)...)
}

// TC-252, end to end: --dry-run estimates how long the run will take from
// the timings stored for the served model, and says what it cannot
// estimate (AC14.4.4).
func TestDryRunEstimatesDuration(t *testing.T) {
	local, plain := fakellm.New(t), fakellm.New(t)
	serving := llamaA()
	serving.PrefillRate, serving.DecodeRate, serving.Reply = 400, 40, "one two three four" // 4 words: 100 ms to decode
	local.ServeLlama(serving)
	config := llamaConfig(local, fmt.Sprintf(`  - name: plain
    prefix: /plain
    upstream: %s
    auth: none
`, plain.URL))
	s := startRouted(t, config, nil)
	for _, q := range []string{"one two three four", "five six seven eight"} { // 4 words: 10 ms to read
		s.ask(q)
	}
	if code := s.post("/plain/v1/chat/completions", `{"model":"gpt-x","messages":[{"role":"user","content":"hello"}]}`, nil); code != 200 {
		t.Fatalf("status %d", code)
	}
	s.stop()
	before := len(local.Requests())
	code, stdout, stderr := s.replay("--baseline", "--dry-run")
	if code != exit.OK {
		t.Fatalf("dry run: exit %d\n%s", code, stderr)
	}
	// Two cases at 4/400 + 4/40 seconds each.
	if !strings.Contains(stdout, "estimated duration") || !strings.Contains(stdout, "220ms") || !strings.Contains(stdout, "2 cases") || !strings.Contains(stdout, "unknown for 1") {
		t.Errorf("the dry run does not estimate the duration:\n%s", stdout)
	}
	if len(local.Requests()) != before {
		t.Error("a dry run sent something")
	}
}

// TC-253, end to end: cases on a llama-server route are dispatched in
// prefix order unless the configuration says otherwise; the order is
// stored with the run and the same cases are replayed either way
// (AC14.4.5).
func TestDispatchOrderIsRecorded(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(llamaA())
	s := captured(t, local, 4, "")
	rig := &replayRig{t: t, state: s.state}
	if code, _, stderr := s.replay("--baseline"); code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	prefix, first := rig.last()
	if prefix.DispatchOrder != "prefix" {
		t.Errorf("a llama-server route was replayed in %q order, want prefix", prefix.DispatchOrder)
	}

	byIDConfig := writeConfig(t, llamaConfig(local, "replay:\n  order: default\n"))
	code, _, stderr := run(t, noEnv, "replay", "--config", byIDConfig, "--store", s.store, "--state-dir", s.state, "--baseline")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	byID, second := rig.last()
	if byID.DispatchOrder != "default" || len(first) != 4 || len(second) != 4 || fmt.Sprint(byID.CaseIDs) != fmt.Sprint(prefix.CaseIDs) {
		t.Errorf("order %q, %d and %d results, cases %v and %v", byID.DispatchOrder, len(first), len(second), prefix.CaseIDs, byID.CaseIDs)
	}
}
