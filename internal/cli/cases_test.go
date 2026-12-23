package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
	"github.com/solasamuel/llmtap/internal/store"
)

// testEngine is a redaction engine like record's, with a fixed salt.
func testEngine(t *testing.T) *redact.Engine {
	t.Helper()
	adapters := adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}
	e, err := redact.New(redact.Options{
		Salt: bytes.Repeat([]byte{0x5a}, 32),
		Normalise: func(provider string, req, resp []byte) (model.Case, error) {
			ad, _ := adapters.ByName(provider)
			return ad.Normalise(req, resp)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

type seed struct {
	provider, model, system, user, reply string
	at                                   time.Time
	tags                                 []string
}

func (s seed) redacted(t *testing.T, e *redact.Engine) redact.Redacted {
	t.Helper()
	r, err := e.Apply(s.build(t))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// build is the case as captured, before redaction.
func (s seed) build(t *testing.T) model.Case {
	t.Helper()
	var req, resp map[string]any
	endpoint := "/v1/messages"
	if s.provider == "openai" {
		endpoint = "/v1/chat/completions"
		req = map[string]any{"model": s.model, "messages": []any{
			map[string]any{"role": "system", "content": s.system}, map[string]any{"role": "user", "content": s.user}}}
		resp = map[string]any{"object": "chat.completion", "model": s.model, "usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 5},
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": s.reply}}}}
	} else {
		req = map[string]any{"model": s.model, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": s.user}}}
		if s.system != "" {
			req["system"] = s.system
		}
		resp = map[string]any{"type": "message", "role": "assistant", "model": s.model, "stop_reason": "end_turn",
			"content": []any{map[string]any{"type": "text", "text": s.reply}}, "usage": map[string]any{"input_tokens": 12, "output_tokens": 7}}
	}
	// Not json.Marshal: providers do not HTML-escape, and it would.
	reqJSON, _ := jsonx.Marshal(req)
	respJSON, _ := jsonx.Marshal(resp)
	ad, _ := adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}.ByName(s.provider)
	c, err := ad.Normalise(reqJSON, respJSON)
	if err != nil {
		t.Fatal(err)
	}
	c.Provider, c.Endpoint, c.CapturedAt, c.LatencyMs, c.TTFBMs = s.provider, endpoint, s.at, 840, 210
	return c
}

// rawCase builds a case from a request and a response as a provider's
// API would carry them, for requests the seed type cannot express.
func rawCase(t *testing.T, req, resp string) model.Case {
	const provider = "anthropic"
	t.Helper()
	ad, _ := adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}.ByName(provider)
	c, err := ad.Normalise([]byte(req), []byte(resp))
	if err != nil {
		t.Fatal(err)
	}
	c.Provider, c.Endpoint, c.CapturedAt, c.LatencyMs = provider, "/v1/messages", time.Now(), 500
	if provider == "openai" {
		c.Endpoint = "/v1/chat/completions"
	}
	return c
}

// addRaw appends cases to a store, through redaction like any other.
func addRaw(t *testing.T, path string, cases ...model.Case) {
	t.Helper()
	g, err := store.OpenGolden(context.Background(), path, store.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine(t)
	for _, c := range cases {
		r, err := e.Apply(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.SaveCase(context.Background(), r, store.SaveOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
}

const (
	sysCareful  = "You are a careful assistant. Answer in one sentence and never guess; say so plainly when you do not know."
	sysCareless = "You are a careless assistant."
)

// seedStore writes a golden store with four cases, ids 1 to 4, and
// returns its path.
func seedStore(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cases.db")
	g, err := store.OpenGolden(context.Background(), path, store.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine(t)
	now := time.Now()
	for _, s := range []seed{
		{"anthropic", "claude-a", sysCareful, "Where is my parcel?", "On its way.", now.Add(-72 * time.Hour), []string{"smoke"}},
		{"anthropic", "claude-b", sysCareful, "Cancel order 7", "Cancelled.", now.Add(-48 * time.Hour), []string{"billing", "smoke"}},
		{"openai", "gpt-a", sysCareless, "Refund half of it", "Refunded <half> & done.", now.Add(-2 * time.Hour), nil},
		{"anthropic", "claude-a", "", "Say hi", "Hi.", now.Add(-time.Hour), nil},
	} {
		if _, err := g.SaveCase(context.Background(), s.redacted(t, e), store.SaveOptions{Tags: s.tags}); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

type listOut struct {
	Total  int              `json:"total"`
	Offset int              `json:"offset"`
	Cases  []map[string]any `json:"cases"`
}

func listJSON(t *testing.T, path string, args ...string) listOut {
	t.Helper()
	code, stdout, stderr := run(t, noEnv, append([]string{"cases", "--store", path, "--json"}, args...)...)
	if code != exit.OK {
		t.Fatalf("cases %v: exit %d\n%s", args, code, stderr)
	}
	var out listOut
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("cases --json did not print the documented shape: %v\n%s", err, stdout)
	}
	return out
}

func listedIDs(l listOut) []int {
	var out []int
	for _, c := range l.Cases {
		out = append(out, int(c["id"].(float64)))
	}
	return out
}

// TC-075: `llmtap cases` prints a table or JSON of the documented shape,
// and `cases show` prints the request and the response (AC5.3.2).
func TestCasesTableAndJSON(t *testing.T) {
	path := seedStore(t)
	before, _ := os.ReadFile(path)

	code, stdout, stderr := run(t, noEnv, "cases", "--store", path)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("the table has %d lines, want a header and 4 cases:\n%s", len(lines), stdout)
	}
	for _, col := range []string{"ID", "CAPTURED", "PROVIDER", "MODEL", "PROMPT", "HITS", "TAGS", "INPUT"} {
		if !strings.Contains(lines[0], col) {
			t.Errorf("the header lacks %s: %s", col, lines[0])
		}
	}
	for _, want := range []string{"anthropic", "claude-b", model.PromptFingerprint(sysCareful), "billing,smoke", "Cancel order 7"} {
		if !strings.Contains(lines[2], want) {
			t.Errorf("row 2 lacks %q: %s", want, lines[2])
		}
	}
	if !strings.Contains(lines[4], model.NoPrompt) {
		t.Errorf("row 4 does not show that it has no prompt: %s", lines[4])
	}

	all := listJSON(t, path)
	if all.Total != 4 || len(all.Cases) != 4 {
		t.Fatalf("total %d, %d cases", all.Total, len(all.Cases))
	}
	// The documented shape, key for key.
	var keys []string
	for k := range all.Cases[2] {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	want := []string{"captured_at", "copy", "cost_usd", "endpoint", "hit_count", "id", "input_preview", "latency_ms", "model", "output_preview",
		"prompt_fp", "provider", "request_hash", "route", "served_model", "stream", "tags", "ttfb_ms", "usage"}
	if !slices.Equal(keys, want) {
		t.Errorf("keys of a listed case:\n got %v\nwant %v", keys, want)
	}
	third := all.Cases[2]
	if third["provider"] != "openai" || third["model"] != "gpt-a" || third["input_preview"] != "Refund half of it" ||
		third["output_preview"] != "Refunded <half> & done." || third["cost_usd"] != nil || third["hit_count"] != 1.0 ||
		third["prompt_fp"] != model.PromptFingerprint(sysCareless) {
		t.Errorf("third case: %v", third)
	}
	if tags, ok := all.Cases[3]["tags"].([]any); !ok || len(tags) != 0 {
		t.Errorf("tags of an untagged case = %v, want an empty list", all.Cases[3]["tags"])
	}
	if usage := third["usage"].(map[string]any); usage["input_tokens"] != 20.0 || usage["output_tokens"] != 5.0 {
		t.Errorf("usage = %v", usage)
	}
	if _, err := time.Parse(time.RFC3339Nano, third["captured_at"].(string)); err != nil {
		t.Errorf("captured_at: %v", err)
	}

	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Error("listing cases changed the store")
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("listing cases left files beside the store: %v", entries)
	}
}

func TestCasesFilters(t *testing.T) {
	path := seedStore(t)
	for _, tt := range []struct {
		args []string
		want []int
	}{
		{[]string{"--provider", "openai"}, []int{3}},
		{[]string{"--model", "claude-a"}, []int{1, 4}},
		{[]string{"--prompt", model.PromptFingerprint(sysCareful)}, []int{1, 2}},
		{[]string{"--prompt", "none"}, []int{4}},
		{[]string{"--tag", "billing"}, []int{2}},
		{[]string{"--text", "PARCEL"}, []int{1}},
		{[]string{"--text", "'; DROP TABLE cases;--"}, nil},
		{[]string{"--id", "4,1"}, []int{1, 4}},
		{[]string{"--id", "2", "--id", "3"}, []int{2, 3}},
		{[]string{"--since", "24h"}, []int{3, 4}},
		{[]string{"--until", "24h"}, []int{1, 2}},
		{[]string{"--since", "3d12h", "--until", "90m"}, []int{1, 2, 3}},
		{[]string{"--since", time.Now().Add(-50 * time.Hour).Format(time.RFC3339)}, []int{2, 3, 4}},
		{[]string{"--since", "2020-01-01", "--until", "2020-12-31"}, nil},
		{[]string{"--limit", "2"}, []int{1, 2}},
		{[]string{"--limit", "2", "--offset", "3"}, []int{4}},
		{[]string{"--limit", "0"}, []int{1, 2, 3, 4}},
		{[]string{"--model", "claude-a", "--tag", "smoke", "--text", "parcel"}, []int{1}},
	} {
		got := listJSON(t, path, tt.args...)
		if !slices.Equal(listedIDs(got), tt.want) {
			t.Errorf("cases %v: ids %v, want %v", tt.args, listedIDs(got), tt.want)
		}
	}
	// total counts every match, not just the page; the table says when
	// there is more than it shows.
	if got := listJSON(t, path, "--limit", "1", "--offset", "1", "--provider", "anthropic"); got.Total != 3 || got.Offset != 1 {
		t.Errorf("total %d, offset %d", got.Total, got.Offset)
	}
	_, stdout, stderr := run(t, noEnv, "cases", "--store", path, "--limit", "1")
	if !strings.Contains(stderr, "1 of 4") || strings.Contains(stdout, "of 4") {
		t.Errorf("stdout %q\nstderr %q", stdout, stderr)
	}
	code, stdout, stderr := run(t, noEnv, "cases", "--store", path, "--model", "no-such-model")
	if code != exit.OK || stdout != "" || !strings.Contains(stderr, "no cases") {
		t.Errorf("nothing matches: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	for _, bad := range [][]string{
		{"--since", "yesterday-ish"}, {"--until", "12 parsecs"}, {"--limit", "-1"}, {"--offset", "-2"}, {"--id", "seven"}, {"extra"},
	} {
		code, stdout, stderr := run(t, noEnv, append([]string{"cases", "--store", path}, bad...)...)
		if code != exit.Usage || stdout != "" {
			t.Errorf("cases %v: exit %d, stdout %q, stderr %q", bad, code, stdout, stderr)
		}
	}
}

func TestCasesShow(t *testing.T) {
	path := seedStore(t)
	code, stdout, stderr := run(t, noEnv, "cases", "show", "3", "--store", path)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, want := range []string{
		"case 3", "openai", "gpt-a", "/v1/chat/completions", model.PromptFingerprint(sysCareless), "840 ms", "cost", "unknown",
		"--- request ---", `"content": "Refund half of it"`, "--- response ---", `"content": "Refunded <half> & done."`,
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("show lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Index(stdout, "--- request ---") > strings.Index(stdout, "--- response ---") {
		t.Error("the response is printed before the request")
	}

	code, stdout, _ = run(t, noEnv, "cases", "--store", path, "show", "2", "--json")
	var c model.Case
	if err := json.Unmarshal([]byte(stdout), &c); code != exit.OK || err != nil {
		t.Fatalf("show --json: exit %d, %v\n%s", code, err, stdout)
	}
	if c.ID != 2 || c.Model != "claude-b" || c.Canonical.SystemText() != sysCareful || c.Output.Text() != "Cancelled." ||
		!slices.Equal(c.Tags, []string{"billing", "smoke"}) || !json.Valid(c.Request) || len(c.RequestHash) != 64 {
		t.Errorf("show --json: %+v", c)
	}

	code, stdout, stderr = run(t, noEnv, "cases", "show", "99", "--store", path)
	if code != exit.Runtime || stdout != "" || !strings.Contains(stderr, "no case 99") || strings.Contains(stderr, "Usage:") {
		t.Errorf("a missing case: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	for _, bad := range [][]string{{"show"}, {"show", "seven"}, {"show", "1", "2"}, {"show", "-3"}, {"show", "0"}} {
		if code, _, stderr := run(t, noEnv, append([]string{"cases", "--store", path}, bad...)...); code != exit.Usage {
			t.Errorf("cases %v: exit %d\n%s", bad, code, stderr)
		}
	}
}

// TC-076: `llmtap prompts` lists each fingerprint with its case count, its
// models and the start of the prompt (AC5.3.3).
func TestPromptsCommand(t *testing.T) {
	path := seedStore(t)
	code, stdout, stderr := run(t, noEnv, "prompts", "--store", path)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("want a header and 3 prompts:\n%s", stdout)
	}
	for _, col := range []string{"FINGERPRINT", "CASES", "MODELS", "PROMPT"} {
		if !strings.Contains(lines[0], col) {
			t.Errorf("the header lacks %s: %s", col, lines[0])
		}
	}
	first := strings.Fields(lines[1])
	if first[0] != model.PromptFingerprint(sysCareful) || first[1] != "2" || first[2] != "claude-a,claude-b" {
		t.Errorf("first row: %s", lines[1])
	}
	if !strings.HasSuffix(lines[1], string([]rune(sysCareful)[:80])) || strings.Contains(lines[1], "do not know") {
		t.Errorf("the first row does not end with the first 80 characters of the prompt: %s", lines[1])
	}

	code, stdout, _ = run(t, noEnv, "prompts", "--store", path, "--json")
	var out struct {
		Prompts []store.Prompt `json:"prompts"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); code != exit.OK || err != nil || len(out.Prompts) != 3 {
		t.Fatalf("prompts --json: exit %d, %v\n%s", code, err, stdout)
	}
	counts := map[string]int{}
	for _, p := range out.Prompts {
		counts[p.Fingerprint] = p.Cases
	}
	want := map[string]int{model.PromptFingerprint(sysCareful): 2, model.PromptFingerprint(sysCareless): 1, model.NoPrompt: 1}
	if fmt.Sprint(counts) != fmt.Sprint(want) {
		t.Errorf("counts %v, want %v", counts, want)
	}
}

func TestReadingCommandsNeedAnExistingStore(t *testing.T) {
	for _, cmd := range [][]string{{"cases"}, {"cases", "show", "1"}, {"prompts"}} {
		code, stdout, stderr := run(t, noEnv, cmd...)
		if code != exit.Usage || !strings.Contains(stderr, "--store is required") || stdout != "" {
			t.Errorf("%v without --store: exit %d\n%s", cmd, code, stderr)
		}
		missing := filepath.Join(t.TempDir(), "missing.db")
		code, _, stderr = run(t, noEnv, append(cmd, "--store", missing)...)
		if code != exit.Usage || !strings.Contains(stderr, "missing.db") {
			t.Errorf("%v with a missing store: exit %d\n%s", cmd, code, stderr)
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Errorf("%v created the store it was asked to read", cmd)
		}
		// The store may come from the environment, like everywhere else.
		code, _, stderr = run(t, envOf(map[string]string{"LLMTAP_STORE": seedStore(t)}), cmd...)
		if code != exit.OK {
			t.Errorf("%v with LLMTAP_STORE: exit %d\n%s", cmd, code, stderr)
		}
	}
}
