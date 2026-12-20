package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func size(cases []Case) int {
	n := 0
	for _, c := range cases {
		n += utf8.RuneCountInString(c.System) + utf8.RuneCountInString(c.Output)
		for _, m := range c.Messages {
			n += utf8.RuneCountInString(m.Text)
		}
	}
	return n
}

// What fits is left exactly as it is.
func TestBudgetLeavesSmallCasesAlone(t *testing.T) {
	cases := []Case{{ID: 1, System: "Be brief.", Messages: []Message{{"user", "Hi"}, {"assistant", "Hello"}, {"user", "Bye"}}, Output: "Goodbye."}}
	want := fmt.Sprintf("%+v", cases)
	if DefaultBudget.Fit(cases) {
		t.Error("Fit reports a cut")
	}
	if got := fmt.Sprintf("%+v", cases); got != want {
		t.Errorf("changed:\n%s\n%s", got, want)
	}
	if DefaultBudget.Fit(nil) {
		t.Error("Fit of nothing reports a cut")
	}
}

// T9.3.2: a long field is cut to the field budget, on a character
// boundary, with a marker that says how much is missing.
func TestBudgetCutsALongField(t *testing.T) {
	long := strings.Repeat("é", 200_000)
	cases := []Case{
		{ID: 1, System: "Be brief.", Messages: []Message{{"user", long}}, Output: "ok"},
		{ID: 2, Messages: []Message{{"user", "short"}}, Output: long},
	}
	b := Budget{Field: 2000, Total: 48000}
	if !b.Fit(cases) {
		t.Fatal("Fit reports no cut")
	}
	for _, got := range []string{cases[0].Messages[0].Text, cases[1].Output} {
		if n := utf8.RuneCountInString(got); n > b.Field {
			t.Errorf("a field of %d characters, over the budget of %d", n, b.Field)
		}
		if !utf8.ValidString(got) || !strings.HasPrefix(got, "ééé") {
			t.Error("the cut broke the text")
		}
		// 200,000 less what was kept.
		kept := strings.Count(got, "é")
		if want := fmt.Sprintf("[cut: %d more characters]", 200_000-kept); !strings.HasSuffix(got, want) {
			t.Errorf("the field ends %q, want the marker %q", got[len(got)-60:], want)
		}
	}
	if !cases[0].Truncated || !cases[1].Truncated {
		t.Error("the cases are not marked truncated")
	}
	if cases[0].System != "Be brief." || cases[0].Output != "ok" || cases[1].Messages[0].Text != "short" {
		t.Errorf("short fields were touched: %+v", cases)
	}
}

// Many large cases share the total: each is shrunk further, earlier turns
// go before the last one does, and the whole stays under the budget.
func TestBudgetKeepsTheTotal(t *testing.T) {
	var cases []Case
	for i := range 50 {
		c := Case{ID: int64(i + 1), System: strings.Repeat("s", 5000), Output: strings.Repeat("o", 5000)}
		for j := range 12 {
			c.Messages = append(c.Messages, Message{Role: "user", Text: fmt.Sprintf("turn %d %s", j, strings.Repeat("m", 3000))})
		}
		cases = append(cases, c)
	}
	cases = append(cases, Case{ID: 99, System: "tiny", Messages: []Message{{"user", "tiny"}}, Output: "tiny"})
	b := Budget{Field: 2000, Total: 48000}
	if !b.Fit(cases) {
		t.Fatal("Fit reports no cut")
	}
	if n := size(cases); n > b.Total {
		t.Errorf("%d characters in all, over the budget of %d", n, b.Total)
	}
	for _, c := range cases[:50] {
		if !c.Truncated || len(c.Messages) == 0 || c.Omitted != 12-len(c.Messages) || c.Omitted == 0 {
			t.Fatalf("case %d: truncated %v, %d messages, %d omitted", c.ID, c.Truncated, len(c.Messages), c.Omitted)
		}
		if last := c.Messages[len(c.Messages)-1].Text; !strings.HasPrefix(last, "turn 11 ") {
			t.Fatalf("case %d: the last turn was not the one kept: %q", c.ID, last[:20])
		}
		if c.System == "" || c.Output == "" {
			t.Fatalf("case %d lost its system prompt or its output", c.ID)
		}
	}
	if tiny := cases[50]; tiny.Truncated || tiny.Output != "tiny" {
		t.Errorf("the small case was cut: %+v", tiny)
	}
}

// The cases tool applies the budget to what the backend returns and says
// that it did.
func TestCasesToolCutsToTheBudget(t *testing.T) {
	b := &fakeBackend{cases: func(context.Context, CasesInput) (CasesOutput, error) {
		return CasesOutput{Total: 1, Cases: []Case{{ID: 1, Messages: []Message{{"user", strings.Repeat("x", 200_000)}}, Output: "ok"}}}, nil
	}}
	cs := connect(t, b, Options{}, nil)
	res := call(t, cs, ToolCases, map[string]any{})
	var out CasesOutput
	structured(t, res, &out)
	if !out.Cases[0].Truncated || len(out.Cases[0].Messages[0].Text) > DefaultBudget.Field*4 {
		t.Errorf("the case was not cut: truncated %v, %d bytes", out.Cases[0].Truncated, len(out.Cases[0].Messages[0].Text))
	}
	if len(out.Notes) == 0 || !strings.Contains(out.Notes[0], "cut") {
		t.Errorf("notes %v do not say text was cut", out.Notes)
	}
	raw, _ := json.Marshal(res)
	if len(raw) > 2*DefaultBudget.Total {
		t.Errorf("a result of %d bytes", len(raw))
	}
}
