package cli

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// documents are the pages whose commands must exist.
var documents = []string{"README.md", "SECURITY.md", "CHANGELOG.md", "docs/ci.md", "docs/agents.md", "docs/pi.md", "docs/local-regression.md", "skills/llmtap/SKILL.md"}

var (
	fence      = regexp.MustCompile("(?s)```[a-z]*\n(.*?)```")
	inlineCode = regexp.MustCompile("`(llmtap [^`\n]+)`")
)

// commandLines finds every llmtap command line in a document: lines of
// code blocks that start with llmtap (after a prompt sign, with trailing
// backslashes joined), and inline code that starts with llmtap.
func commandLines(doc string) []string {
	var out []string
	for _, block := range fence.FindAllStringSubmatch(doc, -1) {
		joined := strings.ReplaceAll(block[1], "\\\n", " ")
		for _, line := range strings.Split(joined, "\n") {
			line = strings.TrimPrefix(strings.TrimSpace(line), "$ ")
			if strings.HasPrefix(line, "llmtap ") {
				out = append(out, line)
			}
		}
	}
	for _, m := range inlineCode.FindAllStringSubmatch(fence.ReplaceAllString(doc, ""), -1) {
		out = append(out, m[1])
	}
	return out
}

// checkCommand reports what in a command line llmtap does not have.
func checkCommand(root *cobra.Command, line string) []string {
	line, _, _ = strings.Cut(line, " #")
	line, _, _ = strings.Cut(line, " | ")
	line, _, _ = strings.Cut(line, " > ")
	fields := strings.Fields(line)[1:]
	cmd, rest, err := root.Find(fields)
	if err != nil {
		return []string{err.Error()}
	}
	var problems []string
	if cmd == root && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		problems = append(problems, "no command "+rest[0])
	}
	for _, f := range rest {
		if !strings.HasPrefix(f, "--") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(f, "--"), "=")
		name = strings.TrimRight(name, ".,;:)")
		if name == "" || name == "help" {
			continue
		}
		if cmd.Flags().Lookup(name) == nil && cmd.InheritedFlags().Lookup(name) == nil && root.PersistentFlags().Lookup(name) == nil {
			problems = append(problems, "llmtap "+cmd.Name()+" has no flag --"+name)
		}
	}
	return problems
}

// TC-144: every llmtap command and flag the documentation shows exists
// (AC10.1.1, AC10.1.3).
func TestDocumentedCommandsExist(t *testing.T) {
	root := (&app{}).rootCmd()
	for _, name := range documents {
		data, err := os.ReadFile(repoFile(name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		lines := commandLines(string(data))
		if name == "README.md" && len(lines) < 10 {
			t.Errorf("README.md shows only %d llmtap commands", len(lines))
		}
		for _, line := range lines {
			for _, problem := range checkCommand(root, line) {
				t.Errorf("%s: %q: %s", name, line, problem)
			}
		}
	}
	// The check itself catches what it should.
	for line, want := range map[string]string{
		"llmtap replay --stoer cases.db": "--stoer",
		"llmtap replya --store cases.db": "replya",
		"llmtap report --judge":          "--judge",
	} {
		if got := strings.Join(checkCommand(root, line), "; "); !strings.Contains(got, want) {
			t.Errorf("%q passed the check (%q)", line, got)
		}
	}
	if got := checkCommand(root, "llmtap replay --store cases.db --prompt p.md --judge --max-cost=2 | tee out.txt"); len(got) != 0 {
		t.Errorf("a good command failed the check: %v", got)
	}
}

// AC10.1.1 and AC10.1.3: the README leads with regression, and covers
// what the backlog says it must.
func TestReadmeCoversWhatItMust(t *testing.T) {
	data, err := os.ReadFile(repoFile("README.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	// The lead is what comes before the first section.
	lead, _, _ := strings.Cut(doc, "\n## ")
	if !strings.Contains(strings.ToLower(lead), "regression") {
		t.Errorf("the README does not lead with regression:\n%s", lead)
	}
	for what, want := range map[string]string{
		"the demo":                 "make demo",
		"quickstart for Claude":    "https://api.anthropic.com",
		"quickstart for OpenAI":    "https://api.openai.com",
		"redaction":                "[REDACTED:",
		"fixtures":                 "llmtap export",
		"the judge-bias note":      "same model",
		"known limitations":        "## Limitations",
		"a GitHub Actions snippet": "uses: actions/checkout",
		"exit codes":               "| 1 |",
		"the security page":        "SECURITY.md",
		"agents":                   "docs/agents.md",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("the README does not cover %s (no %q)", what, want)
		}
	}
	// Relative links point at files that exist.
	for _, m := range regexp.MustCompile(`\]\(([^)#:]+)(#[^)]*)?\)`).FindAllStringSubmatch(doc, -1) {
		if _, err := os.Stat(repoFile(m[1])); err != nil {
			t.Errorf("the README links to %s, which does not exist", m[1])
		}
	}
}
