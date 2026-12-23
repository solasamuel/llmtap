package store

import (
	"bytes"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

// TC-264, the store's half: a case captured through a private route is
// stored as egress=local and any other as any; the marker is in the
// exported line and an imported case keeps it (AC14.7.3).
func TestCasesKeepTheirEgressMarker(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	mk := func(question, egress string) redact.Redacted {
		req := strings.Replace(llamaReq, "write to someone@example.com", question, 1)
		return redactRaw(t, e, "openai", "/v1/chat/completions", []byte(req), []byte(llamaUntimed), func(c *model.Case) { c.Egress = egress })
	}
	if _, err := g.SaveCases(ctx, []redact.Redacted{mk("one", model.EgressLocal), mk("two", ""), mk("three", model.EgressLocal)}, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	cases, err := g.Cases(ctx, Filter{})
	if err != nil || len(cases) != 3 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	for i, want := range []bool{true, false, true} {
		if cases[i].Private() != want {
			t.Errorf("case %d: private = %v, want %v (egress %q)", cases[i].ID, cases[i].Private(), want, cases[i].Egress)
		}
	}
	if n := count(t, g, "egress = 'local'"); n != 2 {
		t.Errorf("%d rows marked local, want 2", n)
	}
	if n := count(t, g, "egress = 'any'"); n != 1 {
		t.Errorf("%d rows marked any, want 1", n)
	}

	var exported bytes.Buffer
	if _, err := g.Export(ctx, &exported); err != nil {
		t.Fatal(err)
	}
	if strings.Count(exported.String(), `"egress":"local"`) != 2 {
		t.Errorf("export lines with the marker:\n%s", exported.String())
	}
	other := newGolden(t)
	var again []redact.Redacted
	for _, c := range cases {
		c.ID = 0
		r, err := e.Apply(c)
		if err != nil {
			t.Fatal(err)
		}
		again = append(again, r)
	}
	if _, err := other.ImportCases(ctx, again); err != nil {
		t.Fatal(err)
	}
	if n := count(t, other, "egress = 'local'"); n != 2 {
		t.Errorf("after import: %d rows marked local, want 2", n)
	}
	// A marker that is neither value is not stored.
	bad := mk("four", "public")
	if _, err := g.SaveCases(ctx, []redact.Redacted{bad}, SaveOptions{}); err == nil {
		t.Error("an unknown egress marker was stored")
	}
}
