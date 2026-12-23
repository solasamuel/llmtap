package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/model"
)

func localRoute(local *fakellm.Server, extra string) string {
	return fmt.Sprintf(`routes:
  - name: local
    prefix: /local
    upstream: %s
    auth: none
    strip_credentials: true
%s`, local.URL, extra)
}

// shownCase is `cases show ID --json`.
func shownCase(t *testing.T, store string, id int) model.Case {
	t.Helper()
	code, stdout, stderr := run(t, noEnv, "cases", "show", fmt.Sprint(id), "--store", store, "--json")
	if code != exit.OK {
		t.Fatalf("cases show: exit %d\n%s", code, stderr)
	}
	var c model.Case
	if err := json.Unmarshal([]byte(stdout), &c); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	return c
}

// AC14.2.1 to AC14.2.3, through `record` and `replay`: a streamed
// llama-server exchange is stored with its timings and build, its
// reasoning as a thinking block, and a replayed answer keeps its timings.
// The fake counts a word as a token, reasoning included.
func TestLlamaServerExchangeIsRecordedWithTimings(t *testing.T) {
	local := fakellm.New(t)
	local.ServeLlama(fakellm.Llama{Model: "qwen3.5-4b", Build: "b13556-07fd344e1", Reply: "closed now", Reasoning: "they ask about it"})
	s := startRouted(t, localRoute(local, ""), nil)
	ask := func(q string, usage bool) {
		opts := ""
		if usage {
			opts = `,"stream_options":{"include_usage":true}`
		}
		body := fmt.Sprintf(`{"model":"qwen-requested","stream":true%s,"messages":[{"role":"user","content":%q}]}`, opts, q)
		if code := s.post("/local/v1/chat/completions", body, nil); code != 200 {
			t.Fatalf("status %d", code)
		}
	}
	ask("is the vault open", false)
	ask("is the vault open today please", true)
	if summary := s.stop(); !strings.Contains(summary, "captured      2") {
		t.Fatalf("capture summary:\n%s", summary)
	}

	bare, counted := shownCase(t, s.store, 1), shownCase(t, s.store, 2)
	if bare.Timings == nil || bare.Timings.PromptN != 4 || bare.Timings.PredictedN != 6 || !bare.Usage.Unknown {
		t.Errorf("stream without usage: timings %+v usage %+v", bare.Timings, bare.Usage)
	}
	if counted.Timings == nil || counted.Timings.PromptN != 6 || counted.Usage.Unknown || counted.Usage.InputTokens != 6 || counted.Usage.OutputTokens != 6 {
		t.Errorf("stream with usage: timings %+v usage %+v", counted.Timings, counted.Usage)
	}
	for _, c := range []model.Case{bare, counted} {
		if c.Model != "qwen-requested" {
			t.Errorf("model %q: the requested model is what a case records", c.Model)
		}
		var resp map[string]any
		if err := json.Unmarshal(c.Response, &resp); err != nil || resp["system_fingerprint"] != "b13556-07fd344e1" {
			t.Errorf("the stored response lost the build: %s", c.Response)
		}
		if len(c.Output.Blocks) != 2 || c.Output.Blocks[0].Type != model.BlockThinking || c.Output.Text() != "closed now" {
			t.Errorf("output blocks %+v", c.Output.Blocks)
		}
	}

	code, stdout, stderr := run(t, noEnv, "replay", "--config", s.config, "--store", s.store, "--state-dir", s.state, "--baseline")
	if code != exit.OK {
		t.Fatalf("replay: exit %d\n%s\n%s", code, stdout, stderr)
	}
	rig := &replayRig{t: t, state: s.state}
	_, results := rig.last()
	if len(results) != 2 {
		t.Fatalf("%d results", len(results))
	}
	for _, res := range results {
		if res.Timings == nil || res.Timings.PredictedN != 6 || res.Timings.PromptN == 0 {
			t.Errorf("case %d: replayed timings %+v", res.CaseID, res.Timings)
		}
	}
}
