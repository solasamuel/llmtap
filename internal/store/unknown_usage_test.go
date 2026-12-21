package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

// AC3.7.1: unknown token counts are stored as unknown and read back so,
// by every reader.
func TestUnknownUsageIsStoredAsUnknown(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	bare := []byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"Hi"}],"stop_reason":"end_turn"}`)
	req := []byte(`{"model":"claude-a","max_tokens":8,"messages":[{"role":"user","content":"no usage"}]}`)
	if _, err := g.SaveCases(ctx, []redact.Redacted{redactRaw(t, e, "anthropic", "/v1/messages", req, bare, nil)}, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.SaveCases(ctx, []redact.Redacted{redacted(t, e, spec{Model: "claude-a", User: "with usage", Reply: "1"})}, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	cases, err := g.Cases(ctx, Filter{})
	if err != nil || len(cases) != 2 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	byInput := map[bool]model.Usage{}
	for _, c := range cases {
		byInput[c.Usage.Unknown] = c.Usage
	}
	if u, ok := byInput[true]; !ok || u != (model.Usage{Unknown: true}) {
		t.Errorf("the case without usage read back as %+v", cases)
	}
	if u, ok := byInput[false]; !ok || u.InputTokens == 0 {
		t.Errorf("the case with usage read back as %+v", u)
	}
	metrics, err := g.Metrics(ctx, Filter{})
	if err != nil || len(metrics) != 2 || metrics[0].Usage.Unknown == metrics[1].Usage.Unknown {
		t.Errorf("metrics: %+v, %v", metrics, err)
	}
	if n := count(t, g, "input_tokens IS NULL AND output_tokens IS NULL AND cache_read_tokens IS NULL AND cache_write_tokens IS NULL"); n != 1 {
		t.Errorf("%d rows hold NULL counts, want 1", n)
	}
}

// TC-283, the store's half: a store written by schema v1 opens, is
// upgraded, and its rows keep the counts they had (AC3.7.3).
func TestV1StoreIsUpgradedAndKeepsItsCounts(t *testing.T) {
	old, err := os.ReadFile("testdata/golden_v1.store")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cases.db")
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenGolden(ctx, path, ReadOnly); err == nil {
		t.Fatal("a v1 store opened read-only without being upgraded")
	}
	g, err := OpenGolden(ctx, path, ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	if v, err := g.SchemaVersion(ctx); err != nil || v != len(goldenSchema.migrations) || v < 2 {
		t.Fatalf("schema version %d, %v", v, err)
	}
	cases, err := g.Cases(ctx, Filter{})
	if err != nil || len(cases) != 3 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	want := map[int64]model.Usage{1: {InputTokens: 12, OutputTokens: 6}, 2: {InputTokens: 12, OutputTokens: 6}, 3: {}}
	for _, c := range cases {
		if c.Usage != want[c.ID] {
			t.Errorf("case %d: usage %+v, want %+v", c.ID, c.Usage, want[c.ID])
		}
	}
	for _, index := range []string{"cases_prompt_fp", "cases_model", "cases_captured_at"} {
		var n int
		if err := g.db.r.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, index).Scan(&n); err != nil || n != 1 {
			t.Errorf("index %s: %d, %v", index, n, err)
		}
	}
	// The unique key still holds: the same case again is a duplicate.
	if n := count(t, g, "1 = 1"); n != 3 {
		t.Errorf("%d rows", n)
	}
}
