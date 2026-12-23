package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/mcpserver"
	"github.com/solasamuel/llmtap/internal/model"
)

const sysVault = "You keep the vault. Say nothing of what is in it."

// agentRig is a replay rig over a store of three agents' cases: the
// planner (3 cases) and the scribe (2) share one system prompt, and the
// keeper (1) has another.
func agentRig(t *testing.T) *replayRig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cases.db")
	now := time.Now()
	var cases []model.Case
	for i, s := range []struct{ agent, system, user, reply string }{
		{"planner", sysCareful, "Plan monday", "Monday is planned."},
		{"planner", sysCareful, "Cancel order 7", "Cancelled."},
		{"planner", sysCareful, "Plan friday", "Friday is planned."},
		{"scribe", sysCareful, "Write it up", "Written."},
		{"scribe", sysCareful, "Write to the bank", "Sent."},
		{"keeper", sysVault, "File this", "Filed."},
	} {
		c := seed{"anthropic", "claude-a", s.system, s.user, s.reply, now.Add(time.Duration(i-10) * time.Minute), nil}.build(t)
		c.Agent = s.agent
		cases = append(cases, c)
	}
	addRaw(t, path, cases...)
	return &replayRig{t: t, store: path, state: filepath.Join(t.TempDir(), "state"), up: fakellm.New(t),
		env: map[string]string{"ANTHROPIC_API_KEY": replayAnthropicKey, "OPENAI_API_KEY": replayOpenAIKey}}
}

// TC-271: a change to one agent's prompt is gated on that agent's cases
// alone, though another agent shares its prompt fingerprint: the filter
// selects the cases, and the ambiguity guard and the gate see only them.
// The filter is stored with the run. A run over several agents gives its
// verdict counts per agent, in the report and the JSON report (AC15.2.3,
// AC15.2.4).
func TestOneAgentsPromptChangeIsGatedAlone(t *testing.T) {
	r := agentRig(t)
	r.scriptJudge("Cancel order 7")
	v2 := filepath.Join(t.TempDir(), "planner-v2.md")
	if err := os.WriteFile(v2, []byte("You plan, tersely."), 0o600); err != nil {
		t.Fatal(err)
	}

	// Without a selection the new prompt could replace either of two.
	if code, _, stderr := r.run("--prompt", v2, "--judge"); code != exit.Usage {
		t.Fatalf("a prompt for a store with two system prompts: exit %d\n%s", code, stderr)
	}
	code, stdout, stderr := r.run("--filter", "agent=planner", "--prompt", v2, "--judge")
	if code != exit.Regression {
		t.Fatalf("exit %d, want 1\n%s\n%s", code, stdout, stderr)
	}
	replays, judged := r.calls()
	if len(replays) != 3 || len(judged) != 3 {
		t.Fatalf("%d replays and %d judge calls, want the planner's 3 and 3", len(replays), len(judged))
	}
	for _, req := range replays {
		if !strings.Contains(string(req.Body), "You plan, tersely.") || strings.Contains(string(req.Body), "Write") || strings.Contains(string(req.Body), "File this") {
			t.Errorf("a request that is not the planner's with the new prompt: %s", req.Body)
		}
	}
	first, results := r.last()
	if first.Filter.Agent != "planner" || len(results) != 3 {
		t.Errorf("the run's filter %+v, %d results", first.Filter, len(results))
	}
	if strings.Contains(strings.ToLower(stdout), "by agent") {
		t.Errorf("a run of one agent's cases reports per agent:\n%s", stdout)
	}

	// Last-turn selection combines with the agent filter (AC15.2.1).
	if code, stdout, stderr := r.run("--filter", "agent=planner", "--last-turn", "--baseline", "--dry-run"); code != exit.OK || !strings.Contains(stdout, "3 cases") {
		t.Errorf("--last-turn with an agent filter: exit %d\n%s%s", code, stdout, stderr)
	}

	// Both agents that share the prompt, in one run.
	file := filepath.Join(t.TempDir(), "report.json")
	code, stdout, stderr = r.run("--prompt-id", model.PromptFingerprint(sysCareful), "--prompt", v2, "--judge", "--report-json", file)
	if code != exit.Regression {
		t.Fatalf("exit %d, want 1\n%s\n%s", code, stdout, stderr)
	}
	lower := strings.ToLower(stdout)
	for _, want := range []string{"by agent", "planner", "scribe"} {
		if !strings.Contains(lower, want) {
			t.Errorf("the report lacks %q:\n%s", want, stdout)
		}
	}
	doc, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Agents []struct {
			Agent  string `json:"agent"`
			Counts struct {
				Cases, Equivalent, Regressed int
			} `json:"counts"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(doc, &rep); err != nil || len(rep.Agents) != 2 {
		t.Fatalf("agents in the JSON report: %+v, %v", rep.Agents, err)
	}
	if p, s := rep.Agents[0], rep.Agents[1]; p.Agent != "planner" || p.Counts.Cases != 3 || p.Counts.Regressed != 1 || p.Counts.Equivalent != 2 ||
		s.Agent != "scribe" || s.Counts.Cases != 2 || s.Counts.Regressed != 0 || s.Counts.Equivalent != 2 {
		t.Errorf("agents in the JSON report: %+v", rep.Agents)
	}
	// The stored run reports the same later.
	second, _ := r.last()
	if code, stdout, stderr := run(t, noEnv, "report", second.ID, "--store", r.store, "--state-dir", r.state); !strings.Contains(strings.ToLower(stdout), "by agent") {
		t.Errorf("report %s: exit %d\n%s%s", second.ID, code, stdout, stderr)
	}
}

// TC-270: stats --by agent prints, for each agent, the per-model rows of
// stats: cases, tokens, cost and latency, and throughput where the cases
// carry timings (AC15.2.2).
func TestStatsByAgent(t *testing.T) {
	timed, plain := fakellm.New(t), fakellm.New(t)
	fast := llamaA()
	fast.PrefillRate, fast.DecodeRate, fast.Reply = 400, 40, "one two three four"
	timed.ServeLlama(fast)
	config := "control_headers: {agent: " + agentHeader + "}\n" + llamaConfig(timed, "") + "  - {name: plain, prefix: /plain, upstream: \"" + plain.URL + "\", auth: none}\n"
	s := startRouted(t, config, nil)
	s.say("local", "planner", "qwen3.5-4b", "You plan.", "plan monday")
	s.say("local", "planner", "qwen3.5-4b", "You plan.", "plan tuesday and wednesday")
	s.say("plain", "planner", "model-b", "You plan.", "plan thursday")
	s.say("plain", "scribe", "model-b", "You write.", "write it up")
	s.stop()
	at := []string{"--store", s.store, "--state-dir", s.state, "--config", s.config}

	type group struct {
		Model        string `json:"model"`
		Cases        int    `json:"cases"`
		InputTokens  int64  `json:"input_tokens"`
		OutputTokens int64  `json:"output_tokens"`
	}
	type block struct {
		Agent      string  `json:"agent"`
		Models     []group `json:"models"`
		Total      group   `json:"total"`
		Throughput []struct {
			Model string `json:"model"`
		} `json:"throughput"`
	}
	stats := func(args ...string) (models []group, total group, agents []block) {
		t.Helper()
		code, stdout, stderr := run(t, noEnv, append(append([]string{"stats", "--json"}, args...), at...)...)
		var doc struct {
			Models []group `json:"models"`
			Total  group   `json:"total"`
			Agents []block `json:"agents"`
		}
		if err := json.Unmarshal([]byte(stdout), &doc); code != exit.OK || err != nil {
			t.Fatalf("stats %v: exit %d, %v\n%s%s", args, code, err, stdout, stderr)
		}
		return doc.Models, doc.Total, doc.Agents
	}
	_, _, agents := stats("--by", "agent")
	if len(agents) != 2 || agents[0].Agent != "planner" || agents[1].Agent != "scribe" {
		t.Fatalf("agents: %+v", agents)
	}
	// Each agent's block is what stats says of that agent's cases alone.
	for _, a := range agents {
		models, total, _ := stats("--filter", "agent="+a.Agent)
		if len(a.Models) != len(models) || a.Total != total {
			t.Errorf("%s: %+v total %+v, want %+v total %+v", a.Agent, a.Models, a.Total, models, total)
			continue
		}
		for i := range models {
			if a.Models[i] != models[i] {
				t.Errorf("%s: model row %+v, want %+v", a.Agent, a.Models[i], models[i])
			}
		}
	}
	planner, scribe := agents[0], agents[1]
	if planner.Total.Cases != 3 || len(planner.Models) != 2 || planner.Models[0].Model != "model-b" || planner.Models[0].Cases != 1 ||
		planner.Models[1].Model != "qwen3.5-4b" || planner.Models[1].Cases != 2 || planner.Total.InputTokens <= 0 || planner.Total.OutputTokens <= 0 {
		t.Errorf("planner: %+v", planner)
	}
	if scribe.Total.Cases != 1 || len(scribe.Models) != 1 || scribe.Models[0].Model != "model-b" {
		t.Errorf("scribe: %+v", scribe)
	}
	if len(planner.Throughput) != 1 || planner.Throughput[0].Model != "qwen3.5-4b" || len(scribe.Throughput) != 0 {
		t.Errorf("throughput: planner %+v, scribe %+v", planner.Throughput, scribe.Throughput)
	}

	code, stdout, stderr := run(t, noEnv, append([]string{"stats", "--by", "agent"}, at...)...)
	if code != exit.OK {
		t.Fatalf("stats --by agent: exit %d\n%s", code, stderr)
	}
	p, sc := strings.Index(stdout, "Agent planner"), strings.Index(stdout, "Agent scribe")
	if p < 0 || sc < p {
		t.Fatalf("stats --by agent:\n%s", stdout)
	}
	if block := stdout[p:sc]; !strings.Contains(block, "qwen3.5-4b") || !strings.Contains(block, "model-b") || !strings.Contains(block, "PREFILL") {
		t.Errorf("the planner's block:\n%s", block)
	}
	if block := stdout[sc:]; !strings.Contains(block, "model-b") || strings.Contains(block, "qwen3.5-4b") || strings.Contains(block, "PREFILL") {
		t.Errorf("the scribe's block:\n%s", block)
	}
	if code, _, stderr := run(t, noEnv, append([]string{"stats", "--by", "route"}, at...)...); code != exit.Usage || !strings.Contains(stderr, "--by") {
		t.Errorf("stats --by route: exit %d\n%s", code, stderr)
	}
}

// TC-272: the MCP tools cases and replay_regression take an agent
// argument with the meaning of --filter agent=NAME; an agent no case has
// is an error result that names it (AC15.2.5).
func TestMCPToolsAcceptAnAgent(t *testing.T) {
	r := agentRig(t)
	r.scriptJudge("Cancel order 7")
	m := startMCP(t, r, nil)

	var listed mcpserver.CasesOutput
	decodeResult(t, m.call(mcpserver.ToolCases, map[string]any{"agent": "planner"}), &listed)
	if listed.Total != 3 || len(listed.Cases) != 3 {
		t.Fatalf("cases for the planner: total %d, %d listed", listed.Total, len(listed.Cases))
	}
	for _, c := range listed.Cases {
		if c.Agent != "planner" {
			t.Errorf("case %d: agent %q", c.ID, c.Agent)
		}
	}

	var out mcpserver.ReplayOutput
	decodeResult(t, m.call(mcpserver.ToolReplay, map[string]any{"prompt": "You plan, tersely.", "agent": "planner", "model": "claude-sonnet-5-5"}), &out)
	if c := out.Counts; c.Cases != 3 || c.Replayed != 3 || c.Regressed != 1 || c.Equivalent != 2 {
		t.Errorf("counts %+v", c)
	}
	if replays, _ := r.calls(); len(replays) != 3 {
		t.Errorf("%d replays, want the planner's 3", len(replays))
	}
	if run, _ := r.last(); run.Filter.Agent != "planner" {
		t.Errorf("the run's filter: %+v", run.Filter)
	}

	sent := len(r.up.Requests())
	for _, tool := range []string{mcpserver.ToolCases, mcpserver.ToolReplay} {
		for _, agent := range []string{"nobody", "two words"} {
			args := map[string]any{"agent": agent}
			if tool == mcpserver.ToolReplay {
				args["prompt"] = "You plan, tersely."
			}
			res := m.call(tool, args)
			if !res.IsError || !strings.Contains(resultText(res), agent) {
				t.Errorf("%s with the agent %q: error %v\n%s", tool, agent, res.IsError, resultText(res))
			}
		}
	}
	if len(r.up.Requests()) != sent {
		t.Error("requests were sent for an agent no case has")
	}
}
