package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

const (
	careful  = "You are a careful assistant."
	careless = "You are a careless assistant."
)

// seeded is a store with eight cases, ids 1 to 8 in this order.
func seeded(t *testing.T) *Golden {
	t.Helper()
	e := testEngine(t)
	g := newGolden(t)
	day := func(n int) time.Time { return time.Date(2026, 12, n, 12, 0, 0, 0, time.UTC) }
	save := func(r redact.Redacted, tags ...string) {
		t.Helper()
		if _, err := g.SaveCase(ctx, r, SaveOptions{Tags: tags}); err != nil {
			t.Fatal(err)
		}
	}
	save(redacted(t, e, spec{Model: "claude-a", System: careful, User: "Where is my Parcel?", Reply: "On its way.", At: day(1)}), "smoke")
	save(redacted(t, e, spec{Model: "claude-a", System: careful, User: "Cancel order 7", Reply: "Cancelled.", At: day(2)}), "smoke", "billing")
	save(redacted(t, e, spec{Model: "claude-b", System: careful, User: "Refund 50% of it", Reply: "Refunded half.", At: day(3)}), "billing")
	save(redacted(t, e, spec{Model: "claude-b", System: careless, User: "What is a snake_case name?", Reply: `It uses "_" between words.`, At: day(4)}))
	save(redacted(t, e, spec{Provider: "openai", Model: "gpt-a", System: careful, User: "Where is my parcel?", Reply: "Shipped.", At: day(5)}), "smoke")
	save(redacted(t, e, spec{Provider: "openai", Model: "gpt-a", User: "Dis bonjour à Zoë", Reply: "Bonjour Zoë 🙂", At: day(6)}))
	// A tool call: the text is in the tool's input, not in a text block.
	save(redactRaw(t, e, "anthropic", "/v1/messages",
		[]byte(`{"model":"claude-a","max_tokens":64,"messages":[{"role":"user","content":"book it"}]}`),
		[]byte(`{"type":"message","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"book_flight","input":{"city":"Reykjavik","nights":3}}],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":9}}`),
		func(c *model.Case) { c.CapturedAt = day(7) }))
	save(redacted(t, e, spec{Model: "claude-a", System: careless, User: "role of the user in a tool_use block", Reply: "It asks.", At: day(8)}), "docs")
	return g
}

func ids(cases []model.Case) []int64 {
	out := make([]int64, len(cases))
	for i, c := range cases {
		out[i] = c.ID
	}
	return out
}

// TC-073: every filter alone and combined returns exactly the expected
// cases (AC5.3.1).
func TestFilterTable(t *testing.T) {
	g := seeded(t)
	day := func(n int) time.Time { return time.Date(2026, 12, n, 0, 0, 0, 0, time.UTC) }
	fpCareful, fpCareless := model.PromptFingerprint(careful), model.PromptFingerprint(careless)

	tests := []struct {
		name string
		f    Filter
		want []int64
	}{
		{"no filter", Filter{}, []int64{1, 2, 3, 4, 5, 6, 7, 8}},
		{"provider", Filter{Provider: "openai"}, []int64{5, 6}},
		{"model", Filter{Model: "claude-b"}, []int64{3, 4}},
		{"model is exact", Filter{Model: "claude"}, nil},
		{"prompt fingerprint", Filter{PromptFP: fpCareless}, []int64{4, 8}},
		{"no system prompt", Filter{PromptFP: model.NoPrompt}, []int64{6, 7}},
		{"since is inclusive", Filter{Since: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}, []int64{6, 7, 8}},
		{"until is exclusive", Filter{Until: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}, []int64{1, 2}},
		{"time range", Filter{Since: day(3), Until: day(6)}, []int64{3, 4, 5}},
		{"time range in another zone", Filter{Since: time.Date(2026, 12, 3, 14, 0, 0, 0, time.FixedZone("+2", 7200)), Until: day(6)}, []int64{3, 4, 5}},
		{"ids", Filter{IDs: []int64{7, 2, 99, 2}}, []int64{2, 7}},
		{"tag", Filter{Tag: "billing"}, []int64{2, 3}},
		{"tag is exact", Filter{Tag: "bill"}, nil},
		{"text in the user turn, any case", Filter{Text: "parcel"}, []int64{1, 5}},
		{"text in the reply", Filter{Text: "refunded HALF"}, []int64{3}},
		{"text in the system prompt", Filter{Text: "careless"}, []int64{4, 8}},
		{"text in a tool input", Filter{Text: "reykjavik"}, []int64{7}},
		{"text beyond ASCII", Filter{Text: "Zoë 🙂"}, []int64{6}},
		{"text with a quote", Filter{Text: `uses "_" between`}, []int64{4}},
		{"percent is not a wildcard", Filter{Text: "50%"}, []int64{3}},
		{"percent alone", Filter{Text: "%"}, []int64{3}},
		{"underscore is not a wildcard", Filter{Text: "snake_case"}, []int64{4}},
		{"text does not match JSON structure", Filter{Text: "tool_use"}, []int64{8}},
		{"nor field names", Filter{Text: "role"}, []int64{8}},
		{"nor tool names", Filter{Text: "book_flight"}, nil},
		{"provider and model", Filter{Provider: "anthropic", Model: "claude-a"}, []int64{1, 2, 7, 8}},
		{"prompt, tag and text", Filter{PromptFP: fpCareful, Tag: "smoke", Text: "parcel"}, []int64{1, 5}},
		{"everything", Filter{Provider: "anthropic", Model: "claude-a", PromptFP: fpCareful, Since: day(2), Until: day(9), IDs: []int64{1, 2, 3}, Tag: "smoke", Text: "cancel"}, []int64{2}},
		{"nothing matches", Filter{Provider: "openai", Model: "claude-a"}, nil},
		{"limit", Filter{Limit: 3}, []int64{1, 2, 3}},
		{"limit and offset", Filter{Limit: 3, Offset: 6}, []int64{7, 8}},
		{"offset alone", Filter{Offset: 5}, []int64{6, 7, 8}},
		{"offset past the end", Filter{Offset: 50}, nil},
		{"filter, then limit", Filter{Provider: "anthropic", Limit: 2, Offset: 1}, []int64{2, 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cases, err := g.Cases(ctx, tt.f)
			if err != nil {
				t.Fatal(err)
			}
			if got := ids(cases); !slices.Equal(got, tt.want) {
				t.Errorf("ids = %v, want %v", got, tt.want)
			}
			// Count ignores the page, so it says how many there are in all.
			unpaged := tt.f
			unpaged.Limit, unpaged.Offset = 0, 0
			all, err := g.Cases(ctx, unpaged)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := g.Count(ctx, tt.f); err != nil || n != len(all) {
				t.Errorf("Count = %d, %v; want %d", n, err, len(all))
			}
		})
	}

	for _, bad := range []Filter{{Limit: -1}, {Offset: -1}} {
		if _, err := g.Cases(ctx, bad); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
	// Cases come back whole.
	cases, err := g.Cases(ctx, Filter{IDs: []int64{2}})
	if err != nil || len(cases) != 1 {
		t.Fatal(err)
	}
	one, err := g.Case(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if mustJSON(t, cases[0]) != mustJSON(t, one) {
		t.Error("a listed case differs from the same case loaded by id")
	}
}

// TC-074: filter values are data. SQL in them finds nothing and changes
// nothing (AC5.3.1).
func TestFilterValuesAreInert(t *testing.T) {
	g := seeded(t)
	for _, evil := range []string{
		`'; DROP TABLE cases;--`,
		`" OR 1=1 --`,
		`' OR '1'='1`,
		`x') OR 1=1; DELETE FROM cases; --`,
		`%' OR id > 0 --`,
		"\x00'; DROP TABLE cases;--",
		`$.messages`,
	} {
		for name, f := range map[string]Filter{
			"provider": {Provider: evil}, "model": {Model: evil}, "prompt": {PromptFP: evil}, "tag": {Tag: evil}, "text": {Text: evil},
			"all": {Provider: evil, Model: evil, PromptFP: evil, Tag: evil, Text: evil},
		} {
			cases, err := g.Cases(ctx, f)
			if err != nil {
				t.Errorf("%s = %q: %v", name, evil, err)
			}
			if len(cases) != 0 {
				t.Errorf("%s = %q matched %v", name, evil, ids(cases))
			}
			if n, err := g.Count(ctx, f); err != nil || n != 0 {
				t.Errorf("%s = %q: Count = %d, %v", name, evil, n, err)
			}
		}
	}
	if n := count(t, g, ""); n != 8 {
		t.Fatalf("%d cases left in the table, want 8", n)
	}
	// And the same strings as content are found as what they are.
	e := testEngine(t)
	if _, err := g.SaveCase(ctx, redacted(t, e, spec{User: `Robert'); DROP TABLE cases;--`, Reply: "Hello, Bobby."}), SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	cases, err := g.Cases(ctx, Filter{Text: `'); DROP TABLE cases;--`})
	if err != nil || len(cases) != 1 || cases[0].ID != 9 {
		t.Errorf("found %v, %v", ids(cases), err)
	}
}

func TestManyIDs(t *testing.T) {
	g := seeded(t)
	many := make([]int64, 5000)
	for i := range many {
		many[i] = int64(i + 5)
	}
	cases, err := g.Cases(ctx, Filter{IDs: many})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(cases); !slices.Equal(got, []int64{5, 6, 7, 8}) {
		t.Errorf("ids = %v", got)
	}
}

func TestQueriesWorkOnAReadOnlyStore(t *testing.T) {
	g := seeded(t)
	path := g.Path()
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	ro := openGolden(t, path, ReadOnly)
	if cases, err := ro.Cases(ctx, Filter{Text: "parcel", Tag: "smoke"}); err != nil || len(cases) != 2 {
		t.Errorf("%d cases, %v", len(cases), err)
	}
	if prompts, err := ro.Prompts(ctx); err != nil || len(prompts) != 3 {
		t.Errorf("%d prompts, %v", len(prompts), err)
	}
}

// AC5.3.3: each fingerprint with its case count, its models and the first
// 80 characters of the prompt.
func TestPrompts(t *testing.T) {
	g := seeded(t)
	long := strings.Repeat("Ünïcödé prompt, with\n\nline breaks.   ", 10)
	if _, err := g.SaveCase(ctx, redacted(t, testEngine(t), spec{Model: "claude-z", System: long, User: "hi", Reply: "hello"}), SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	prompts, err := g.Prompts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range prompts {
		got = append(got, fmt.Sprintf("%s %d %v %q", p.Fingerprint, p.Cases, p.Models, p.Preview))
	}
	flat := strings.Join(strings.Fields(long), " ")
	want := []string{
		// Most cases first; ties by fingerprint.
		fmt.Sprintf("%s 4 [claude-a claude-b gpt-a] %q", model.PromptFingerprint(careful), careful),
	}
	rest := []string{
		fmt.Sprintf("%s 2 [claude-a claude-b] %q", model.PromptFingerprint(careless), careless),
		fmt.Sprintf("%s 2 [claude-a gpt-a] %q", model.NoPrompt, ""),
	}
	slices.Sort(rest)
	want = append(want, rest...)
	want = append(want, fmt.Sprintf("%s 1 [claude-z] %q", model.PromptFingerprint(long), string([]rune(flat)[:80])))
	if !slices.Equal(got, want) {
		t.Errorf("prompts:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
	for _, p := range prompts {
		if n := len([]rune(p.Preview)); n > 80 {
			t.Errorf("preview of %s is %d characters", p.Fingerprint, n)
		}
	}

	empty := newGolden(t)
	if prompts, err := empty.Prompts(ctx); err != nil || len(prompts) != 0 {
		t.Errorf("an empty store: %v, %v", prompts, err)
	}
}
