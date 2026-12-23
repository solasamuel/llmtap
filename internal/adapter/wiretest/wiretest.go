// Package wiretest is the harness for wire-format fixtures. A fixture is a
// directory under testdata/wire holding a provider request and response as
// they appear on the wire, and golden files derived from them. When a
// provider changes its format, one fixture diff shows it.
//
// Run the tests of a package that uses this harness with -update to
// rewrite its golden files, then review the diff.
package wiretest

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"sort"

	"github.com/solasamuel/llmtap/internal/model"
)

var update = flag.Bool("update", false, "rewrite the golden files of wire fixtures")

// TB is the part of testing.TB the harness uses.
type TB interface {
	Helper()
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// Fixture is one request/response pair from testdata.
type Fixture struct {
	Name     string
	Request  []byte
	Response []byte
	dir      string
}

// Load reads every fixture directory under root, in name order. Each must
// hold request.json and response.json.
func Load(t TB, root string) []Fixture {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("wire fixtures: %v", err)
	}
	var out []Fixture
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		f := Fixture{Name: e.Name(), dir: filepath.Join(root, e.Name())}
		if f.Request, err = os.ReadFile(filepath.Join(f.dir, "request.json")); err != nil {
			t.Fatalf("wire fixture %s: %v", f.Name, err)
		}
		if f.Response, err = os.ReadFile(filepath.Join(f.dir, "response.json")); err != nil {
			t.Fatalf("wire fixture %s: %v", f.Name, err)
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		t.Fatalf("wire fixtures: none under %s", root)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Golden compares got with the fixture's golden file of the given name, or
// rewrites the file when the test runs with -update.
func (f Fixture) Golden(t TB, name string, got []byte) {
	t.Helper()
	f.golden(t, name, got, *update)
}

func (f Fixture) golden(t TB, name string, got []byte, write bool) {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if write {
		if err := os.WriteFile(path, got, 0o644); err != nil { //nolint:gosec // test fixtures are not secrets
			t.Fatalf("wire fixture %s: %v", f.Name, err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("wire fixture %s: %v (run the test with -update to create it)", f.Name, err)
		return
	}
	if !bytes.Equal(got, want) {
		t.Errorf("wire fixture %s: %s differs from the golden file (run with -update if the change is intended)\n--- got\n%s\n--- want\n%s", f.Name, name, got, want)
	}
}

// Indent renders v as the stable, readable JSON that golden files hold:
// two-space indent, HTML characters left as they are, a trailing newline.
func Indent(t TB, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatalf("encode golden: %v", err)
	}
	return buf.Bytes()
}

// View is what a canonical golden file pins: the parts of a case that an
// adapter derives. The raw request and response are the fixture's own files.
type View struct {
	Model     string                     `json:"model"`
	Params    map[string]json.RawMessage `json:"params"`
	Stream    bool                       `json:"stream"`
	Canonical model.Conversation         `json:"canonical"`
	Output    model.Output               `json:"output"`
	Usage     model.Usage                `json:"usage"`
	Timings   *model.Timings             `json:"timings,omitempty"`
}

// ViewOf returns the golden view of a case.
func ViewOf(c model.Case) View {
	return View{c.Model, c.Params, c.Stream, c.Canonical, c.Output, c.Usage, c.Timings}
}

// RoundTrips checks that a case marshals, unmarshals and marshals again to
// the same bytes.
func RoundTrips(t TB, c model.Case) {
	t.Helper()
	first, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal case: %v", err)
	}
	var back model.Case
	if err := json.Unmarshal(first, &back); err != nil {
		t.Fatalf("unmarshal case: %v", err)
	}
	second, err := json.Marshal(back)
	if err != nil {
		t.Fatalf("marshal case again: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Errorf("case does not round-trip\n first: %s\nsecond: %s", first, second)
	}
}

// ChangedKeys lists, in order, the top-level keys whose values differ
// between two JSON objects, including keys only one of them has. Values
// are compared as JSON, so whitespace and key order do not count but the
// text of a number does.
func ChangedKeys(t TB, before, after []byte) []string {
	t.Helper()
	a, b := decode(t, before), decode(t, after)
	seen := map[string]bool{}
	var out []string
	for _, m := range []map[string]any{a, b} {
		for k := range m {
			if seen[k] {
				continue
			}
			seen[k] = true
			av, aok := a[k]
			bv, bok := b[k]
			if aok != bok || !reflect.DeepEqual(av, bv) {
				out = append(out, k)
			}
		}
	}
	sort.Strings(out)
	return out
}

func decode(t TB, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, raw)
	}
	return m
}
