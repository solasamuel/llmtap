package store

import (
	"os/exec"
	"strings"
	"testing"
)

// TC-060: a raw case cannot be saved; the program that tries does not
// compile (AC4.3.1).
func TestRawCaseCannotBeSaved(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the compiler")
	}
	out, err := exec.Command("go", "build", "-o", t.TempDir()+"/out", "./testdata/rawsave").CombinedOutput()
	if err == nil {
		t.Fatal("testdata/rawsave compiled; a raw case can be handed to the store")
	}
	for _, want := range []string{
		"cannot use raw (variable of struct type model.Case) as redact.Redacted value in argument to g.SaveCase",
		"as []redact.Redacted value in argument to g.SaveCases",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the build failed, but not with %q:\n%s", want, out)
		}
	}
	if n := strings.Count(string(out), "\n"); n != 3 { // the package line and the two errors
		t.Errorf("the build failed for more reasons than the two expected:\n%s", out)
	}
}
