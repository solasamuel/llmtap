package wiretest

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

// recorder stands in for *testing.T so that failures can be asserted on.
type recorder struct {
	errors []string
	fatal  bool
}

func (*recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}
func (r *recorder) Fatalf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
	r.fatal = true
	panic(r)
}

func fatal(f func()) (stopped bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(*recorder); !ok {
				panic(r)
			}
			stopped = true
		}
	}()
	f()
	return false
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadReadsEveryFixtureInNameOrder(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "b_tools", "request.json"), `{"b":1}`)
	write(t, filepath.Join(root, "b_tools", "response.json"), `{"b":2}`)
	write(t, filepath.Join(root, "a_text", "request.json"), `{"a":1}`)
	write(t, filepath.Join(root, "a_text", "response.json"), `{"a":2}`)
	write(t, filepath.Join(root, "README.md"), "not a fixture")

	fx := Load(t, root)
	if len(fx) != 2 || fx[0].Name != "a_text" || fx[1].Name != "b_tools" {
		t.Fatalf("fixtures = %+v", fx)
	}
	if string(fx[0].Request) != `{"a":1}` || string(fx[1].Response) != `{"b":2}` {
		t.Errorf("contents = %s, %s", fx[0].Request, fx[1].Response)
	}
}

func TestLoadFailsOnAnIncompleteOrMissingFixtureSet(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "half", "request.json"), `{}`)
	for name, dir := range map[string]string{"no response": root, "no directory": filepath.Join(root, "missing"), "no fixtures": t.TempDir()} {
		r := &recorder{}
		if !fatal(func() { Load(r, dir) }) {
			t.Errorf("%s: Load did not stop the test", name)
		}
	}
}

func TestGoldenComparesAndUpdates(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "one", "request.json"), `{}`)
	write(t, filepath.Join(root, "one", "response.json"), `{}`)
	f := Load(t, root)[0]
	golden := filepath.Join(root, "one", "canonical.json")

	// Missing golden file: an error that says how to create it.
	r := &recorder{}
	f.golden(r, "canonical.json", []byte("{\n  \"v\": 1\n}\n"), false)
	if len(r.errors) != 1 || !strings.Contains(r.errors[0], "-update") {
		t.Fatalf("missing golden: %v", r.errors)
	}

	// -update writes it.
	r = &recorder{}
	f.golden(r, "canonical.json", []byte("{\n  \"v\": 1\n}\n"), true)
	if got, err := os.ReadFile(golden); err != nil || string(got) != "{\n  \"v\": 1\n}\n" || len(r.errors) != 0 {
		t.Fatalf("update: file %q, err %v, errors %v", got, err, r.errors)
	}

	// Equal content passes; different content fails and shows both sides.
	r = &recorder{}
	f.golden(r, "canonical.json", []byte("{\n  \"v\": 1\n}\n"), false)
	if len(r.errors) != 0 {
		t.Fatalf("equal content: %v", r.errors)
	}
	f.golden(r, "canonical.json", []byte("{\n  \"v\": 2\n}\n"), false)
	if len(r.errors) != 1 || !strings.Contains(r.errors[0], `"v": 2`) || !strings.Contains(r.errors[0], `"v": 1`) {
		t.Fatalf("different content: %v", r.errors)
	}
	// A failed comparison never rewrites the file.
	if got, _ := os.ReadFile(golden); string(got) != "{\n  \"v\": 1\n}\n" {
		t.Errorf("golden file changed without -update: %q", got)
	}
}

func TestIndentIsStableAndEndsWithNewline(t *testing.T) {
	got := Indent(t, map[string]any{"b": 1, "a": "<x>"})
	want := "{\n  \"a\": \"<x>\",\n  \"b\": 1\n}\n"
	if string(got) != want {
		t.Errorf("Indent = %q, want %q", got, want)
	}
}

func TestViewOfAndRoundTrips(t *testing.T) {
	c := model.Case{Model: "m", Stream: true, Usage: model.Usage{InputTokens: 3}, Request: []byte(`{"a": 1}`)}
	if v := ViewOf(c); v.Model != "m" || !v.Stream || v.Usage.InputTokens != 3 {
		t.Errorf("view = %+v", v)
	}
	r := &recorder{}
	RoundTrips(r, c)
	if len(r.errors) != 0 {
		t.Errorf("a plain case does not round-trip: %v", r.errors)
	}
	// Invalid raw JSON cannot be marshalled at all.
	r = &recorder{}
	if !fatal(func() { RoundTrips(r, model.Case{Request: []byte(`{oops`)}) }) {
		t.Error("RoundTrips accepted a case that does not marshal")
	}
}

func TestChangedKeys(t *testing.T) {
	before := []byte(`{"a": 1, "b": {"x": [1, 2]}, "c": 0.10, "gone": true}`)
	after := []byte(`{"b":{"x":[1,2]},"a":1,"c":0.1,"new":null}`)
	if got := ChangedKeys(t, before, after); !reflect.DeepEqual(got, []string{"c", "gone", "new"}) {
		t.Errorf("changed = %v", got)
	}
	if got := ChangedKeys(t, before, before); got != nil {
		t.Errorf("identical documents differ in %v", got)
	}
	r := &recorder{}
	if !fatal(func() { ChangedKeys(r, []byte(`[]`), before) }) {
		t.Error("ChangedKeys accepted a document that is not an object")
	}
}
