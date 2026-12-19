package store

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

func export(t *testing.T, g *Golden) string {
	t.Helper()
	var b bytes.Buffer
	n, err := g.Export(ctx, &b)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(b.String(), "\n"); lines != n {
		t.Fatalf("Export reported %d cases and wrote %d lines", n, lines)
	}
	return b.String()
}

// AC5.4.1: the export is one line of JSON per case, sorted by request hash,
// and depends only on what is in the store, not on how it got there.
func TestExportIsDeterministic(t *testing.T) {
	e := testEngine(t)
	cases := []redact.Redacted{
		redacted(t, e, spec{Model: "claude-a", System: "Be brief.", User: "one", Reply: "1", Extra: map[string]any{"temperature": 0.5}}),
		redacted(t, e, spec{Provider: "openai", Model: "gpt-a", System: "Be brief.", User: "two <b>&</b> \"quoted\"", Reply: "2 é 🙂"}),
		redacted(t, e, spec{Model: "claude-b", User: "three\nlines\nhere", Reply: "3", Cost: ptr(0.000123)}),
		redacted(t, e, spec{Model: "claude-a", User: "four", Reply: "4", Stream: true}),
	}
	fill := func(order []int) *Golden {
		g := newGolden(t)
		for _, i := range order {
			if _, err := g.SaveCase(ctx, cases[i], SaveOptions{Tags: []string{"t" + string(rune('a'+i)), "all"}}); err != nil {
				t.Fatal(err)
			}
		}
		// The first case is seen twice more, and stored twice more as a copy.
		for range 2 {
			if _, err := g.SaveCase(ctx, cases[0], SaveOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := g.SaveCase(ctx, cases[0], SaveOptions{NoDedup: true}); err != nil {
				t.Fatal(err)
			}
		}
		return g
	}
	a, b := fill([]int{0, 1, 2, 3}), fill([]int{3, 1, 0, 2})
	out := export(t, a)
	if again := export(t, a); again != out {
		t.Error("two exports of one store differ")
	}
	if other := export(t, b); other != out {
		t.Errorf("the export depends on the order the cases were stored in:\n%s\n---\n%s", out, other)
	}

	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 6 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("%d lines, want 6 (four cases and two copies)", len(lines))
	}
	var keys []string
	for i, line := range lines {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("line %d is not JSON: %v", i+1, err)
		}
		if _, has := fields["id"]; has {
			t.Errorf("line %d carries the store's row id, which differs from store to store", i+1)
		}
		var c model.Case
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		if len(c.RequestHash) != 64 || c.Provider == "" || len(c.Request) == 0 || len(c.Response) == 0 || len(c.Tags) == 0 && c.Copy == 0 {
			t.Errorf("line %d is missing something: %s", i+1, line)
		}
		keys = append(keys, c.RequestHash+" "+string(rune('0'+c.Copy)))
	}
	if !slices.IsSorted(keys) || len(slices.Compact(slices.Clone(keys))) != 6 {
		t.Errorf("lines are not sorted by request hash and copy: %v", keys)
	}
	// Text stays readable in a diff: no HTML escaping, no \u escapes for é.
	if !strings.Contains(out, `two <b>&</b> \"quoted\"`) || !strings.Contains(out, "2 é 🙂") {
		t.Errorf("text was escaped more than JSON needs:\n%s", out)
	}
	if strings.Contains(out, `"temperature":0.5`) == false {
		t.Errorf("a parameter is missing:\n%s", out)
	}

	if out := export(t, newGolden(t)); out != "" {
		t.Errorf("an empty store exports %q", out)
	}
}

// AC5.4.2: importing is idempotent by request hash, and keeps what the
// export recorded about each case.
func TestImportIsIdempotentAndKeepsMetadata(t *testing.T) {
	e := testEngine(t)
	src := newGolden(t)
	at := time.Date(2026, 11, 5, 8, 0, 0, 5000, time.UTC)
	one := redacted(t, e, spec{System: "Be brief.", User: "one", Reply: "1", At: at, Cost: ptr(0.25)})
	two := redacted(t, e, spec{User: "two", Reply: "2", At: at.Add(time.Hour)})
	for range 3 {
		if _, err := src.SaveCase(ctx, one, SaveOptions{Tags: []string{"smoke"}}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if _, err := src.SaveCase(ctx, two, SaveOptions{NoDedup: true}); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := src.Cases(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	// What import receives: each exported case, put through redaction again.
	var batch []redact.Redacted
	for _, c := range stored {
		c.ID = 0
		r, err := e.Apply(c)
		if err != nil {
			t.Fatal(err)
		}
		batch = append(batch, r)
	}

	dst := newGolden(t)
	stats, err := dst.ImportCases(ctx, batch)
	if err != nil || stats != (ImportStats{Added: 3}) {
		t.Fatalf("first import: %+v, %v", stats, err)
	}
	stats, err = dst.ImportCases(ctx, batch)
	if err != nil || stats != (ImportStats{Existing: 3}) {
		t.Fatalf("second import: %+v, %v", stats, err)
	}
	if n := count(t, dst, ""); n != 3 {
		t.Fatalf("%d rows after importing twice, want 3", n)
	}
	if got, want := export(t, dst), export(t, src); got != want {
		t.Errorf("the imported store exports differently:\n got %s\nwant %s", got, want)
	}
	got, err := dst.Cases(ctx, Filter{Text: "one"})
	if err != nil || len(got) != 1 {
		t.Fatal(err)
	}
	if c := got[0]; c.HitCount != 3 || !c.CapturedAt.Equal(at) || !slices.Equal(c.Tags, []string{"smoke"}) || c.CostUSD == nil || *c.CostUSD != 0.25 {
		t.Errorf("metadata was not kept: %s", mustJSON(t, c))
	}
	// Import never counts a sighting: the hit count is the exporter's.
	if n := count(t, dst, "hit_count > 3"); n != 0 {
		t.Error("importing again raised a hit count")
	}

	// All or nothing.
	fresh := newGolden(t)
	if _, err := fresh.ImportCases(ctx, append(slices.Clone(batch), redact.Redacted{})); err == nil {
		t.Error("a batch with an unusable case was imported")
	}
	if n := count(t, fresh, ""); n != 0 {
		t.Errorf("%d rows after a refused import", n)
	}
}
