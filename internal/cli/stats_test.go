package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
)

type statsOut struct {
	Models []struct {
		Model        string  `json:"model"`
		Cases        int     `json:"cases"`
		InputTokens  int64   `json:"input_tokens"`
		OutputTokens int64   `json:"output_tokens"`
		CostUSD      float64 `json:"cost_usd"`
		UnknownCost  int     `json:"unknown_cost"`
		LatencyP50Ms int64   `json:"latency_p50_ms"`
		LatencyP95Ms int64   `json:"latency_p95_ms"`
		Streams      int     `json:"streams"`
	} `json:"models"`
	Total struct {
		Cases       int     `json:"cases"`
		InputTokens int64   `json:"input_tokens"`
		CostUSD     float64 `json:"cost_usd"`
		UnknownCost int     `json:"unknown_cost"`
	} `json:"total"`
}

// TC-130: per-model figures of a seeded store. The seed has two cases on
// claude-a and one on claude-b (12 input and 7 output tokens each) and
// one on gpt-a (20 and 5); every call took 840 ms (AC8.4.1).
func TestStats(t *testing.T) {
	path := seedStore(t)
	cfg := writeConfig(t, "pricing:\n  claude-a: {input: 1000000, output: 2000000}\n")
	code, stdout, stderr := run(t, noEnv, "stats", "--store", path, "--config", cfg, "--json")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	var out statsOut
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if len(out.Models) != 3 || out.Models[0].Model != "claude-a" || out.Models[1].Model != "claude-b" || out.Models[2].Model != "gpt-a" {
		t.Fatalf("models: %+v", out.Models)
	}
	a := out.Models[0]
	// 12 input tokens at $1 each and 7 output tokens at $2 each, twice.
	if a.Cases != 2 || a.InputTokens != 24 || a.OutputTokens != 14 || a.CostUSD != 52 || a.UnknownCost != 0 || a.LatencyP50Ms != 840 || a.LatencyP95Ms != 840 || a.Streams != 0 {
		t.Errorf("claude-a: %+v", a)
	}
	if g := out.Models[2]; g.Cases != 1 || g.InputTokens != 20 || g.OutputTokens != 5 || g.UnknownCost != 1 || g.CostUSD != 0 {
		t.Errorf("gpt-a: %+v", g)
	}
	if out.Total.Cases != 4 || out.Total.InputTokens != 56 || out.Total.CostUSD != 52 || out.Total.UnknownCost != 2 {
		t.Errorf("total: %+v", out.Total)
	}

	code, text, _ := run(t, noEnv, "stats", "--store", path, "--config", cfg)
	if code != exit.OK {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"MODEL", "P50", "P95", "claude-a", "$52.00", "840ms", "unknown", "total", "at the prices llmtap has today"} {
		if !strings.Contains(text, want) {
			t.Errorf("stats lacks %q:\n%s", want, text)
		}
	}
}

func TestStatsOnAnEmptyStoreAndWithoutOne(t *testing.T) {
	if code, _, stderr := run(t, noEnv, "stats"); code != exit.Usage || !strings.Contains(stderr, "store") {
		t.Errorf("no store: exit %d\n%s", code, stderr)
	}
	path := seedMany(t, 0)
	code, stdout, _ := run(t, noEnv, "stats", "--store", path)
	if code != exit.OK || !strings.Contains(stdout, "No cases") {
		t.Errorf("empty store: exit %d\n%s", code, stdout)
	}
	code, stdout, _ = run(t, noEnv, "stats", "--store", path, "--json")
	var out statsOut
	if err := json.Unmarshal([]byte(stdout), &out); code != exit.OK || err != nil || out.Models == nil || len(out.Models) != 0 {
		t.Errorf("empty store as JSON: exit %d, %v\n%s", code, err, stdout)
	}
}

// TC-131: stats --run sets what the cases cost and took when they were
// captured beside what they cost and took in the run (AC8.4.2).
func TestStatsForARun(t *testing.T) {
	r := newReplayRig(t)
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if strings.Contains(string(req.Body), "Say hi") {
			return &fakellm.Response{Status: 400, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`)}
		}
		return nil
	})
	cfg := writeConfig(t, "pricing:\n  claude-a: {input: 1000000, output: 2000000}\n  m-next: {input: 2000000, output: 2000000}\n")
	r.run("--model", "m-next", "--filter", "provider=anthropic", "--config", cfg)
	run1, _ := r.last()

	args := []string{"stats", "--store", r.store, "--state-dir", r.state, "--config", cfg, "--run", run1.ID}
	code, text, stderr := run(t, noEnv, args...)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, want := range []string{run1.ID, "CAPTURED", "REPLAYED", "claude-a → m-next", "claude-b → m-next", "2 of 3 cases", "$26.00"} {
		if !strings.Contains(text, want) {
			t.Errorf("stats --run lacks %q:\n%s", want, text)
		}
	}
	code, stdout, _ := run(t, noEnv, append(args, "--json")...)
	var out struct {
		Run      string `json:"run_id"`
		Cases    int    `json:"cases"`
		Compared int    `json:"compared"`
		Models   []struct {
			Model              string `json:"model"`
			ReplayModel        string `json:"replay_model"`
			Captured, Replayed struct {
				Cases        int     `json:"cases"`
				CostUSD      float64 `json:"cost_usd"`
				UnknownCost  int     `json:"unknown_cost"`
				LatencyP50Ms int64   `json:"latency_p50_ms"`
			}
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); code != exit.OK || err != nil {
		t.Fatalf("exit %d, %v\n%s", code, err, stdout)
	}
	if out.Run != run1.ID || out.Cases != 3 || out.Compared != 2 || len(out.Models) != 2 {
		t.Fatalf("comparison: %+v", out)
	}
	// Only case 1 of claude-a was answered: the failed one is in neither column.
	m := out.Models[0]
	if m.Captured.Cases != 1 || m.Replayed.Cases != 1 || m.Captured.CostUSD != 26 || m.Captured.LatencyP50Ms != 840 || m.Replayed.UnknownCost != 0 || m.Replayed.CostUSD <= 0 {
		t.Errorf("claude-a: %+v", m)
	}
	if b := out.Models[1]; b.Captured.UnknownCost != 1 || b.Replayed.Cases != 1 {
		t.Errorf("claude-b: %+v", b)
	}

	if code, _, stderr := run(t, noEnv, "stats", "--store", r.store, "--state-dir", r.state, "--run", "nope"); code != exit.Usage || !strings.Contains(stderr, "llmtap runs") {
		t.Errorf("unknown run: exit %d\n%s", code, stderr)
	}
}
