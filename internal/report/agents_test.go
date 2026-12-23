package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

func agentRun(agents ...string) Input {
	in := Input{Run: store.Run{ID: "r1", Status: store.RunComplete, JudgeModel: "anthropic:claude-haiku-5-5"}}
	in.Run.Override.Model = new(string)
	for i, agent := range agents {
		id := int64(i + 1)
		in.Run.CaseIDs = append(in.Run.CaseIDs, id)
		in.Cases = append(in.Cases, model.Case{ID: id, Model: "claude-a", Agent: agent})
		if id == 5 {
			in.Results = append(in.Results, store.Result{RunID: "r1", CaseID: id, Status: store.ResultReplayError, ErrorKind: "timeout"})
			continue
		}
		in.Results = append(in.Results, store.Result{RunID: "r1", CaseID: id, Status: store.ResultOK})
		outcome := store.OutcomeEquivalent
		if id == 2 {
			outcome = store.OutcomeRegressed
		}
		in.Verdicts = append(in.Verdicts, store.Verdict{RunID: "r1", CaseID: id, Status: store.VerdictOK, Outcome: outcome, Score: 0.5, Source: store.SourceJudge})
	}
	return in
}

// TC-271: a run that spans several agents reports its verdict counts per
// agent, in the text, the Markdown and the JSON report; a run of one
// agent's cases does not (AC15.2.3).
func TestVerdictCountsPerAgent(t *testing.T) {
	r := Build(agentRun("planner", "planner", "scribe", "", "scribe"))
	if len(r.Agents) != 3 {
		t.Fatalf("agents: %+v", r.Agents)
	}
	planner, scribe, none := r.Agents[0], r.Agents[1], r.Agents[2]
	if planner.Agent != "planner" || planner.Counts.Cases != 2 || planner.Counts.Regressed != 1 || planner.Counts.Equivalent != 1 || planner.Counts.Replayed != 2 {
		t.Errorf("planner: %+v", planner)
	}
	if scribe.Agent != "scribe" || scribe.Counts.Cases != 2 || scribe.Counts.Equivalent != 1 || scribe.Counts.ReplayErrors != 1 {
		t.Errorf("scribe: %+v", scribe)
	}
	if none.Agent != "" || none.Counts.Cases != 1 || none.Counts.Equivalent != 1 {
		t.Errorf("cases without an agent: %+v", none)
	}
	sum := Counts{}
	for _, a := range r.Agents {
		sum.Cases += a.Counts.Cases
		sum.Regressed += a.Counts.Regressed
		sum.Equivalent += a.Counts.Equivalent
		sum.ReplayErrors += a.Counts.ReplayErrors
	}
	if sum.Cases != r.Counts.Cases || sum.Regressed != r.Counts.Regressed || sum.Equivalent != r.Counts.Equivalent || sum.ReplayErrors != r.Counts.ReplayErrors {
		t.Errorf("the agents' counts %+v do not add up to the run's %+v", sum, r.Counts)
	}
	if r.Cases[0].Agent != "planner" || r.Cases[3].Agent != "" {
		t.Errorf("cases: %+v", r.Cases)
	}

	var text, md, doc bytes.Buffer
	Text(&text, r, TextOptions{})
	Markdown(&md, r)
	if err := JSON(&doc, r); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"text": text.String(), "markdown": md.String()} {
		lower := strings.ToLower(out)
		for _, want := range []string{"by agent", "planner", "scribe", "(none)", "1 regressed"} {
			if !strings.Contains(lower, want) {
				t.Errorf("%s lacks %q:\n%s", name, want, out)
			}
		}
	}
	var parsed struct {
		Agents []struct {
			Agent  string `json:"agent"`
			Counts Counts `json:"counts"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(doc.Bytes(), &parsed); err != nil || len(parsed.Agents) != 3 || parsed.Agents[0].Counts.Regressed != 1 {
		t.Errorf("JSON agents: %+v, %v", parsed.Agents, err)
	}
	if !bytes.Contains(Schema(), []byte(`"agents"`)) {
		t.Error("the schema does not describe agents")
	}

	one := Build(agentRun("planner", "planner"))
	var single bytes.Buffer
	Text(&single, one, TextOptions{})
	if one.Agents != nil || strings.Contains(strings.ToLower(single.String()), "by agent") {
		t.Errorf("a run of one agent's cases reports per agent: %+v\n%s", one.Agents, single.String())
	}
	if none := Build(agentRun("", "")); none.Agents != nil {
		t.Errorf("a run without agents reports per agent: %+v", none.Agents)
	}
}
