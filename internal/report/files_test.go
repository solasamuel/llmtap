package report

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// validate checks a JSON value against the part of JSON Schema that the
// report schema uses: type, properties, required, additionalProperties,
// items, enum, minimum and maximum. It is strict about anything else, so
// a schema that grows a keyword fails here until this learns it.
func validate(t *testing.T, path string, schema map[string]any, v any) {
	t.Helper()
	for key := range schema {
		switch key {
		case "type", "properties", "required", "additionalProperties", "items", "enum", "minimum", "maximum",
			"description", "title", "$schema", "$id":
		default:
			t.Fatalf("%s: the schema uses %q, which this test cannot check", path, key)
		}
	}
	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			found = found || e == v
		}
		if !found {
			t.Errorf("%s: %v is not one of %v", path, v, enum)
		}
	}
	types, _ := schema["type"].([]any)
	if s, ok := schema["type"].(string); ok {
		types = []any{s}
	}
	is := func(name string) bool {
		switch x := v.(type) {
		case nil:
			return name == "null"
		case bool:
			return name == "boolean"
		case string:
			return name == "string"
		case float64:
			return name == "number" || name == "integer" && x == float64(int64(x))
		case []any:
			return name == "array"
		case map[string]any:
			return name == "object"
		}
		return false
	}
	if len(types) > 0 {
		ok := false
		for _, name := range types {
			ok = ok || is(name.(string))
		}
		if !ok {
			t.Errorf("%s: %v (%T) is not of type %v", path, v, v, types)
			return
		}
	}
	switch x := v.(type) {
	case float64:
		if lo, ok := schema["minimum"].(float64); ok && x < lo {
			t.Errorf("%s: %v is below %v", path, x, lo)
		}
		if hi, ok := schema["maximum"].(float64); ok && x > hi {
			t.Errorf("%s: %v is above %v", path, x, hi)
		}
	case []any:
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range x {
				validate(t, fmt.Sprintf("%s[%d]", path, i), items, item)
			}
		}
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		if req, ok := schema["required"].([]any); ok {
			for _, name := range req {
				if _, has := x[name.(string)]; !has {
					t.Errorf("%s: %q is required", path, name)
				}
			}
		}
		for name, value := range x {
			sub, known := props[name].(map[string]any)
			switch extra := schema["additionalProperties"].(type) {
			case bool:
				if !known && !extra {
					t.Errorf("%s: %q is not in the schema", path, name)
				}
			case map[string]any:
				if !known {
					sub, known = extra, true
				}
			}
			if known {
				validate(t, path+"."+name, sub, value)
			}
		}
	}
}

// TC-122: the JSON report is valid against the published schema, for a
// run with every kind of outcome and for an unjudged one (AC8.2.1).
func TestJSONMatchesSchema(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal(Schema(), &schema); err != nil {
		t.Fatalf("the schema is not JSON: %v", err)
	}
	unjudged := fixture()
	unjudged.Run.JudgeModel, unjudged.Run.JudgePromptHash, unjudged.Verdicts = "", "", nil
	running := fixture()
	running.Results, running.Verdicts, running.Cases = nil, nil, nil
	running.Run = store.Run{ID: "r", StartedAt: fixture().Run.StartedAt, Status: "running", Override: model.Override{}}
	// TC-255: with timings the report has a throughput object, and the
	// schema describes it (AC14.5.2).
	for name, in := range map[string]Input{"full": fixture(), "unjudged": unjudged, "empty running run": running, "with throughput": timed(fixture())} {
		var b bytes.Buffer
		if err := JSON(&b, Build(in)); err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := json.Unmarshal(b.Bytes(), &doc); err != nil {
			t.Fatalf("%s: not JSON: %v", name, err)
		}
		validate(t, name, schema, doc)
		if v := doc.(map[string]any)["schema_version"]; v != float64(SchemaVersion) {
			t.Errorf("%s: schema_version = %v", name, v)
		}
		if strings.Contains(b.String(), `<`) {
			t.Errorf("%s: HTML escaping in the JSON report", name)
		}
	}
}

func TestSchemaRejectsABrokenReport(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal(Schema(), &schema); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := JSON(&b, Build(fixture())); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	// Every top-level field of the report is described and required.
	props := schema["properties"].(map[string]any)
	required := map[string]bool{}
	for _, name := range schema["required"].([]any) {
		required[name.(string)] = true
	}
	for name := range doc {
		if _, ok := props[name]; !ok {
			t.Errorf("%q is in the report and not in the schema", name)
		}
		if name != "noise_floor" && !required[name] {
			t.Errorf("%q is not required by the schema", name)
		}
	}
	statuses := props["cases"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)["status"].(map[string]any)["enum"].([]any)
	if len(statuses) != 7 {
		t.Errorf("the schema lists %d case statuses, want 7", len(statuses))
	}
}

type parsedJUnit struct {
	XMLName xml.Name `xml:"testsuites"`
	Suites  []struct {
		Name     string `xml:"name,attr"`
		Tests    int    `xml:"tests,attr"`
		Failures int    `xml:"failures,attr"`
		Errors   int    `xml:"errors,attr"`
		Skipped  int    `xml:"skipped,attr"`
		Cases    []struct {
			Name      string `xml:"name,attr"`
			Classname string `xml:"classname,attr"`
			Failure   *struct {
				Message string `xml:"message,attr"`
				Type    string `xml:"type,attr"`
				Body    string `xml:",chardata"`
			} `xml:"failure"`
			Error *struct {
				Message string `xml:"message,attr"`
				Type    string `xml:"type,attr"`
			} `xml:"error"`
			Skipped *struct {
				Message string `xml:"message,attr"`
			} `xml:"skipped"`
		} `xml:"testcase"`
	} `xml:"testsuite"`
}

// TC-123: one testcase per case; a regression is a failure, a case that
// could not be replayed or judged is an error (AC8.2.2).
func TestJUnitCounts(t *testing.T) {
	in := Input{Run: store.Run{ID: "r1", Status: store.RunComplete, JudgeModel: "anthropic:j", Override: model.Override{Model: new(string)}}}
	for id := int64(1); id <= 8; id++ {
		in.Run.CaseIDs = append(in.Run.CaseIDs, id)
		in.Cases = append(in.Cases, model.Case{ID: id, Model: "m"})
		if id == 8 {
			in.Results = append(in.Results, store.Result{CaseID: id, Status: store.ResultReplayError, ErrorKind: "timeout", Error: "no answer"})
			continue
		}
		in.Results = append(in.Results, store.Result{CaseID: id, Status: store.ResultOK})
		v := store.Verdict{CaseID: id, Status: store.VerdictOK, Outcome: store.OutcomeEquivalent, Score: 1, Reason: "same", Source: store.SourceJudge}
		if id > 5 {
			v.Outcome, v.Score, v.Reason = store.OutcomeRegressed, 0.2, `drops "the <refund> clause" & more`
		}
		in.Verdicts = append(in.Verdicts, v)
	}
	var b bytes.Buffer
	if err := JUnit(&b, Build(in)); err != nil {
		t.Fatal(err)
	}
	var doc parsedJUnit
	if err := xml.Unmarshal(b.Bytes(), &doc); err != nil {
		t.Fatalf("not XML: %v\n%s", err, b.String())
	}
	if len(doc.Suites) != 1 {
		t.Fatalf("%d suites", len(doc.Suites))
	}
	s := doc.Suites[0]
	if s.Tests != 8 || s.Failures != 2 || s.Errors != 1 || s.Skipped != 0 || len(s.Cases) != 8 {
		t.Errorf("tests %d, failures %d, errors %d, skipped %d, %d testcases", s.Tests, s.Failures, s.Errors, s.Skipped, len(s.Cases))
	}
	failures, errs := 0, 0
	for _, c := range s.Cases {
		if c.Failure != nil {
			failures++
			if c.Failure.Message != `drops "the <refund> clause" & more` || c.Failure.Type != "regressed" || !strings.Contains(c.Failure.Body, "score 0.20") {
				t.Errorf("failure: %+v", c.Failure)
			}
		}
		if c.Error != nil {
			errs++
			if c.Error.Type != "timeout" || c.Error.Message != "no answer" {
				t.Errorf("error: %+v", c.Error)
			}
		}
		if !strings.HasPrefix(c.Name, "case ") || c.Classname == "" {
			t.Errorf("testcase %q in class %q", c.Name, c.Classname)
		}
	}
	if failures != 2 || errs != 1 {
		t.Errorf("%d failure elements, %d error elements", failures, errs)
	}
	if !strings.HasPrefix(b.String(), xml.Header) {
		t.Error("no XML declaration")
	}
}

// What was never answered or never judged is skipped, not passed: a
// JUnit reader must not count it as a success.
func TestJUnitSkipsWhatIsUnknown(t *testing.T) {
	var b bytes.Buffer
	if err := JUnit(&b, Build(fixture())); err != nil {
		t.Fatal(err)
	}
	var doc parsedJUnit
	if err := xml.Unmarshal(b.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	s := doc.Suites[0]
	// The fixture: 3 regressed, 1 replay error and 1 judge error, 1 not judged and 1 not attempted.
	if s.Tests != 10 || s.Failures != 3 || s.Errors != 2 || s.Skipped != 2 {
		t.Errorf("tests %d, failures %d, errors %d, skipped %d", s.Tests, s.Failures, s.Errors, s.Skipped)
	}
}

// TC-124: the Markdown report (AC8.2.3).
func TestMarkdownGolden(t *testing.T) {
	var b bytes.Buffer
	Markdown(&b, Build(fixture()))
	golden(t, "report.md.golden", b.String())
}

func TestMarkdownEscapesTableCells(t *testing.T) {
	in := fixture()
	in.Verdicts[0].Reason = "uses a | pipe\nand a second line"
	var b bytes.Buffer
	Markdown(&b, Build(in))
	if !strings.Contains(b.String(), `uses a \| pipe and a second line`) {
		t.Errorf("table cell not escaped:\n%s", b.String())
	}
}

func TestMarkdownOfACleanRun(t *testing.T) {
	in := fixture()
	in.Run.Status = store.RunComplete
	in.Results, in.Verdicts = nil, nil
	for _, id := range in.Run.CaseIDs {
		in.Results = append(in.Results, store.Result{CaseID: id, Status: store.ResultOK, CostUSD: usd(0.01)})
		in.Verdicts = append(in.Verdicts, store.Verdict{CaseID: id, Status: store.VerdictOK, Outcome: store.OutcomeEquivalent, Score: 1, Reason: "same", Source: store.SourceJudge, JudgeCostUSD: usd(0.001)})
	}
	var b bytes.Buffer
	Markdown(&b, Build(in))
	out := b.String()
	if !strings.Contains(out, "passed") || strings.Contains(out, "### Regressed") || strings.Contains(out, "### Errors") {
		t.Errorf("clean run:\n%s", out)
	}
}
