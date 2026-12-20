package cli

import (
	"encoding/json"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/report"
)

// AC8.2.1 to AC8.2.3: replay writes the three report files, also when the
// gate fails, and llmtap report writes the same files from the store.
func TestReportFiles(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge("Where is my parcel?")
	dir := t.TempDir()
	js, junit, md := filepath.Join(dir, "r.json"), filepath.Join(dir, "r.xml"), filepath.Join(dir, "r.md")
	code, stdout, stderr := r.run("--model", "claude-opus-5-5", "--judge", "--filter", "provider=anthropic",
		"--report-json", js, "--report-junit", junit, "--report-md", md)
	if code != exit.Regression {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var rep report.Report
	if err := json.Unmarshal(read(js), &rep); err != nil {
		t.Fatalf("JSON report: %v", err)
	}
	if rep.SchemaVersion != report.SchemaVersion || rep.Counts.Regressed != 1 || rep.Counts.Equivalent != 2 || rep.Gate.Exit != exit.Regression || len(rep.Cases) != 3 {
		t.Errorf("JSON report: %+v", rep)
	}
	if rep.Cases[0].Status != report.Regressed || rep.Cases[0].New != "A new answer." || rep.Cases[0].Original == "" {
		t.Errorf("regressed case: %+v", rep.Cases[0])
	}
	var suites struct {
		Suite struct {
			Tests    int `xml:"tests,attr"`
			Failures int `xml:"failures,attr"`
		} `xml:"testsuite"`
	}
	if err := xml.Unmarshal(read(junit), &suites); err != nil || suites.Suite.Tests != 3 || suites.Suite.Failures != 1 {
		t.Errorf("JUnit report: %v, %+v", err, suites)
	}
	if text := string(read(md)); !strings.Contains(text, "1 regressed of 3 judged") || !strings.Contains(text, "Does not say where the parcel is.") {
		t.Errorf("Markdown report:\n%s", text)
	}

	// The same files from the store, later.
	js2, junit2, md2 := filepath.Join(dir, "again.json"), filepath.Join(dir, "again.xml"), filepath.Join(dir, "again.md")
	if code, _, stderr := r.report("--report-json", js2, "--report-junit", junit2, "--report-md", md2); code != exit.Regression {
		t.Fatalf("report: exit %d\n%s", code, stderr)
	}
	for first, second := range map[string]string{js: js2, junit: junit2, md: md2} {
		if string(read(first)) != string(read(second)) {
			t.Errorf("%s and %s differ", filepath.Base(first), filepath.Base(second))
		}
	}
}

// A report file that cannot be written is an error, and it does not hide
// a regression.
func TestReportFileThatCannotBeWritten(t *testing.T) {
	r := newReplayRig(t)
	r.scriptJudge()
	missing := filepath.Join(t.TempDir(), "no-such-dir", "r.json")
	code, stdout, stderr := r.run("--model", "claude-opus-5-5", "--judge", "--ids", "1", "--report-json", missing)
	if code != exit.Runtime || !strings.Contains(stderr, "--report-json") || !strings.Contains(stdout, "Gate: passed") {
		t.Errorf("clean run: exit %d\n%s\n%s", code, stdout, stderr)
	}
	r.scriptJudge("Where is my parcel?")
	code, _, stderr = r.run("--model", "claude-opus-5-5", "--judge", "--ids", "1", "--report-json", missing)
	if code != exit.Regression || !strings.Contains(stderr, "--report-json") || !strings.Contains(stderr, "regressed") {
		t.Errorf("regressed run: exit %d\n%s", code, stderr)
	}
}

// What a report quotes from a reply goes through the redaction rules: a
// reply is stored as it arrived, and a report is made to be shared.
func TestReportsAreRedacted(t *testing.T) {
	r := newReplayRig(t)
	email := "dana.private" + "@" + "example.org"
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if isJudgeCall(req) {
			return verdictReply("regressed", "0.2", "Now tells the user to write to "+email+".")
		}
		return &fakellm.Response{Body: fakellm.AnthropicMessage("Write to " + email + " for help.")}
	})
	dir := t.TempDir()
	js, junit, md := filepath.Join(dir, "r.json"), filepath.Join(dir, "r.xml"), filepath.Join(dir, "r.md")
	_, stdout, _ := r.run("--model", "claude-opus-5-5", "--judge", "--ids", "1", "--verbose", "--report-json", js, "--report-junit", junit, "--report-md", md)
	if !strings.Contains(stdout, "Regressed:") || !strings.Contains(stdout, "new:      Write to ") {
		t.Fatalf("stdout:\n%s", stdout)
	}
	all := stdout
	for _, path := range []string{js, junit, md} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		all += string(data)
	}
	if strings.Contains(all, email) {
		t.Errorf("an email address from a reply is in a report:\n%s", all)
	}
}

// AC8.2.1: the schema of the JSON report is published by the binary
// itself, with no store and no run needed.
func TestReportPrintsItsSchema(t *testing.T) {
	code, stdout, stderr := run(t, noEnv, "report", "--schema")
	if code != exit.OK || stdout != string(report.Schema()) {
		t.Errorf("exit %d\n%s", code, stderr)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil || doc["title"] != "llmtap run report" {
		t.Errorf("schema: %v", err)
	}
}
