package store

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

func agentCase(t *testing.T, e *redact.Engine, question, modelName, agent string) redact.Redacted {
	t.Helper()
	req := strings.Replace(llamaReq, "write to someone@example.com", question, 1)
	req = strings.Replace(req, `"model":"`, `"model":"`+modelName, 1)
	return redactRaw(t, e, "openai", "/v1/chat/completions", []byte(req), []byte(llamaUntimed), func(c *model.Case) { c.Agent = agent })
}

// TC-267: the same request from two agents is two cases, not one seen
// twice; from one agent it is still one (AC15.1.2).
func TestTheSameRequestFromTwoAgentsIsTwoCases(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	for _, agent := range []string{"planner", "scribe", "planner", ""} {
		if _, err := g.SaveCase(ctx, agentCase(t, e, "same question", "", agent), SaveOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	cases, err := g.Cases(ctx, Filter{})
	if err != nil || len(cases) != 3 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	hits := map[string]int{}
	for _, c := range cases {
		hits[c.Agent] = c.HitCount
	}
	if !reflect.DeepEqual(hits, map[string]int{"planner": 2, "scribe": 1, "": 1}) {
		t.Errorf("hit counts by agent: %v", hits)
	}
	if v, err := g.SchemaVersion(ctx); err != nil || v != 7 {
		t.Errorf("golden schema version %d, %v; want 7", v, err)
	}
}

// TC-268: the agent filter selects one agent's cases for every query, the
// agents summary counts them, and export and import keep the label
// (AC15.1.3).
func TestAgentFilterAndSummary(t *testing.T) {
	g, e := newGolden(t), testEngine(t)
	var all []redact.Redacted
	for _, c := range []struct{ q, model, agent string }{
		{"one", "a-", "planner"}, {"two", "b-", "planner"}, {"three", "a-", "scribe"}, {"four", "a-", ""},
	} {
		all = append(all, agentCase(t, e, c.q, c.model, c.agent))
	}
	if _, err := g.SaveCases(ctx, all, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	cases, err := g.Cases(ctx, Filter{Agent: "planner"})
	if err != nil || len(cases) != 2 || cases[0].Agent != "planner" || cases[1].Agent != "planner" {
		t.Fatalf("planner's cases: %+v, %v", cases, err)
	}
	if n, err := g.Count(ctx, Filter{Agent: "scribe"}); err != nil || n != 1 {
		t.Errorf("count scribe = %d, %v", n, err)
	}
	if m, err := g.Metrics(ctx, Filter{Agent: "planner"}); err != nil || len(m) != 2 {
		t.Errorf("planner's metrics: %d, %v", len(m), err)
	}
	if p, err := g.PromptsOf(ctx, Filter{Agent: "planner"}); err != nil || len(p) != 1 || p[0].Cases != 2 {
		t.Errorf("planner's prompts: %+v, %v", p, err)
	}

	agents, err := g.Agents(ctx, Filter{})
	if err != nil || len(agents) != 3 {
		t.Fatalf("agents: %+v, %v", agents, err)
	}
	// Labelled agents by name, then the cases without a label.
	planner, scribe, none := agents[0], agents[1], agents[2]
	if planner.Agent != "planner" || planner.Cases != 2 || len(planner.Models) != 2 || len(planner.Prompts) != 1 {
		t.Errorf("planner: %+v", planner)
	}
	if scribe.Agent != "scribe" || scribe.Cases != 1 || none.Agent != "" || none.Cases != 1 {
		t.Errorf("scribe %+v, unlabelled %+v", scribe, none)
	}

	var exported bytes.Buffer
	if n, err := g.ExportOf(ctx, &exported, Filter{Agent: "planner"}); err != nil || n != 2 || strings.Count(exported.String(), `"agent":"planner"`) != 2 {
		t.Fatalf("planner's export: %d, %v\n%s", n, err, exported.String())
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
	if n, err := other.Count(ctx, Filter{Agent: "planner"}); err != nil || n != 2 {
		t.Errorf("imported planner cases: %d, %v", n, err)
	}
}
