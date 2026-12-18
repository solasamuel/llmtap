package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const module = "github.com/solasamuel/llmtap"

// profile builds a cover profile. Each entry is "pkg/file.go covered total":
// one block of `covered` statements that ran and one of the rest that did not.
func profile(entries ...[3]any) string {
	var b strings.Builder
	b.WriteString("mode: atomic\n")
	for _, e := range entries {
		file, covered, total := e[0].(string), e[1].(int), e[2].(int)
		b.WriteString(module + "/" + file + ":1.1,2.2 " + itoa(covered) + " 1\n")
		b.WriteString(module + "/" + file + ":3.1,4.2 " + itoa(total-covered) + " 0\n")
	}
	return b.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for ; n > 0; n /= 10 {
		d = append([]byte{byte('0' + n%10)}, d...)
	}
	return string(d)
}

func check(t *testing.T, prof string, rules ...string) (string, bool) {
	t.Helper()
	parsed, err := parseRules(rules)
	if err != nil {
		t.Fatal(err)
	}
	report, ok, err := gate(strings.NewReader(prof), module, parsed)
	if err != nil {
		t.Fatal(err)
	}
	return report, ok
}

func TestPassesWhenEveryThresholdIsMet(t *testing.T) {
	prof := profile([3]any{"internal/redact/redact.go", 96, 100}, [3]any{"internal/cli/root.go", 85, 100})
	report, ok := check(t, prof, "internal/...=80", "internal/redact=95")
	if !ok {
		t.Fatalf("gate failed:\n%s", report)
	}
}

// TC-012: internal/redact at 80% against a 95% threshold fails and names the package.
func TestFailsBelowPackageThresholdAndNamesThePackage(t *testing.T) {
	prof := profile([3]any{"internal/redact/redact.go", 80, 100}, [3]any{"internal/cli/root.go", 100, 100})
	report, ok := check(t, prof, "internal/...=80", "internal/redact=95")
	if ok {
		t.Fatalf("gate passed:\n%s", report)
	}
	var failing string
	for _, line := range strings.Split(report, "\n") {
		if strings.HasPrefix(line, "FAIL") {
			failing += line + "\n"
		}
	}
	if !strings.Contains(failing, "internal/redact") || !strings.Contains(failing, "80.0%") || !strings.Contains(failing, "95") {
		t.Errorf("failure line should name the package, its coverage and the threshold:\n%s", report)
	}
	if strings.Contains(failing, "internal/...") {
		t.Errorf("the tree rule is met (90%%) and must not fail:\n%s", report)
	}
}

func TestTreeRuleAggregatesStatementsAcrossPackages(t *testing.T) {
	// 10/10 and 60/90: 70% by statements, though the package average is 83%.
	prof := profile([3]any{"internal/a/a.go", 10, 10}, [3]any{"internal/b/b.go", 60, 90})
	report, ok := check(t, prof, "internal/...=80")
	if ok || !strings.Contains(report, "70.0%") {
		t.Fatalf("want failure at 70.0%%:\n%s", report)
	}
}

func TestTreeRuleIgnoresPackagesOutsideIt(t *testing.T) {
	prof := profile([3]any{"internal/a/a.go", 9, 10}, [3]any{"main.go", 0, 50}, [3]any{"tools/covergate/main.go", 0, 50})
	if report, ok := check(t, prof, "internal/...=80"); !ok {
		t.Fatalf("gate failed:\n%s", report)
	}
}

func TestRuleForAPackageThatDoesNotExistYetIsSkipped(t *testing.T) {
	prof := profile([3]any{"internal/cli/root.go", 90, 100})
	report, ok := check(t, prof, "internal/judge=95")
	if !ok {
		t.Fatalf("gate failed:\n%s", report)
	}
	if !strings.Contains(report, "SKIP") || !strings.Contains(report, "internal/judge") {
		t.Errorf("a skipped rule must be reported:\n%s", report)
	}
}

func TestBlocksRepeatedAcrossTestBinariesCountOnce(t *testing.T) {
	prof := "mode: atomic\n" +
		module + "/internal/a/a.go:1.1,2.2 10 0\n" +
		module + "/internal/a/a.go:1.1,2.2 10 3\n" + // same block, hit by another test binary
		module + "/internal/a/a.go:3.1,4.2 10 0\n"
	report, _ := check(t, prof, "internal/a=50")
	if !strings.Contains(report, "50.0%") {
		t.Fatalf("want 10 of 20 statements = 50.0%%:\n%s", report)
	}
}

func TestBadInput(t *testing.T) {
	if _, err := parseRules([]string{"internal/redact"}); err == nil {
		t.Error("rule without a threshold accepted")
	}
	if _, err := parseRules([]string{"internal/redact=lots"}); err == nil {
		t.Error("non-numeric threshold accepted")
	}
	if _, err := parseRules([]string{"internal/redact=140"}); err == nil {
		t.Error("threshold above 100 accepted")
	}
	if _, _, err := gate(strings.NewReader("mode: atomic\nnot a profile line\n"), module, nil); err == nil {
		t.Error("malformed profile accepted")
	}
	if _, _, err := gate(strings.NewReader(""), module, nil); err == nil {
		t.Error("empty profile accepted")
	}
}

// TC-012 end to end: the command exits non-zero and names the package.
func TestRunExitCodes(t *testing.T) {
	write := func(body string) string {
		p := filepath.Join(t.TempDir(), "coverage.out")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	low := write(profile([3]any{"internal/redact/redact.go", 80, 100}))

	var out, errb bytes.Buffer
	if code := run(low, module, []string{"internal/redact=95"}, &out, &errb); code != 1 {
		t.Errorf("below threshold: exit = %d, want 1", code)
	}
	if !strings.Contains(out.String(), "FAIL  internal/redact") {
		t.Errorf("report = %q", out.String())
	}
	if code := run(low, module, []string{"internal/redact=80"}, &out, &errb); code != 0 {
		t.Errorf("at threshold: exit = %d, want 0", code)
	}
	if code := run(low, module, []string{"nonsense"}, &out, &errb); code != 2 {
		t.Errorf("bad rule: exit = %d, want 2", code)
	}
	if code := run(filepath.Join(t.TempDir(), "missing.out"), module, nil, &out, &errb); code != 2 {
		t.Errorf("missing profile: exit = %d, want 2", code)
	}
	if code := run(write("garbage\n"), module, nil, &out, &errb); code != 2 {
		t.Errorf("malformed profile: exit = %d, want 2", code)
	}
}
