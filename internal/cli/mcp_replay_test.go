package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/mcpserver"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// TC-135: replay_regression replays the cases with the new prompt, has
// them judged and returns counts, the regressed case with its reason, the
// cost and the id of the stored run (AC9.2.1).
func TestMCPReplayRegressionReturnsAStructuredResult(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge("Cancel order 7")
	m := startMCP(t, r, nil)
	careful := model.PromptFingerprint(sysCareful)
	res := m.call(mcpserver.ToolReplay, map[string]any{"prompt": "You are terse.", "prompt_id": careful, "model": "claude-sonnet-5-5"})
	var out mcpserver.ReplayOutput
	decodeResult(t, res, &out)

	if out.Verdict != mcpserver.VerdictRegressed || out.Status != store.RunComplete {
		t.Errorf("verdict %q, status %q", out.Verdict, out.Status)
	}
	if c := out.Counts; c.Cases != 2 || c.Replayed != 2 || c.Regressed != 1 || c.Equivalent != 1 {
		t.Errorf("counts %+v", c)
	}
	if len(out.Regressed) != 1 || out.Regressed[0].CaseID != 2 || out.Regressed[0].Reason != "Does not say where the parcel is." ||
		out.Regressed[0].Score == nil || *out.Regressed[0].Score != 0.15 || out.Regressed[0].Model != "claude-sonnet-5-5" ||
		out.Regressed[0].Original != "Cancelled." || out.Regressed[0].New != "A new answer." {
		t.Errorf("regressed %+v", out.Regressed)
	}
	if out.Cost.ReplayUSD <= 0 || out.Cost.JudgeUSD <= 0 || out.Cost.TotalUSD != out.Cost.ReplayUSD+out.Cost.JudgeUSD {
		t.Errorf("cost %+v", out.Cost)
	}
	run, results := r.last()
	if out.RunID == "" || run.ID != out.RunID || len(results) != 2 || run.JudgeModel == "" || run.Override.Prompt == nil {
		t.Errorf("run %+v with %d results; result names run %q", run, len(results), out.RunID)
	}
	for _, want := range []string{"REGRESSED", "case 2", "Does not say where the parcel is.", out.RunID} {
		if !strings.Contains(resultText(res), want) {
			t.Errorf("the text lacks %q:\n%s", want, resultText(res))
		}
	}
	replays, judged := r.calls()
	if len(replays) != 2 || len(judged) != 2 {
		t.Fatalf("%d replays and %d judge calls, want 2 and 2", len(replays), len(judged))
	}
	for _, req := range replays {
		if !strings.Contains(string(req.Body), `"system":"You are terse."`) || !strings.Contains(string(req.Body), "claude-sonnet-5-5") {
			t.Errorf("the change was not applied: %s", req.Body)
		}
	}
	// The report a command would print stays off stdout.
	sc := bufio.NewScanner(strings.NewReader(m.stdout.String()))
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		if !json.Valid(sc.Bytes()) {
			t.Errorf("stdout line is not JSON: %q", sc.Text())
		}
	}

	// A change that regresses nothing passes; a patch edits each prompt.
	r.scriptJudge()
	res = m.call(mcpserver.ToolReplay, map[string]any{
		"prompt_patch": []any{map[string]any{"find": "careful", "replace": "thorough"}}, "model": "claude-sonnet-5-5",
		"filter": map[string]any{"tag": "smoke"},
	})
	decodeResult(t, res, &out)
	if out.Verdict != mcpserver.VerdictPass || out.Counts.Cases != 2 || len(out.Regressed) != 0 || !strings.HasPrefix(resultText(res), "PASS") {
		t.Errorf("a clean run: %+v\n%s", out, resultText(res))
	}
}

// TC-136: the caps on cases and on cost are the server's, and no argument
// lifts them (AC9.2.2).
func TestMCPReplayCapsCannotBeExceeded(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge()
	m := startMCP(t, r, nil, "--max-cases", "2")
	patch := []any{map[string]any{"find": "assistant", "replace": "helper"}}
	res := m.call(mcpserver.ToolReplay, map[string]any{"prompt_patch": patch, "model": "claude-sonnet-5-5", "limit": 10000})
	var out mcpserver.ReplayOutput
	decodeResult(t, res, &out)
	if replays, _ := r.calls(); len(replays) != 2 || out.Counts.Cases != 2 {
		t.Errorf("%d replays, counts %+v; want 2 under a cap of 2", len(replays), out.Counts)
	}
	if !strings.Contains(strings.Join(out.Notes, "\n"), "mcp.max_cases") {
		t.Errorf("notes %v do not state the cap", out.Notes)
	}
	for _, arg := range []string{"max_cost", "max_cost_usd", "max_cases", "allow_unknown_cost", "concurrency"} {
		before := len(r.up.Requests())
		if res := m.call(mcpserver.ToolReplay, map[string]any{"prompt_patch": patch, arg: 1000}); !res.IsError || len(r.up.Requests()) != before {
			t.Errorf("argument %s was accepted: %s", arg, resultText(res))
		}
	}
}

func TestMCPReplayStopsAtTheCostCap(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge()
	// A dollar a token: every reply costs far more than the cap of $30
	// allows twice over.
	cfg := writeConfig(t, "pricing:\n  m-next:\n    input: 1000000\n    output: 1000000\n")
	m := startMCP(t, r, nil, "--config", cfg, "--max-cost", "30", "--concurrency", "1")
	patch := []any{map[string]any{"find": "assistant", "replace": "helper"}}
	res := m.call(mcpserver.ToolReplay, map[string]any{"prompt_patch": patch, "model": "m-next"})
	var out mcpserver.ReplayOutput
	decodeResult(t, res, &out)
	replays, _ := r.calls()
	if len(replays) > 2 || out.Status != store.RunIncomplete || out.Verdict != mcpserver.VerdictInconclusive || out.Counts.NotAttempted == 0 {
		t.Errorf("%d replays, %+v", len(replays), out)
	}
	if notes := strings.Join(out.Notes, "\n"); !strings.Contains(notes, "cost cap") || !strings.Contains(notes, "$30.00") || !strings.Contains(notes, "mcp.max_cost_usd") {
		t.Errorf("notes %v do not state the cost cap", out.Notes)
	}

	// A cap cannot be kept on a model with no price, so the call is refused
	// before anything is sent.
	before := len(r.up.Requests())
	res = m.call(mcpserver.ToolReplay, map[string]any{"prompt_patch": patch, "model": "m-unpriced"})
	if !res.IsError || !strings.Contains(resultText(res), "m-unpriced") || !strings.Contains(resultText(res), "pricing:") || len(r.up.Requests()) != before {
		t.Errorf("an unpriced model under a cap: isError %v, %s", res.IsError, resultText(res))
	}
	if strings.Contains(resultText(res), "--allow-unknown-cost") {
		t.Errorf("the error names a command-line flag an agent cannot use: %s", resultText(res))
	}
}

// TC-137: progress is reported while a run goes on, and cancelling the
// call stops it: nothing more is sent, and what was done is kept
// (AC9.2.3).
func TestMCPReplayProgressAndCancellation(t *testing.T) {
	r := newReplayRig(t)
	var replays atomic.Int32
	judge := judgeScript()
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if isJudgeCall(req) {
			return judge(req)
		}
		if replays.Add(1) >= 2 {
			return &fakellm.Response{Delay: 30 * time.Second, Body: fakellm.AnthropicMessage("too late")}
		}
		return judge(req)
	})
	progress := make(chan *mcp.ProgressNotificationParams, 16)
	m := startMCP(t, r, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) { progress <- req.Params },
	}, "--concurrency", "1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		params := &mcp.CallToolParams{Name: mcpserver.ToolReplay, Arguments: map[string]any{
			"prompt_patch": []any{map[string]any{"find": "assistant", "replace": "helper"}}, "model": "claude-sonnet-5-5",
			"filter": map[string]any{"text": "o"}, // cases 1 to 3
		}}
		params.SetProgressToken("p1")
		_, err := m.cs.CallTool(ctx, params)
		done <- err
	}()
	select {
	case p := <-progress:
		if p.Progress != 1 || p.Total != 3 || p.ProgressToken != "p1" {
			t.Errorf("progress %+v, want 1 of 3 with the token", p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no progress notification")
	}
	for deadline := time.Now().Add(10 * time.Second); replays.Load() < 2; {
		if time.Now().After(deadline) {
			t.Fatal("the second case was never sent")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("the cancelled call returned no error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled call did not return")
	}
	// The run ends as incomplete with the one finished case, and the third
	// case is never sent.
	deadline := time.Now().Add(10 * time.Second)
	for {
		run, results := r.last()
		if run.Status == store.RunIncomplete {
			if len(results) != 1 {
				t.Errorf("%d results kept, want 1", len(results))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run is still %q", run.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n := replays.Load(); n != 2 {
		t.Errorf("%d cases were sent, want 2: the third must not start after the cancel", n)
	}
	// The server is still there, and the next replay is not blocked.
	if res := m.call(mcpserver.ToolCases, map[string]any{}); res.IsError {
		t.Errorf("after a cancel: %s", resultText(res))
	}
}

// TC-138: one prompt for cases with several system prompts is refused
// with the fingerprints to choose from (AC9.2.4). Other things an agent
// can put right are error results too.
func TestMCPReplayErrorsTheAgentCanAct(t *testing.T) {
	r := newReplayRig(t)
	m := startMCP(t, r, nil)
	res := m.call(mcpserver.ToolReplay, map[string]any{"prompt": "You are terse.", "model": "claude-sonnet-5-5"})
	if !res.IsError {
		t.Fatalf("an ambiguous prompt was accepted: %s", resultText(res))
	}
	for _, want := range []string{model.PromptFingerprint(sysCareful), model.PromptFingerprint(sysCareless), model.NoPrompt, "prompt_id", "prompt_patch"} {
		if !strings.Contains(resultText(res), want) {
			t.Errorf("the error lacks %q:\n%s", want, resultText(res))
		}
	}
	if strings.Contains(resultText(res), "--prompt") {
		t.Errorf("the error names command-line flags:\n%s", resultText(res))
	}
	for name, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"no match":       {map[string]any{"prompt": "x", "filter": map[string]any{"text": "no such text anywhere"}}, "no cases"},
		"unknown prompt": {map[string]any{"prompt": "x", "prompt_id": "feedfeedfeed"}, "no cases"},
		"empty model":    {map[string]any{"prompt": "x", "model": " "}, "model"},
	} {
		if res := m.call(mcpserver.ToolReplay, tc.args); !res.IsError || !strings.Contains(resultText(res), tc.want) {
			t.Errorf("%s: isError %v, %q; want an error with %q", name, res.IsError, resultText(res), tc.want)
		}
	}
	r.nothingSent("refused calls")

	// Without the key the provider needs, the error names the variable.
	r2 := newReplayRig(t)
	delete(r2.env, "ANTHROPIC_API_KEY")
	m2 := startMCP(t, r2, nil)
	res = m2.call(mcpserver.ToolReplay, map[string]any{"prompt": "x", "prompt_id": model.PromptFingerprint(sysCareful), "model": "claude-sonnet-5-5"})
	if !res.IsError || !strings.Contains(resultText(res), "ANTHROPIC_API_KEY") {
		t.Errorf("a missing key: isError %v, %s", res.IsError, resultText(res))
	}
	r2.nothingSent("missing key")
}
