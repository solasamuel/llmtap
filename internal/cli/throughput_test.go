package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/model"
)

type throughputOut struct {
	Timed        int     `json:"timed"`
	PrefillP50   float64 `json:"prefill_tps_p50"`
	PrefillP95   float64 `json:"prefill_tps_p95"`
	DecodeP50    float64 `json:"decode_tps_p50"`
	DecodeP95    float64 `json:"decode_tps_p95"`
	PromptTokens int64   `json:"prompt_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	CacheShare   float64 `json:"cache_share"`
}

type comparedOut struct {
	Captured     *throughputOut `json:"captured"`
	Replayed     *throughputOut `json:"replayed"`
	PrefillRatio *float64       `json:"prefill_ratio"`
	DecodeRatio  *float64       `json:"decode_ratio"`
}

// TC-254: stats shows, for each model and served identity, the median
// prefill and decode rates, the rate of the slowest 5% of calls and the
// share of prompt tokens that came from the cache, worked out from the
// stored timings; a model with no timings has no throughput row
// (AC14.5.1). That no request or response is read is checked in
// internal/store.
func TestStatsShowsThroughput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cases.db")
	size := int64(2813000000)
	q4 := &model.ServedModel{ServedName: "qwen3.5-4b", FileBase: "q4.gguf", FileSize: &size, Build: "b100-aaaa"}
	q8 := &model.ServedModel{ServedName: "qwen3.5-4b", FileBase: "q8.gguf", FileSize: &size, Build: "b100-aaaa"}
	var cases []model.Case
	// The timings of a case are read from its response, as they are when
	// it is captured.
	add := func(id *model.ServedModel, timings ...model.Timings) {
		for _, tm := range timings {
			req := fmt.Sprintf(`{"model":"qwen3.5-4b","messages":[{"role":"user","content":"question %d"}]}`, len(cases))
			resp := fmt.Sprintf(`{"object":"chat.completion","model":"qwen3.5-4b","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"an answer"}}],`+
				`"usage":{"prompt_tokens":%d,"completion_tokens":%d},"timings":{"prompt_n":%d,"prompt_ms":%g,"predicted_n":%d,"predicted_ms":%g,"cache_n":%d}}`,
				tm.PromptN+tm.CacheN, tm.PredictedN, tm.PromptN, tm.PromptMs, tm.PredictedN, tm.PredictedMs, tm.CacheN)
			c, err := openai.Adapter{}.Normalise([]byte(req), []byte(resp))
			if err != nil {
				t.Fatal(err)
			}
			c.Provider, c.Endpoint, c.CapturedAt, c.LatencyMs, c.ServedModel = "openai", "/v1/chat/completions", time.Now(), 840, id
			cases = append(cases, c)
		}
	}
	// q4: prefill 100 200 300 400 and decode 10 20 30 40 tokens a second;
	// 400 of 1400 prompt tokens from the cache.
	add(q4,
		model.Timings{PromptN: 400, PromptMs: 1000, PredictedN: 40, PredictedMs: 1000},
		model.Timings{PromptN: 100, PromptMs: 1000, PredictedN: 20, PredictedMs: 1000},
		model.Timings{PromptN: 300, PromptMs: 1000, PredictedN: 30, PredictedMs: 1000, CacheN: 300},
		model.Timings{PromptN: 200, PromptMs: 1000, PredictedN: 10, PredictedMs: 1000, CacheN: 100})
	// q8: prefill 50 and 150, decode 5 and 15; nothing from the cache.
	add(q8,
		model.Timings{PromptN: 150, PromptMs: 1000, PredictedN: 15, PredictedMs: 1000},
		model.Timings{PromptN: 50, PromptMs: 1000, PredictedN: 5, PredictedMs: 1000})
	cases = append(cases, seed{provider: "anthropic", model: "claude-a", user: "no timings here", reply: "none", at: time.Now()}.build(t))
	addRaw(t, path, cases...)

	code, stdout, stderr := run(t, noEnv, "stats", "--store", path, "--json")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	var out struct {
		Models []struct {
			Model string `json:"model"`
			Cases int    `json:"cases"`
		} `json:"models"`
		Throughput []struct {
			Model  string             `json:"model"`
			Served *model.ServedModel `json:"served_model"`
			throughputOut
		} `json:"throughput"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if len(out.Models) != 2 || out.Models[1].Model != "qwen3.5-4b" || out.Models[1].Cases != 6 {
		t.Errorf("the per-model figures changed: %+v", out.Models)
	}
	if len(out.Throughput) != 2 {
		t.Fatalf("throughput rows: %s", stdout)
	}
	a, b := out.Throughput[0], out.Throughput[1]
	if a.Model != "qwen3.5-4b" || a.Served == nil || a.Served.FileBase != "q4.gguf" || a.Timed != 4 || a.PrefillP50 != 200 || a.PrefillP95 != 100 ||
		a.DecodeP50 != 20 || a.DecodeP95 != 10 || a.PromptTokens != 1400 || a.CachedTokens != 400 || math.Abs(a.CacheShare-400.0/1400) > 1e-9 {
		t.Errorf("q4: %+v", a)
	}
	if b.Served == nil || b.Served.FileBase != "q8.gguf" || b.Timed != 2 || b.PrefillP50 != 50 || b.PrefillP95 != 50 || b.DecodeP50 != 5 || b.DecodeP95 != 5 || b.CacheShare != 0 {
		t.Errorf("q8: %+v", b)
	}

	code, text, stderr := run(t, noEnv, "stats", "--store", path)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, want := range []string{"SERVED", "PREFILL P50", "PREFILL P95", "DECODE P50", "DECODE P95", "CACHED", "q4.gguf", "q8.gguf", "200.0", "100.0", "20.0", "29%", "50.0", "slowest 5%"} {
		if !strings.Contains(text, want) {
			t.Errorf("stats lacks %q:\n%s", want, text)
		}
	}

	// A store with no timings says nothing about throughput.
	code, plain, _ := run(t, noEnv, "stats", "--store", seedStore(t))
	if code != exit.OK || strings.Contains(plain, "PREFILL") {
		t.Errorf("exit %d; a store with no timings shows throughput:\n%s", code, plain)
	}
}

// TC-255, end to end: cases captured from a server are replayed against
// one half as fast. The report and stats --run set the captured figures
// beside the replayed ones with their ratio, the JSON report has a
// throughput object, and the run still passes: nothing is gated on speed
// (AC14.5.2).
func TestThroughputCapturedAgainstReplayed(t *testing.T) {
	local := fakellm.New(t)
	fast := llamaA()
	fast.PrefillRate, fast.DecodeRate, fast.Reply = 400, 40, "one two three four"
	local.ServeLlama(fast)
	s := captured(t, local, 3, "")
	slow := fast
	slow.PrefillRate, slow.DecodeRate = 200, 20
	local.ServeLlama(slow)

	file := filepath.Join(t.TempDir(), "report.json")
	code, stdout, stderr := s.replay("--baseline", "--report-json", file)
	if code != exit.OK {
		t.Fatalf("a replay at half the speed: exit %d, want 0\n%s\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"throughput, captured: prefill 400", "throughput, replayed: prefill 200", "decode 40", "decode 20", "prefill 0.50x, decode 0.50x"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the report lacks %q:\n%s", want, stdout)
		}
	}
	doc, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Throughput *comparedOut `json:"throughput"`
		Gate       struct {
			Exit int `json:"exit"`
		} `json:"gate"`
	}
	if err := json.Unmarshal(doc, &rep); err != nil {
		t.Fatal(err)
	}
	th := rep.Throughput
	if th == nil || th.Captured == nil || th.Replayed == nil || th.PrefillRatio == nil || th.DecodeRatio == nil ||
		th.Captured.Timed != 3 || th.Replayed.Timed != 3 || th.Captured.PrefillP50 != 400 || th.Replayed.PrefillP50 != 200 ||
		th.Captured.DecodeP50 != 40 || th.Replayed.DecodeP50 != 20 || *th.PrefillRatio != 0.5 || *th.DecodeRatio != 0.5 {
		t.Errorf("JSON report throughput: %s", doc)
	}
	if rep.Gate.Exit != exit.OK {
		t.Errorf("gate exit %d", rep.Gate.Exit)
	}

	rig := &replayRig{t: t, state: s.state}
	last, _ := rig.last()
	args := []string{"stats", "--config", s.config, "--store", s.store, "--state-dir", s.state, "--run", last.ID}
	code, text, stderr := run(t, noEnv, args...)
	if code != exit.OK {
		t.Fatalf("stats --run: exit %d\n%s", code, stderr)
	}
	for _, want := range []string{"PREFILL P50", "DECODE P50", "400.0", "200.0", "40.0", "20.0", "0.50x"} {
		if !strings.Contains(text, want) {
			t.Errorf("stats --run lacks %q:\n%s", want, text)
		}
	}
	code, stdout, _ = run(t, noEnv, append(args, "--json")...)
	var out struct {
		Throughput *comparedOut `json:"throughput"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil || code != exit.OK {
		t.Fatalf("exit %d, %v\n%s", code, err, stdout)
	}
	if th := out.Throughput; th == nil || th.Captured == nil || th.Replayed == nil || th.PrefillRatio == nil || *th.PrefillRatio != 0.5 || th.DecodeRatio == nil || *th.DecodeRatio != 0.5 {
		t.Errorf("stats --run --json throughput: %s", stdout)
	}

	// The rendered report of the stored run says the same.
	code, again, _ := run(t, noEnv, "report", last.ID, "--config", s.config, "--store", s.store, "--state-dir", s.state)
	if code != exit.OK || !strings.Contains(again, "prefill 0.50x, decode 0.50x") {
		t.Errorf("report: exit %d\n%s", code, again)
	}
}
