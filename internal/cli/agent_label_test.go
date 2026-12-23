package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
)

const agentHeader = "x-llmtap-agent"

func agentConfig(local *fakellm.Server, control string) string {
	return fmt.Sprintf(`control_headers: {%s}
routes:
  - {name: local, prefix: /local, upstream: %q, auth: none}
  - {name: vault, prefix: /vault, upstream: %q, auth: none, agent: vault}
`, control, local.URL, local.URL)
}

// say sends one chat request through a route, as an agent when one is
// given, and waits for it to be stored.
func (s *routedSession) say(route, agent, modelName, system, text string) {
	s.t.Helper()
	before := s.stored()
	body, _ := json.Marshal(map[string]any{"model": modelName, "messages": []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": text}}})
	var headers map[string]string
	if agent != "" {
		headers = map[string]string{agentHeader: agent}
	}
	if code := s.post("/"+route+"/v1/chat/completions", string(body), headers); code != 200 {
		s.t.Fatalf("status %d\n%s", code, s.stderr.String())
	}
	s.settle(before + 1)
}

// TC-266: the agent of a request is the configured header when it is a
// valid label, else the route's agent, else nothing. A header that is
// not a label, or that looks like a secret, leaves the agent empty, is
// counted, and its value is stored nowhere. The header is removed before
// forwarding unless control_headers.forward is set, and a header name
// that could carry a credential is a configuration error (AC15.1.1).
func TestAgentLabelFromHeaderOrRoute(t *testing.T) {
	local := fakellm.New(t)
	keyShaped := "sk-" + "ant-api03-" + strings.Repeat("Ab3dEf9h", 6)
	s := startRouted(t, agentConfig(local, "agent: "+agentHeader), nil)
	s.say("local", "planner", "m", "sys", "from the planner")
	s.say("local", "two words", "m", "sys", "from a header with spaces")
	s.say("local", strings.Repeat("a", 80), "m", "sys", "from a header of eighty bytes")
	s.say("local", keyShaped, "m", "sys", "from a header shaped like a key")
	s.say("vault", "", "m", "sys", "from the vault route")
	s.say("vault", "scribe", "m", "sys", "from the scribe on the vault route")
	s.say("local", "", "m", "sys", "from nobody")
	summary := s.stop()

	got := map[string]string{}
	for _, c := range casesJSON(t, s.store) {
		id := fmt.Sprint(c["id"])
		code, stdout, stderr := run(t, noEnv, "cases", "show", id, "--store", s.store)
		if code != exit.OK {
			t.Fatalf("cases show: exit %d\n%s", code, stderr)
		}
		agent, _ := c["agent"].(string)
		for _, said := range []string{"from the planner", "spaces", "eighty bytes", "like a key", "from the vault route", "from the scribe", "from nobody"} {
			if strings.Contains(stdout, said) {
				got[said] = agent
			}
		}
		if strings.Contains(strings.ToLower(stdout), agentHeader) {
			t.Errorf("case %s stores the control header:\n%s", id, stdout)
		}
	}
	want := map[string]string{"from the planner": "planner", "spaces": "", "eighty bytes": "", "like a key": "", "from the vault route": "vault", "from the scribe": "scribe", "from nobody": ""}
	for said, agent := range want {
		if g, ok := got[said]; !ok || g != agent {
			t.Errorf("%q: agent %q (stored %v), want %q", said, g, ok, agent)
		}
	}
	if !regexp.MustCompile(`agent labels\s+3 invalid`).MatchString(summary) {
		t.Errorf("the invalid labels are not counted:\n%s", summary)
	}
	raw, err := os.ReadFile(s.store)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), keyShaped) || strings.Contains(summary, keyShaped) || strings.Contains(s.stderr.String(), keyShaped) {
		t.Error("a header value shaped like a key was kept")
	}
	if strings.Contains(string(raw), strings.Repeat("a", 80)) || strings.Contains(string(raw), "two words") {
		t.Error("an invalid header value was stored")
	}
	for _, req := range local.Requests() {
		if req.Header.Get(agentHeader) != "" {
			t.Errorf("the upstream was sent %s: %q", agentHeader, req.Header.Get(agentHeader))
		}
	}

	// With forward set the upstream sees it; the label is the same.
	other := fakellm.New(t)
	f := startRouted(t, agentConfig(other, "agent: "+agentHeader+", forward: true"), nil)
	f.say("local", "planner", "m", "sys", "forwarded")
	f.stop()
	if reqs := other.Requests(); len(reqs) != 1 || reqs[0].Header.Get(agentHeader) != "planner" {
		t.Errorf("with forward set the upstream was not sent the header")
	}
	if cs := casesJSON(t, f.store); len(cs) != 1 || cs[0]["agent"] != "planner" {
		t.Errorf("forwarded case: %v", cs)
	}

	// Off by default: the header is like any other.
	third := fakellm.New(t)
	off := startRouted(t, localRoute(third, ""), nil)
	off.say("local", "planner", "m", "sys", "no control header configured")
	off.stop()
	if reqs := third.Requests(); len(reqs) != 1 || reqs[0].Header.Get(agentHeader) != "planner" {
		t.Errorf("with no control header configured the request was changed")
	}
	if cs := casesJSON(t, off.store); len(cs) != 1 || cs[0]["agent"] != nil {
		t.Errorf("with no control header configured the case has an agent: %v", cs)
	}

	bad := writeConfig(t, agentConfig(local, "agent: x-agent-token"))
	code, _, stderr := runFor(t, noEnv, "record", "--config", bad, "--store", filepath.Join(t.TempDir(), "c.db"), "--state-dir", t.TempDir(), "--listen", "127.0.0.1:0")
	if code != exit.Usage || !strings.Contains(stderr, "control_headers.agent") {
		t.Errorf("a control header named like a credential: exit %d\n%s", code, stderr)
	}
}

// TC-268: --filter agent=NAME limits cases, prompts, stats, export and
// replay to one agent's cases, and llmtap agents lists each agent with
// its case count, models and prompt fingerprints, as text and as JSON
// (AC15.1.3).
func TestAgentFilterAndAgentsCommand(t *testing.T) {
	local := fakellm.New(t)
	s := startRouted(t, agentConfig(local, "agent: "+agentHeader), nil)
	s.say("local", "planner", "model-a", "You plan.", "plan monday")
	s.say("local", "planner", "model-b", "You plan.", "plan tuesday")
	s.say("local", "scribe", "model-a", "You write.", "write it up")
	s.say("vault", "", "model-a", "You keep secrets.", "file this")
	s.stop()
	at := []string{"--store", s.store, "--state-dir", s.state}
	planner := "agent=planner"

	cases := casesJSON(t, s.store, "--filter", planner)
	if len(cases) != 2 || cases[0]["agent"] != "planner" || cases[1]["agent"] != "planner" {
		t.Errorf("cases --filter %s: %v", planner, cases)
	}

	code, stdout, stderr := run(t, noEnv, append([]string{"prompts", "--json", "--filter", planner}, at[:2]...)...)
	var prompts struct {
		Prompts []struct {
			Fingerprint string `json:"fingerprint"`
			Cases       int    `json:"cases"`
		} `json:"prompts"`
	}
	if err := json.Unmarshal([]byte(stdout), &prompts); code != exit.OK || err != nil || len(prompts.Prompts) != 1 || prompts.Prompts[0].Cases != 2 {
		t.Fatalf("prompts --filter %s: exit %d, %v\n%s%s", planner, code, err, stdout, stderr)
	}
	plannerFP := prompts.Prompts[0].Fingerprint

	code, stdout, stderr = run(t, noEnv, append([]string{"stats", "--json", "--filter", planner, "--config", s.config}, at...)...)
	var st struct {
		Models []struct {
			Model string `json:"model"`
			Cases int    `json:"cases"`
		} `json:"models"`
		Total struct {
			Cases int `json:"cases"`
		} `json:"total"`
	}
	if err := json.Unmarshal([]byte(stdout), &st); code != exit.OK || err != nil || st.Total.Cases != 2 || len(st.Models) != 2 {
		t.Errorf("stats --filter %s: exit %d, %v\n%s%s", planner, code, err, stdout, stderr)
	}

	fixtures := filepath.Join(t.TempDir(), "planner.jsonl")
	if code, _, stderr := run(t, noEnv, append([]string{"export", "--filter", planner, "-o", fixtures}, at...)...); code != exit.OK {
		t.Fatalf("export: exit %d\n%s", code, stderr)
	}
	lines, err := os.ReadFile(fixtures)
	if err != nil || strings.Count(string(lines), "\n") != 2 || strings.Count(string(lines), `"agent":"planner"`) != 2 {
		t.Errorf("export --filter %s: %v\n%s", planner, err, lines)
	}

	code, stdout, stderr = run(t, noEnv, append([]string{"replay", "--baseline", "--dry-run", "--filter", planner, "--config", s.config}, at...)...)
	if code != exit.OK || !strings.Contains(stdout, "2 cases") {
		t.Errorf("replay --dry-run --filter %s: exit %d\n%s%s", planner, code, stdout, stderr)
	}
	sent := len(local.Requests())
	if code, _, stderr := run(t, noEnv, append([]string{"replay", "--baseline", "--filter", planner, "--config", s.config}, at...)...); code != exit.OK || len(local.Requests())-sent != 2 {
		t.Errorf("replay --filter %s: exit %d, %d requests\n%s", planner, code, len(local.Requests())-sent, stderr)
	}

	// A filter value that could not be a label is a usage error.
	if code, _, stderr := run(t, noEnv, append([]string{"cases", "--filter", "agent=two words"}, at[:2]...)...); code != exit.Usage || !strings.Contains(stderr, "agent") {
		t.Errorf("an agent filter that is not a label: exit %d\n%s", code, stderr)
	}

	code, stdout, stderr = run(t, noEnv, append([]string{"agents"}, at[:2]...)...)
	if code != exit.OK {
		t.Fatalf("agents: exit %d\n%s", code, stderr)
	}
	rows := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(rows) != 4 || !strings.HasPrefix(rows[0], "AGENT") {
		t.Fatalf("agents:\n%s", stdout)
	}
	for i, want := range [][]string{{"planner", "2", "model-a,model-b", plannerFP}, {"scribe", "1", "model-a"}, {"vault", "1", "model-a"}} {
		fields := strings.Fields(rows[i+1])
		if len(fields) < len(want) {
			t.Errorf("row %q", rows[i+1])
			continue
		}
		for j, w := range want {
			if fields[j] != w {
				t.Errorf("row %d field %d = %q, want %q\n%s", i+1, j, fields[j], w, stdout)
			}
		}
	}

	code, stdout, stderr = run(t, noEnv, append([]string{"agents", "--json"}, at[:2]...)...)
	var doc struct {
		Agents []struct {
			Agent   string   `json:"agent"`
			Cases   int      `json:"cases"`
			Models  []string `json:"models"`
			Prompts []string `json:"prompt_fingerprints"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); code != exit.OK || err != nil || len(doc.Agents) != 3 {
		t.Fatalf("agents --json: exit %d, %v\n%s%s", code, err, stdout, stderr)
	}
	first := doc.Agents[0]
	sort.Strings(first.Models)
	if first.Agent != "planner" || first.Cases != 2 || strings.Join(first.Models, ",") != "model-a,model-b" || len(first.Prompts) != 1 || first.Prompts[0] != plannerFP {
		t.Errorf("agents --json, planner: %+v", first)
	}
	if doc.Agents[1].Agent != "scribe" || doc.Agents[2].Agent != "vault" || doc.Agents[2].Cases != 1 {
		t.Errorf("agents --json: %+v", doc.Agents)
	}
}
