package store

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

// TC-069: a fully populated case comes back with every field equal
// (AC5.2.1).
func TestCaseRoundTrips(t *testing.T) {
	e := testEngine(t)
	g := newGolden(t)

	// Written by hand so that key order, spacing and number text are the
	// provider's, not an encoder's.
	req := []byte(`{ "model":"claude-test-1", "temperature":0.10, "max_tokens":1e2, "top_k": 40,
  "system":[{"type":"text","text":"You are terse. <b>Never</b> say & or \"maybe\"."}],
  "tools":[{"name":"lookup","description":"Find an order","input_schema":{"type":"object","properties":{"id":{"type":"string"}}}}],
  "tool_choice":{"type":"auto"},
  "messages":[{"role":"user","content":"Où est ma commande n° 7 ? 日本語 🙂"},
    {"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"lookup","input":{"id":"7"}}]},
    {"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"shipped"}]}] }`)
	resp := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-test-1","content":[{"type":"thinking","thinking":"shipped, say so","signature":"sig"},{"type":"text","text":"Expédiée."}],"stop_reason":"end_turn","usage":{"input_tokens":120,"output_tokens":9,"cache_read_input_tokens":300,"cache_creation_input_tokens":40}}`)
	cost := 0.012345
	r := redactRaw(t, e, "anthropic", "/v1/messages", req, resp, func(c *model.Case) {
		c.CapturedAt = time.Date(2026, 12, 1, 9, 30, 0, 123456789, time.FixedZone("x", 2*3600))
		c.Stream = true
		c.CostUSD = &cost
		c.Headers = map[string][]string{"Anthropic-Version": {"2023-06-01"}, "Anthropic-Beta": {"a-2026", "b-2026"}}
	})

	saved, err := g.SaveCase(ctx, r, SaveOptions{Tags: []string{"smoke", "billing"}})
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID == 0 || saved.Duplicate {
		t.Fatalf("saved = %+v", saved)
	}
	got, err := g.Case(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}

	want := r.Case()
	want.ID = saved.ID
	want.HitCount = 1
	want.Tags = []string{"billing", "smoke"} // stored sorted
	want.PromptFP = model.PromptFingerprint(want.Canonical.SystemText())
	want.CapturedAt = want.CapturedAt.UTC()

	if !bytes.Equal(got.Request, want.Request) {
		t.Errorf("the request did not come back byte for byte:\n got %s\nwant %s", got.Request, want.Request)
	}
	if !bytes.Equal(got.Response, want.Response) {
		t.Errorf("the response did not come back byte for byte")
	}
	if !got.CapturedAt.Equal(want.CapturedAt) || got.CapturedAt.Location() != time.UTC {
		t.Errorf("captured_at = %v, want %v in UTC", got.CapturedAt, want.CapturedAt)
	}
	if string(got.Params["temperature"]) != "0.10" || string(got.Params["max_tokens"]) != "1e2" {
		t.Errorf("number text was not kept: params = %s", mustJSON(t, got.Params))
	}
	if got.CostUSD == nil || *got.CostUSD != cost {
		t.Errorf("cost = %v, want %v", got.CostUSD, cost)
	}
	if got.Usage != (model.Usage{InputTokens: 120, OutputTokens: 9, CacheReadTokens: 300, CacheWriteTokens: 40}) {
		t.Errorf("usage = %+v", got.Usage)
	}
	// Everything, in one comparison. The fields above are singled out only
	// for a clearer failure.
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("the case changed in the store:\n got %s\nwant %s", g, w)
	}
	for field, v := range map[string]any{
		"provider": got.Provider, "endpoint": got.Endpoint, "model": got.Model, "prompt_fp": got.PromptFP,
		"request_hash": got.RequestHash, "latency": got.LatencyMs, "ttfb": got.TTFBMs, "stream": got.Stream,
		"system": got.Canonical.SystemText(), "output": got.Output.Text(), "tools": len(got.Canonical.Tools),
	} {
		if v == "" || v == int64(0) || v == 0 || v == false {
			t.Errorf("%s is empty after the round trip, so the comparison above proved nothing about it", field)
		}
	}
}

// A case with nothing optional in it round-trips too: unknown cost, no
// headers, no system prompt.
func TestMinimalCaseRoundTrips(t *testing.T) {
	g := newGolden(t)
	r := redacted(t, testEngine(t), spec{User: "hi", Reply: "hello"})
	saved, err := g.SaveCase(ctx, r, SaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := g.Case(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CostUSD != nil {
		t.Errorf("cost = %v, want unknown", *got.CostUSD)
	}
	if got.PromptFP != model.NoPrompt {
		t.Errorf("prompt_fp = %q, want %q", got.PromptFP, model.NoPrompt)
	}
	if len(got.Headers) != 0 || len(got.Tags) != 0 || got.Copy != 0 || got.HitCount != 1 {
		t.Errorf("unexpected values: %s", mustJSON(t, got))
	}
}

func TestCaseThatIsNotThere(t *testing.T) {
	g := newGolden(t)
	if _, err := g.Case(ctx, 42); !errors.Is(err, ErrNotFound) {
		t.Errorf("error = %v, want ErrNotFound", err)
	}
}

// TC-070: identical redacted requests are stored once, counted, and keep
// the first response; with deduplication off every exchange is stored
// (AC5.2.2).
func TestDedupAndNoDedup(t *testing.T) {
	e := testEngine(t)
	exchange := func(reply string, at time.Time) redact.Redacted {
		return redacted(t, e, spec{System: "Be brief.", User: "What is 2+2?", Reply: reply, At: at})
	}
	replies := []string{"4", "Four.", "It is 4."}

	t.Run("dedup", func(t *testing.T) {
		g := newGolden(t)
		var first Saved
		for i, reply := range replies {
			s, err := g.SaveCase(ctx, exchange(reply, t0.Add(time.Duration(i)*time.Minute)), SaveOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				first = s
			}
			if s.ID != first.ID || s.Duplicate != (i > 0) {
				t.Errorf("save %d = %+v; first was %+v", i, s, first)
			}
		}
		if n := count(t, g, ""); n != 1 {
			t.Fatalf("%d rows, want 1", n)
		}
		c, err := g.Case(ctx, first.ID)
		if err != nil {
			t.Fatal(err)
		}
		if c.HitCount != 3 {
			t.Errorf("hit_count = %d, want 3", c.HitCount)
		}
		if c.Output.Text() != "4" || !c.CapturedAt.Equal(t0) {
			t.Errorf("kept %q captured at %v; want the first response and its time", c.Output.Text(), c.CapturedAt)
		}
		// A different request is a different case.
		other, err := g.SaveCase(ctx, redacted(t, e, spec{System: "Be brief.", User: "What is 2+3?", Reply: "5"}), SaveOptions{})
		if err != nil || other.Duplicate || other.ID == first.ID {
			t.Errorf("a different request: %+v, %v", other, err)
		}
	})

	t.Run("no dedup", func(t *testing.T) {
		g := newGolden(t)
		hashes := map[string]bool{}
		for i, reply := range replies {
			s, err := g.SaveCase(ctx, exchange(reply, t0.Add(time.Duration(i)*time.Minute)), SaveOptions{NoDedup: true})
			if err != nil {
				t.Fatal(err)
			}
			if s.Duplicate {
				t.Errorf("save %d was reported as a duplicate", i)
			}
			c, err := g.Case(ctx, s.ID)
			if err != nil {
				t.Fatal(err)
			}
			if c.Copy != i || c.HitCount != 1 || c.Output.Text() != reply {
				t.Errorf("save %d: copy %d, hit_count %d, output %q", i, c.Copy, c.HitCount, c.Output.Text())
			}
			hashes[c.RequestHash] = true
		}
		if n := count(t, g, ""); n != 3 {
			t.Errorf("%d rows, want 3", n)
		}
		if len(hashes) != 1 {
			t.Errorf("the copies have %d different request hashes; the hash must still identify the request", len(hashes))
		}
		// Turning deduplication back on counts against the first copy.
		s, err := g.SaveCase(ctx, exchange("again", t0), SaveOptions{})
		if err != nil || !s.Duplicate {
			t.Fatalf("%+v, %v", s, err)
		}
		if n := count(t, g, "copy = 0 AND hit_count = 2"); n != 1 {
			t.Errorf("the duplicate was not counted against the first copy")
		}
	})
}

// Two requests that differ only in a credential are the same case.
func TestDedupDoesNotSeeCredentials(t *testing.T) {
	e := testEngine(t)
	g := newGolden(t)
	key := func(n string) string { return "sk-" + "ant-api03-" + strings.Repeat(n, 48) }
	a, err := g.SaveCase(ctx, redacted(t, e, spec{User: "use " + key("a1"), Reply: "ok"}), SaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := g.SaveCase(ctx, redacted(t, e, spec{User: "use " + key("b2"), Reply: "ok"}), SaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID || !b.Duplicate {
		t.Errorf("a = %+v, b = %+v", a, b)
	}
}

func TestSaveSetsThePromptFingerprint(t *testing.T) {
	e := testEngine(t)
	g := newGolden(t)
	ids := map[string]int64{}
	for name, system := range map[string]string{
		"a":         "You are a careful assistant.",
		"a, spaced": "You are  a careful\nassistant. ",
		"b":         "You are a careless assistant.",
		"none":      "",
	} {
		s, err := g.SaveCase(ctx, redacted(t, e, spec{System: system, User: "hi from " + name, Reply: "hello"}), SaveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = s.ID
	}
	fp := func(name string) string {
		c, err := g.Case(ctx, ids[name])
		if err != nil {
			t.Fatal(err)
		}
		return c.PromptFP
	}
	if fp("a") != model.PromptFingerprint("You are a careful assistant.") || fp("a") != fp("a, spaced") {
		t.Errorf("fingerprints: %q and %q", fp("a"), fp("a, spaced"))
	}
	if fp("b") == fp("a") || fp("none") != model.NoPrompt {
		t.Errorf("fingerprints: b %q, none %q", fp("b"), fp("none"))
	}
	// OpenAI keeps the system prompt in a message; the fingerprint is of
	// the same text either way.
	s, err := g.SaveCase(ctx, redacted(t, e, spec{Provider: "openai", Model: "gpt-test-1", System: "You are a careful assistant.", User: "hi", Reply: "hello"}), SaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ids["openai"] = s.ID
	if fp("openai") != fp("a") {
		t.Errorf("the same system prompt has fingerprint %q on OpenAI and %q on Anthropic", fp("openai"), fp("a"))
	}
}

func TestSaveRefusesWhatItCannotStore(t *testing.T) {
	e := testEngine(t)
	g := newGolden(t)

	// The zero Redacted has been through no redaction at all.
	if _, err := g.SaveCase(ctx, redact.Redacted{}, SaveOptions{}); err == nil {
		t.Error("the zero Redacted was stored")
	}
	for _, tag := range []string{"", " ", "two words", "a,b", strings.Repeat("x", 65)} {
		if _, err := g.SaveCase(ctx, redacted(t, e, spec{User: "hi", Reply: "yo"}), SaveOptions{Tags: []string{tag}}); err == nil {
			t.Errorf("tag %q was accepted", tag)
		}
	}
	if n := count(t, g, ""); n != 0 {
		t.Errorf("%d rows after refused saves", n)
	}

	// A batch is all or nothing.
	batch := []redact.Redacted{
		redacted(t, e, spec{User: "one", Reply: "1"}),
		{},
		redacted(t, e, spec{User: "three", Reply: "3"}),
	}
	if _, err := g.SaveCases(ctx, batch, SaveOptions{}); err == nil {
		t.Error("a batch with an unusable case was stored")
	}
	if n := count(t, g, ""); n != 0 {
		t.Errorf("%d rows after a refused batch, want 0", n)
	}

	path := g.Path()
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	ro := openGolden(t, path, ReadOnly)
	_, err := ro.SaveCase(ctx, redacted(t, e, spec{User: "hi", Reply: "yo"}), SaveOptions{})
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("saving to a read-only store: %v", err)
	}
}

func TestBatchSavesInOrderAndDedupsWithinItself(t *testing.T) {
	e := testEngine(t)
	g := newGolden(t)
	a := redacted(t, e, spec{User: "a", Reply: "1"})
	b := redacted(t, e, spec{User: "b", Reply: "2"})
	saved, err := g.SaveCases(ctx, []redact.Redacted{a, b, a, a}, SaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 4 || saved[0].Duplicate || saved[1].Duplicate || !saved[2].Duplicate || !saved[3].Duplicate ||
		saved[2].ID != saved[0].ID || saved[1].ID == saved[0].ID {
		t.Errorf("saved = %+v", saved)
	}
	if n := count(t, g, "hit_count = 3"); n != 1 {
		t.Errorf("the repeated case does not have hit_count 3")
	}
	if got, err := g.SaveCases(ctx, nil, SaveOptions{}); err != nil || len(got) != 0 {
		t.Errorf("an empty batch: %v, %v", got, err)
	}
}

// TC-068: four goroutines read while a thousand cases are written, and
// nobody is told the database is busy (AC5.1.2).
func TestReadersDuringWrites(t *testing.T) {
	e := testEngine(t)
	g := newGolden(t)
	const total = 1000
	cases := make([]redact.Redacted, total)
	for i := range cases {
		cases[i] = redacted(t, e, spec{User: fmt.Sprintf("question %d", i), Reply: "answer"})
	}

	done := make(chan struct{})
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reads := 0
			for {
				select {
				case <-done:
					if reads == 0 {
						errs <- errors.New("a reader never got to read")
					}
					return
				default:
				}
				var n int
				var id int64
				if err := g.db.r.QueryRowContext(ctx, "SELECT count(*), coalesce(max(id), 0) FROM cases").Scan(&n, &id); err != nil {
					errs <- fmt.Errorf("count: %w", err)
					return
				}
				if id > 0 {
					if _, err := g.Case(ctx, id); err != nil {
						errs <- fmt.Errorf("case %d: %w", id, err)
						return
					}
				}
				reads++
			}
		}()
	}
	// Two writers, as record has two capture workers.
	var writers sync.WaitGroup
	for w := range 2 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := w; i < total; i += 2 {
				if _, err := g.SaveCase(ctx, cases[i], SaveOptions{}); err != nil {
					errs <- fmt.Errorf("save %d: %w", i, err)
					return
				}
			}
		}()
	}
	writers.Wait()
	close(done)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := count(t, g, ""); n != total {
		t.Errorf("%d rows, want %d", n, total)
	}
}

// A second process, here a second handle, can write to a store that is
// already open: it waits its turn instead of failing.
func TestTwoHandlesShareAStore(t *testing.T) {
	e := testEngine(t)
	path := filepath.Join(t.TempDir(), "cases.db")
	a := openGolden(t, path, ReadWrite)
	b := openGolden(t, path, ReadWrite)
	var wg sync.WaitGroup
	for i, g := range []*Golden{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 100 {
				if _, err := g.SaveCase(ctx, redacted(t, e, spec{User: fmt.Sprintf("handle %d question %d", i, j), Reply: "ok"}), SaveOptions{}); err != nil {
					t.Errorf("handle %d: %v", i, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if n := count(t, a, ""); n != 200 {
		t.Errorf("%d rows, want 200", n)
	}
}

func twoKBCases(tb testing.TB, n int) []redact.Redacted {
	tb.Helper()
	e := testEngine(tb)
	filler := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 20) // 900 bytes
	out := make([]redact.Redacted, n)
	for i := range out {
		out[i] = redacted(tb, e, spec{System: "Be brief.", User: fmt.Sprintf("%d %s", i, filler), Reply: filler})
	}
	if size := len(out[0].Case().Request) + len(out[0].Case().Response); size < 2000 {
		tb.Fatalf("the benchmark case is %d bytes, want at least 2 KB", size)
	}
	return out
}

// TC-072: batched writes sustain at least 500 cases a second (AC5.2.4).
func TestWriteThroughput(t *testing.T) {
	if raceEnabled || testing.Short() {
		t.Skip("timing is not meaningful under the race detector or -short")
	}
	const total, batch = 3000, 100
	cases := twoKBCases(t, total)
	g := newGolden(t)
	start := time.Now()
	for i := 0; i < total; i += batch {
		if _, err := g.SaveCases(ctx, cases[i:i+batch], SaveOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	rate := float64(total) / time.Since(start).Seconds()
	t.Logf("%.0f cases/s in batches of %d", rate, batch)
	if rate < 500 {
		t.Errorf("%.0f cases/s, want at least 500", rate)
	}
	if n := count(t, g, ""); n != total {
		t.Errorf("%d rows, want %d", n, total)
	}
}

func BenchmarkSaveCases(b *testing.B) {
	for _, batch := range []int{1, 100} {
		b.Run(fmt.Sprintf("batch=%d", batch), func(b *testing.B) {
			cases := twoKBCases(b, 2000)
			g := newGolden(b)
			b.ResetTimer()
			saved := 0
			for saved < b.N {
				n := min(batch, b.N-saved)
				// NoDedup, so that going round the 2,000 cases again still inserts.
				from := saved % (len(cases) - batch)
				if _, err := g.SaveCases(ctx, cases[from:from+n], SaveOptions{NoDedup: true}); err != nil {
					b.Fatal(err)
				}
				saved += n
			}
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "cases/s")
		})
	}
}

func mustJSON(t testing.TB, v any) string {
	t.Helper()
	b, err := jsonx.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
