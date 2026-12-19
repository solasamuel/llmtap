package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/provider"
	"github.com/solasamuel/llmtap/internal/store"
)

// rig is everything one executor test needs.
type rig struct {
	t      *testing.T
	up     *fakellm.Server
	cases  []model.Case
	runs   *store.Runs
	run    store.Run
	client *provider.Client
}

func newRig(t *testing.T, specs ...spec) *rig {
	t.Helper()
	g := goldenWith(t, specs...)
	cases, err := Select(ctx, g, Selection{})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := store.OpenRuns(ctx, filepath.Join(t.TempDir(), "runs.db"), store.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runs.Close() })
	run, err := runs.CreateRun(ctx, store.Run{CaseIDs: idsOf(cases), Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	up := fakellm.New(t)
	base, _ := url.Parse(up.URL)
	return &rig{t: t, up: up, cases: cases, runs: runs, run: run, client: &provider.Client{
		BaseURL: map[string]*url.URL{"anthropic": base, "openai": base},
		Keys:    map[string]string{"anthropic": "test-anthropic-key", "openai": "test-openai-key"},
		Timeout: 5 * time.Second,
		Sleep:   func(ctx context.Context, _ time.Duration) error { return ctx.Err() }, // retries do not wait in tests
	}}
}

func (r *rig) options(o model.Override) Options {
	return Options{Cases: r.cases, Override: o, Adapters: registry, Client: r.client, Runs: r.runs, RunID: r.run.ID, Concurrency: 4}
}

func (r *rig) results() map[int64]store.Result {
	r.t.Helper()
	list, err := r.runs.Results(ctx, r.run.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[int64]store.Result{}
	for _, res := range list {
		out[res.CaseID] = res
	}
	return out
}

// asks reports whether a request to the fake carries the given user text.
func asks(req fakellm.Request, user string) bool {
	return strings.Contains(string(req.Body), `"content":"`+user+`"`)
}

// TC-092 and the plain path: every case is sent once, changed only as the
// override says and never as a stream, and its response is stored
// (AC6.2.4, AC6.3.1).
func TestExecuteReplaysEveryCase(t *testing.T) {
	r := newRig(t,
		spec{system: "Be brief.", user: "one", extra: map[string]any{"temperature": 0.7, "top_k": 40}},
		spec{system: "Be brief.", user: "two", stream: true},
		spec{provider: "openai", model: "gpt-a", system: "Be brief.", user: "three", extra: map[string]any{"stream": true, "stream_options": map[string]any{"include_usage": true}}},
		spec{user: "four"},
	)
	out, err := Execute(ctx, r.options(model.Override{Model: ptr("model-next"), Params: map[string]any{"temperature": json.Number("0"), "top_k": nil}}))
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.RunComplete || out.Stopped != "" || len(out.Errors) != 0 {
		t.Fatalf("outcome: %+v", out)
	}
	if out.Totals.Cases != 4 || out.Totals.Replayed != 4 || out.Totals.ReplayErrors != 0 || out.Totals.UnknownCost != 4 {
		t.Errorf("totals: %+v", out.Totals)
	}

	reqs := r.up.Requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests, want 4", len(reqs))
	}
	seen := map[string]bool{}
	for _, req := range reqs {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(req.Body, &body); err != nil {
			t.Fatalf("request is not JSON: %s", req.Body)
		}
		if string(body["model"]) != `"model-next"` || string(body["temperature"]) != "0" {
			t.Errorf("override not applied: %s", req.Body)
		}
		if _, has := body["top_k"]; has {
			t.Errorf("a deleted parameter was sent: %s", req.Body)
		}
		if s, has := body["stream"]; has && string(s) != "false" {
			t.Errorf("a replay asked for a stream: %s", req.Body)
		}
		if _, has := body["stream_options"]; has {
			t.Errorf("stream options were sent with a request that is not a stream: %s", req.Body)
		}
		switch {
		case req.Path == "/v1/chat/completions":
			if req.Header.Get("Authorization") != "Bearer test-openai-key" || !asks(req, "three") {
				t.Errorf("openai request: %v %s", req.Header, req.Body)
			}
		case req.Path == "/v1/messages":
			if req.Header.Get("X-Api-Key") != "test-anthropic-key" || req.Header.Get("Anthropic-Version") != "2023-06-01" {
				t.Errorf("anthropic headers: %v", req.Header)
			}
		default:
			t.Errorf("unexpected path %s", req.Path)
		}
		seen[string(body["messages"])] = true
	}
	if len(seen) != 4 {
		t.Errorf("the four requests carry %d different conversations", len(seen))
	}
	if !strings.Contains(string(reqs[0].Body)+string(reqs[1].Body)+string(reqs[2].Body)+string(reqs[3].Body), "Be brief.") {
		t.Error("the captured system prompt was not sent")
	}

	results := r.results()
	if len(results) != 4 {
		t.Fatalf("%d results, want 4", len(results))
	}
	for id, res := range results {
		if res.Status != store.ResultOK || res.ErrorKind != "" || res.Error != "" || !json.Valid(res.Response) ||
			!strings.Contains(string(res.Response), "Hello from fakellm") || res.Usage.OutputTokens == 0 || res.CostUSD != nil {
			t.Errorf("result of case %d: %+v", id, res)
		}
	}
	run, err := r.runs.Run(ctx, r.run.ID)
	if err != nil || run.Status != store.RunComplete || run.Totals != out.Totals || run.FinishedAt.IsZero() {
		t.Errorf("run in the store: %+v, %v", run, err)
	}
}

// TC-086: no more than --concurrency requests are in flight (AC6.2.1).
func TestConcurrencyBound(t *testing.T) {
	r := newRig(t, numbered(40, nil)...)
	r.up.Respond(func(fakellm.Request) *fakellm.Response {
		return &fakellm.Response{Delay: 15 * time.Millisecond, Body: fakellm.AnthropicMessage("ok")}
	})
	out, err := Execute(ctx, r.options(model.Override{}))
	if err != nil || out.Totals.Replayed != 40 {
		t.Fatalf("%+v, %v", out, err)
	}
	if got := r.up.MaxInFlight(); got != 4 {
		t.Errorf("at most %d requests were in flight, want exactly the bound of 4", got)
	}

	one := newRig(t, numbered(6, nil)...)
	one.up.Respond(func(fakellm.Request) *fakellm.Response {
		return &fakellm.Response{Delay: 5 * time.Millisecond, Body: fakellm.AnthropicMessage("ok")}
	})
	opts := one.options(model.Override{})
	opts.Concurrency = 1
	if _, err := Execute(ctx, opts); err != nil || one.up.MaxInFlight() != 1 {
		t.Errorf("concurrency 1: max in flight %d, %v", one.up.MaxInFlight(), err)
	}
	// With one worker, cases go out in id order.
	for i, req := range one.up.Requests() {
		if !asks(req, fmt.Sprintf("question %d", i+1)) {
			t.Errorf("request %d is not case %d: %s", i+1, i+1, req.Body)
		}
	}
	opts.Concurrency = 0
	if _, err := Execute(ctx, opts); err == nil {
		t.Error("a concurrency of 0 was accepted")
	}
}

// TC-088 and TC-090: a case that hangs and a case the provider keeps
// failing are recorded as errors with the reason, and every other case
// completes (AC6.2.3, AC6.2.4).
func TestFailingCasesAreIsolated(t *testing.T) {
	r := newRig(t, numbered(12, nil)...)
	r.client.Timeout = 150 * time.Millisecond
	r.client.Retries = 2
	var failures atomic.Int32
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		switch {
		case asks(req, "question 3"):
			return &fakellm.Response{Delay: 3 * time.Second, Body: fakellm.AnthropicMessage("too late")}
		case asks(req, "question 7"):
			failures.Add(1)
			return &fakellm.Response{Status: 500, Body: []byte(`{"type":"error","error":{"type":"api_error","message":"internal error"}}`)}
		case asks(req, "question 9"):
			return &fakellm.Response{Status: 400, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens is too large"}}`)}
		case asks(req, "question 11"):
			return &fakellm.Response{Body: []byte(`{"type":"message","content":"not a list of blocks"`)}
		}
		return nil
	})
	out, err := Execute(ctx, r.options(model.Override{}))
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.RunComplete || out.Totals.Replayed != 8 || out.Totals.ReplayErrors != 4 {
		t.Fatalf("outcome: %+v", out)
	}
	want := map[string]int{"timeout": 1, "server_error": 1, "rejected": 1, "bad_response": 1}
	if fmt.Sprint(out.Errors) != fmt.Sprint(want) {
		t.Errorf("errors by kind: %v, want %v", out.Errors, want)
	}
	if n := failures.Load(); n != 3 {
		t.Errorf("the failing case was sent %d times, want 3 (once and two retries)", n)
	}
	results := r.results()
	for id, check := range map[int64]struct{ kind, mentions string }{
		3: {"timeout", "150ms"}, 7: {"server_error", "internal error"}, 9: {"rejected", "max_tokens is too large"}, 11: {"bad_response", ""},
	} {
		res := results[id]
		if res.Status != store.ResultReplayError || res.ErrorKind != check.kind || !strings.Contains(res.Error, check.mentions) || res.Response != nil {
			t.Errorf("case %d: %+v", id, res)
		}
	}
	for id, res := range results {
		if !slices.Contains([]int64{3, 7, 9, 11}, id) && res.Status != store.ResultOK {
			t.Errorf("case %d did not complete: %+v", id, res)
		}
	}
	if len(results) != 12 {
		t.Errorf("%d results, want one per case", len(results))
	}
}

// A prompt patch that finds nothing in a case's prompt skips that case: it
// is recorded, and no request is sent for it.
func TestPatchThatMatchesNothingSkipsTheCase(t *testing.T) {
	r := newRig(t,
		spec{system: "Be brief.", user: "one"},
		spec{system: "Answer at length.", user: "two"},
		spec{user: "three"},
	)
	out, err := Execute(ctx, r.options(model.Override{PromptPatch: []model.Patch{{Find: "brief", Replace: "terse"}}}))
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.RunComplete || out.Totals.Replayed != 1 || out.Errors["patch_no_match"] != 2 {
		t.Errorf("outcome: %+v", out)
	}
	reqs := r.up.Requests()
	if len(reqs) != 1 || !strings.Contains(string(reqs[0].Body), "Be terse.") {
		t.Errorf("requests: %d", len(reqs))
	}
	if res := r.results()[2]; res.ErrorKind != "patch_no_match" || !strings.Contains(res.Error, "brief") {
		t.Errorf("case 2: %+v", res)
	}
}

// AC6.2.3: cancelling stops the run cleanly. What had completed is kept,
// nothing new starts, and the run is marked incomplete.
func TestCancellationKeepsCompletedResults(t *testing.T) {
	r := newRig(t, numbered(30, nil)...)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var served atomic.Int32
	r.up.Respond(func(fakellm.Request) *fakellm.Response {
		if served.Add(1) == 10 {
			cancel()
		}
		return &fakellm.Response{Delay: 20 * time.Millisecond, Body: fakellm.AnthropicMessage("ok")}
	})
	opts := r.options(model.Override{})
	opts.Concurrency = 2
	start := time.Now()
	out, err := Execute(cctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %v to stop", took)
	}
	if out.Status != store.RunIncomplete || out.Stopped != StoppedInterrupted {
		t.Fatalf("outcome: %+v", out)
	}
	results := r.results()
	if n := len(results); n < 8 || n > 11 {
		t.Errorf("%d results kept; about 8 to 10 had completed when the run was cancelled", n)
	}
	for id, res := range results {
		if res.Status != store.ResultOK {
			t.Errorf("case %d: an interrupted request was stored as a result: %+v", id, res)
		}
	}
	if n := int(served.Load()); n > 12 {
		t.Errorf("%d requests were sent; none should start after the cancellation", n)
	}
	if out.Totals.Cases != 30 || out.Totals.Replayed != len(results) {
		t.Errorf("totals: %+v with %d results", out.Totals, len(results))
	}
	run, _ := r.runs.Run(ctx, r.run.ID)
	if run.Status != store.RunIncomplete {
		t.Errorf("run status in the store: %s", run.Status)
	}

	// Cancelled before it starts: nothing is sent at all.
	r2 := newRig(t, numbered(5, nil)...)
	done, stop := context.WithCancel(ctx)
	stop()
	out, err = Execute(done, r2.options(model.Override{}))
	if err != nil || out.Status != store.RunIncomplete || len(r2.up.Requests()) != 0 {
		t.Errorf("%+v, %v, %d requests", out, err, len(r2.up.Requests()))
	}
}

// AC6.2.1: --rps spaces the requests out.
func TestRateLimit(t *testing.T) {
	r := newRig(t, numbered(8, nil)...)
	opts := r.options(model.Override{})
	opts.RPS = 40 // one every 25ms
	start := time.Now()
	out, err := Execute(ctx, opts)
	if err != nil || out.Totals.Replayed != 8 {
		t.Fatalf("%+v, %v", out, err)
	}
	if took := time.Since(start); took < 150*time.Millisecond {
		t.Errorf("8 requests at 40 a second took %v, want at least 175ms less a little", took)
	}
	reqs := r.up.Requests()
	for i := 1; i < len(reqs); i++ {
		if gap := reqs[i].DoneAt.Sub(reqs[i-1].DoneAt); gap < 10*time.Millisecond {
			t.Errorf("requests %d and %d arrived %v apart", i, i+1, gap)
		}
	}
	opts.RPS = -1
	if _, err := Execute(ctx, opts); err == nil {
		t.Error("a negative rate was accepted")
	}
}

// Cases that already have a result are left alone, and the totals still
// cover the whole run. This is what resuming is built on.
func TestCasesAlreadyDoneAreSkipped(t *testing.T) {
	r := newRig(t, numbered(6, nil)...)
	for _, id := range []int64{2, 5} {
		if err := r.runs.SaveResult(ctx, store.Result{RunID: r.run.ID, CaseID: id, Status: store.ResultOK,
			Response: json.RawMessage(`{"earlier":true}`), Usage: model.Usage{OutputTokens: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	opts := r.options(model.Override{})
	opts.Done = map[int64]bool{2: true, 5: true}
	out, err := Execute(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	reqs := r.up.Requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests, want 4", len(reqs))
	}
	for _, req := range reqs {
		if asks(req, "question 2") || asks(req, "question 5") {
			t.Errorf("a finished case was replayed again: %s", req.Body)
		}
	}
	if out.Status != store.RunComplete || out.Totals.Cases != 6 || out.Totals.Replayed != 6 {
		t.Errorf("outcome: %+v", out)
	}
	if res := r.results()[2]; string(res.Response) != `{"earlier":true}` {
		t.Errorf("the earlier result was replaced: %s", res.Response)
	}
}

func TestProgressIsReported(t *testing.T) {
	r := newRig(t, numbered(9, nil)...)
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if asks(req, "question 4") {
			return &fakellm.Response{Status: 400}
		}
		return nil
	})
	var last Progress
	calls := 0
	opts := r.options(model.Override{})
	opts.Progress = func(p Progress) { // called from one goroutine at a time
		if p.Done < last.Done || p.Total != 9 {
			t.Errorf("progress went from %+v to %+v", last, p)
		}
		last = p
		calls++
	}
	if _, err := Execute(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if calls < 9 || last.Done != 9 || last.Errors != 1 {
		t.Errorf("%d calls, last %+v", calls, last)
	}
}

// If results cannot be written there is no point in going on: the run
// stops with an error instead of spending money on answers it will lose.
func TestStoreFailureStopsTheRun(t *testing.T) {
	r := newRig(t, numbered(20, nil)...)
	if err := r.runs.Close(); err != nil {
		t.Fatal(err)
	}
	opts := r.options(model.Override{})
	opts.Concurrency = 1
	_, err := Execute(ctx, opts)
	if err == nil {
		t.Fatal("no error")
	}
	if n := len(r.up.Requests()); n > 2 {
		t.Errorf("%d requests were sent after the store had failed", n)
	}
	var pe *provider.Error
	if errors.As(err, &pe) {
		t.Errorf("the error blames the provider: %v", err)
	}
}

// TC-096: once the replies so far have cost the cap, no further case is
// started; the run is left incomplete (AC6.4.2).
func TestBudgetCapStopsTheRun(t *testing.T) {
	r := newRig(t, numbered(40, nil)...)
	opts := r.options(model.Override{Model: ptr("priced-model")})
	opts.Concurrency = 2
	opts.MaxCostUSD = 0.10
	opts.Price = func(name string, u model.Usage) (float64, bool) {
		if name != "priced-model" || u.OutputTokens == 0 {
			t.Errorf("priced %q with usage %+v", name, u)
		}
		return 0.01, true
	}
	out, err := Execute(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.RunIncomplete || out.Stopped != StoppedBudget {
		t.Fatalf("outcome: %+v", out)
	}
	// Ten replies reach the cap; with two workers one more may be in flight.
	if n := len(r.up.Requests()); n < 10 || n > 12 {
		t.Errorf("%d requests were sent, want about 10", n)
	}
	results := r.results()
	if len(results) != len(r.up.Requests()) || out.Totals.Replayed != len(results) || out.Totals.UnknownCost != 0 {
		t.Errorf("%d results for %d requests, totals %+v", len(results), len(r.up.Requests()), out.Totals)
	}
	if got, want := out.Totals.ReplayCostUSD, 0.01*float64(len(results)); got < want-1e-9 || got > want+1e-9 || got < 0.10-1e-9 {
		t.Errorf("replay cost %v, want %v", got, want)
	}
	for id, res := range results {
		if res.CostUSD == nil || *res.CostUSD != 0.01 {
			t.Errorf("case %d: cost %v", id, res.CostUSD)
		}
	}

	// A reply whose cost is unknown does not count towards the cap, and
	// is counted as unknown, not as free.
	u := newRig(t, numbered(6, nil)...)
	opts = u.options(model.Override{})
	opts.MaxCostUSD = 0.01
	opts.Price = func(string, model.Usage) (float64, bool) { return 0, false }
	out, err = Execute(ctx, opts)
	if err != nil || out.Status != store.RunComplete || out.Totals.UnknownCost != 6 || out.Totals.ReplayCostUSD != 0 {
		t.Errorf("unknown cost: %+v, %v", out, err)
	}
	opts.MaxCostUSD = -1
	if _, err := Execute(ctx, opts); err == nil {
		t.Error("a negative cap was accepted")
	}
}

// AC6.4.1: the estimate behind --dry-run, from what the cases used when
// they were captured.
func TestEstimate(t *testing.T) {
	g := goldenWith(t,
		spec{user: "one"}, spec{user: "two"},
		spec{user: "three", model: "claude-b"},
		spec{provider: "openai", model: "gpt-a", user: "four"},
	)
	cases, err := Select(ctx, g, Selection{})
	if err != nil {
		t.Fatal(err)
	}
	price := func(name string, u model.Usage) (float64, bool) {
		if name != "claude-a" {
			return 0, false
		}
		return float64(u.InputTokens)*1e-3 + float64(u.OutputTokens)*1e-2, true
	}
	// Each captured case used 100 tokens in and 20 out.
	est := Estimate(cases, model.Override{}, price)
	want := Estimated{Cases: 4, InputTokens: 400, OutputTokens: 80, CostUSD: 2 * (0.1 + 0.2), Priced: 2, Unknown: map[string]int{"claude-b": 1, "gpt-a": 1}}
	if est.Cases != want.Cases || est.InputTokens != want.InputTokens || est.OutputTokens != want.OutputTokens || est.Priced != want.Priced ||
		est.CostUSD < want.CostUSD-1e-9 || est.CostUSD > want.CostUSD+1e-9 || fmt.Sprint(est.Unknown) != fmt.Sprint(want.Unknown) {
		t.Errorf("estimate %+v, want %+v", est, want)
	}
	// With a model override every case is priced as that model.
	est = Estimate(cases, model.Override{Model: ptr("claude-a")}, price)
	if est.Priced != 4 || len(est.Unknown) != 0 || est.CostUSD < 1.2-1e-9 || est.CostUSD > 1.2+1e-9 {
		t.Errorf("with a model override: %+v", est)
	}
	if est := Estimate(cases, model.Override{}, nil); est.Priced != 0 || est.Unknown["claude-a"] != 2 || est.CostUSD != 0 {
		t.Errorf("with no prices: %+v", est)
	}
}
