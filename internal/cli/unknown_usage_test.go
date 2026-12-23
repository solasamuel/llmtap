package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
)

// noUsageSession records two Chat Completions calls to a model priced at
// zero: a stream sent without stream_options.include_usage, which carries
// no usage at all, and a plain call that does. It returns the store and
// the configuration that prices the model.
func noUsageSession(t *testing.T) (store, cfg string) {
	t.Helper()
	cfg = filepath.Join(t.TempDir(), "llmtap.yaml")
	if err := os.WriteFile(cfg, []byte("pricing:\n  local-model:\n    input: 0\n    output: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := startRecording(t, nil, "--config", cfg)
	var stream []fakellm.Chunk
	for _, c := range fakellm.OpenAIStream("Order 7 has shipped.") {
		if !strings.Contains(c.Data, `"usage"`) {
			stream = append(stream, c)
		}
	}
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if strings.Contains(string(req.Body), `"stream":true`) {
			return &fakellm.Response{Chunks: stream}
		}
		return &fakellm.Response{Body: fakellm.OpenAIChat("Order 7 has shipped.")}
	})
	platformPost(t, r, "/v1/chat/completions", `{"model":"local-model","stream":true,"messages":[{"role":"user","content":"Streamed, no usage"}]}`, nil)
	r.settle(1)
	platformPost(t, r, "/v1/chat/completions", `{"model":"local-model","messages":[{"role":"user","content":"Plain, with usage"}]}`, nil)
	if log := r.stop(); !strings.Contains(log, "captured      2") {
		t.Fatalf("capture summary:\n%s", log)
	}
	return storeOf(t, r), cfg
}

// TC-281 and TC-282: a stream without usage is stored with unknown token
// counts; every view says unknown, JSON gives null, and nothing prices
// the case at $0 even though its model costs nothing (AC3.7.1, AC3.7.2).
func TestStreamWithoutUsageIsUnknownEverywhere(t *testing.T) {
	store, cfg := noUsageSession(t)
	out := func(args ...string) string {
		t.Helper()
		code, stdout, stderr := run(t, noEnv, append(args, "--store", store, "--config", cfg)...)
		if code != exit.OK {
			t.Fatalf("%v: exit %d\n%s", args, code, stderr)
		}
		return stdout
	}

	list := out("cases")
	var streamed, plain string
	for _, line := range strings.Split(list, "\n") {
		switch {
		case strings.Contains(line, "Streamed, no usage"):
			streamed = line
		case strings.Contains(line, "Plain, with usage"):
			plain = line
		}
	}
	if !strings.Contains(streamed, "unknown") || strings.Contains(streamed, "0/0") || !strings.Contains(plain, "12/6") {
		t.Errorf("cases:\n%s", list)
	}

	show := out("cases", "show", "1")
	head, _, _ := strings.Cut(show, "--- request ---")
	if !strings.Contains(head, "tokens        unknown") || !strings.Contains(head, "cost          unknown") || strings.Contains(head, "$") {
		t.Errorf("cases show:\n%s", head)
	}
	if head, _, _ := strings.Cut(out("cases", "show", "2"), "--- request ---"); !strings.Contains(head, "input 12, output 6") || !strings.Contains(head, "$0") {
		t.Errorf("cases show of the case with usage:\n%s", head)
	}

	var doc struct {
		Cases []struct {
			ID    int64 `json:"id"`
			Usage struct {
				In  *int64 `json:"input_tokens"`
				Out *int64 `json:"output_tokens"`
			} `json:"usage"`
			Cost *float64 `json:"cost_usd"`
		} `json:"cases"`
	}
	if err := json.Unmarshal([]byte(out("cases", "--json")), &doc); err != nil || len(doc.Cases) != 2 {
		t.Fatalf("cases --json: %v", err)
	}
	for _, c := range doc.Cases {
		switch c.ID {
		case 1:
			if c.Usage.In != nil || c.Usage.Out != nil || c.Cost != nil {
				t.Errorf("case 1 as JSON: usage %v/%v, cost %v; want nulls", c.Usage.In, c.Usage.Out, c.Cost)
			}
		case 2:
			if c.Usage.In == nil || *c.Usage.In != 12 || c.Cost == nil || *c.Cost != 0 {
				t.Errorf("case 2 as JSON: %+v", c)
			}
		}
	}

	stats := out("stats")
	var row string
	for _, line := range strings.Split(stats, "\n") {
		if strings.HasPrefix(line, "local-model") {
			row = line
		}
	}
	// One of the two calls has counts: the sums are of that one, marked as partial.
	for _, want := range []string{"12 +?", "6 +?", "$0 +?"} {
		if !strings.Contains(row, want) {
			t.Errorf("stats row lacks %q:\n%s", want, stats)
		}
	}
	if !strings.Contains(stats, "no token counts") {
		t.Errorf("stats does not explain the mark:\n%s", stats)
	}
	var sdoc struct {
		Total struct {
			Cases        int   `json:"cases"`
			Input        int64 `json:"input_tokens"`
			UnknownUsage int   `json:"unknown_usage"`
			UnknownCost  int   `json:"unknown_cost"`
		} `json:"total"`
	}
	if err := json.Unmarshal([]byte(out("stats", "--json")), &sdoc); err != nil || sdoc.Total.Cases != 2 || sdoc.Total.Input != 12 || sdoc.Total.UnknownUsage != 1 || sdoc.Total.UnknownCost != 1 {
		t.Errorf("stats --json total: %+v, %v", sdoc.Total, err)
	}
}

// TC-282: a cost cap cannot be kept over a case whose size is unknown,
// as over a model with no price (AC3.7.2, D26).
func TestCostCapRefusesCasesWithUnknownUsage(t *testing.T) {
	store, cfg := noUsageSession(t)
	up := fakellm.New(t)
	env := envOf(map[string]string{"OPENAI_API_KEY": replayOpenAIKey})
	replay := func(args ...string) (int, string, string) {
		return run(t, env, append([]string{"replay", "--store", store, "--config", cfg, "--state-dir", filepath.Join(t.TempDir(), "state"),
			"--replay-upstream", up.URL, "--baseline", "--max-cost", "1"}, args...)...)
	}
	code, _, stderr := replay()
	first, _, _ := strings.Cut(stderr, "\n")
	if code != exit.Usage || !strings.Contains(first, "--allow-unknown-cost") || !strings.Contains(first, "no token counts") || len(up.Requests()) != 0 {
		t.Fatalf("exit %d, %d requests\n%s", code, len(up.Requests()), stderr)
	}
	if code, stdout, stderr := replay("--allow-unknown-cost"); code != exit.OK || len(up.Requests()) != 2 {
		t.Errorf("with --allow-unknown-cost: exit %d, %d requests\n%s\n%s", code, len(up.Requests()), stdout, stderr)
	}
	code, stdout, _ := replay("--dry-run", "--allow-unknown-cost")
	if code != exit.OK || !strings.Contains(stdout, "no token counts") {
		t.Errorf("dry run does not say the estimate is partial: exit %d\n%s", code, stdout)
	}
}

// TC-283: a store written before the migration opens once a command that
// writes has upgraded it, keeps its counts, and exports the same bytes
// after a round trip through import (AC3.7.3).
func TestOldStoreSurvivesTheMigration(t *testing.T) {
	dir := t.TempDir()
	old, err := os.ReadFile(repoFile("internal/store/testdata/golden_v1.store"))
	if err != nil {
		t.Fatal(err)
	}
	store, state := filepath.Join(dir, "old.db"), filepath.Join(dir, "state")
	if err := os.WriteFile(store, old, 0o600); err != nil {
		t.Fatal(err)
	}
	llmtap := func(args ...string) string {
		t.Helper()
		code, stdout, stderr := run(t, noEnv, append(args, "--state-dir", state)...)
		if code != exit.OK {
			t.Fatalf("%v: exit %d\n%s", args, code, stderr)
		}
		return stdout
	}
	// A command that only reads says how to upgrade and changes nothing.
	if code, _, stderr := run(t, noEnv, "cases", "--store", store, "--state-dir", state); code != exit.Usage || !strings.Contains(stderr, "older schema") {
		t.Fatalf("reading a v1 store: exit %d\n%s", code, stderr)
	}
	empty := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	llmtap("import", empty, "--store", store) // any command that writes upgrades it

	list := llmtap("cases", "--store", store)
	if strings.Count(list, "12/6") != 2 || strings.Count(list, "0/0") != 1 || strings.Contains(list, "unknown") {
		t.Errorf("counts changed:\n%s", list)
	}
	first, second := filepath.Join(dir, "first.jsonl"), filepath.Join(dir, "second.jsonl")
	llmtap("export", "--store", store, "-o", first)
	llmtap("import", first, "--store", filepath.Join(dir, "new.db"))
	llmtap("export", "--store", filepath.Join(dir, "new.db"), "-o", second)
	a, _ := os.ReadFile(first)
	b, _ := os.ReadFile(second)
	if len(a) == 0 || string(a) != string(b) {
		t.Errorf("export, import, export changed the file:\n%s\n---\n%s", a, b)
	}
}
