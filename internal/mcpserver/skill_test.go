package mcpserver

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TC-141: the skill's frontmatter parses and names it, and its body tells
// the agent to check a prompt edit and to hold it back while anything
// regressed (AC9.4.1).
func TestSkillFrontmatterAndInstructions(t *testing.T) {
	data, err := os.ReadFile("../../skills/llmtap/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	head, body, ok := strings.Cut(strings.TrimPrefix(string(data), "---\n"), "\n---\n")
	if !strings.HasPrefix(string(data), "---\n") || !ok {
		t.Fatal("SKILL.md does not start with a frontmatter block")
	}
	var meta map[string]any
	if err := yaml.Unmarshal([]byte(head), &meta); err != nil {
		t.Fatalf("frontmatter: %v", err)
	}
	name, _ := meta["name"].(string)
	description, _ := meta["description"].(string)
	if name != "llmtap" || !regexp.MustCompile(`^[a-z0-9-]{1,64}$`).MatchString(name) {
		t.Errorf("name %q", name)
	}
	if len(description) < 40 || len(description) > 1024 || !strings.Contains(description, "prompt") {
		t.Errorf("description %q: want one that says when to use the skill, within 1024 characters", description)
	}
	for _, want := range []string{ToolReplay, ToolCases, "prompt_id", "prompt_patch", VerdictRegressed, VerdictInconclusive, "run_id"} {
		if !strings.Contains(body, want) {
			t.Errorf("the skill does not mention %q", want)
		}
	}
	lower := strings.ToLower(body)
	if !strings.Contains(lower, "after") || !strings.Contains(lower, "do not present") {
		t.Error("the skill does not say to run the check after an edit, or not to present an edit that regressed")
	}
}

// AC9.4.2: the install notes carry an .mcp.json that parses and starts
// `llmtap mcp`, and say where the skill goes.
func TestInstallNotes(t *testing.T) {
	data, err := os.ReadFile("../../docs/agents.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	block := regexp.MustCompile("(?s)```json\n(.*?)```").FindStringSubmatch(doc)
	if block == nil {
		t.Fatal("no json block in docs/agents.md")
	}
	var cfg struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(block[1]), &cfg); err != nil {
		t.Fatalf(".mcp.json example: %v", err)
	}
	s, ok := cfg.Servers["llmtap"]
	if !ok || s.Command != "llmtap" || len(s.Args) == 0 || s.Args[0] != "mcp" {
		t.Errorf("servers %+v: want llmtap started as `llmtap mcp`", cfg.Servers)
	}
	for name, value := range s.Env {
		if strings.Contains(name, "API_KEY") && !strings.HasPrefix(value, "${") {
			t.Errorf("the example carries a value for %s; it must refer to the environment", name)
		}
	}
	for _, want := range []string{".mcp.json", "skills/llmtap", ".claude/skills", "mcp.max_cases", "mcp.max_cost_usd", "ANTHROPIC_API_KEY"} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/agents.md does not mention %q", want)
		}
	}
}
