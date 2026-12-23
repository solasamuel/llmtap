package report

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

func identity(file, build string) *model.ServedModel {
	size := int64(2813000000)
	return &model.ServedModel{ServedName: "qwen3.5-4b", FileBase: file, FileSize: &size, Build: build, ChatTemplateSHA256: strings.Repeat("c", 64)}
}

// AC14.3.3: the report prints the identity the cases were captured under
// and the identity the run replayed against, and says when they are the
// same. AC14.3.4: when the served model changed during the run, it names
// what it changed to.
func TestReportPrintsCapturedAndTargetIdentity(t *testing.T) {
	in := fixture()
	for i := range in.Cases {
		in.Cases[i].ServedModel = identity("q4.gguf", "b100-aaaa")
	}
	in.Run.TargetIdentity = identity("q8.gguf", "b200-bbbb")
	r := Build(in)
	if r.Served == nil || r.Served.Target == nil || len(r.Served.Captured) != 1 || r.Served.Captured[0].Cases != 10 || r.Served.Same {
		t.Fatalf("served %+v", r.Served)
	}
	text := render(r, TextOptions{})
	for _, want := range []string{"qwen3.5-4b", "q4.gguf", "b100-aaaa", "q8.gguf", "b200-bbbb"} {
		if !strings.Contains(text, want) {
			t.Errorf("the report does not print %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "the same") {
		t.Errorf("two identities reported as the same:\n%s", text)
	}
	doc, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(doc), `"served":{`) || !strings.Contains(string(doc), `"file_base":"q8.gguf"`) {
		t.Errorf("JSON report: %v\n%s", err, doc)
	}

	in.Run.TargetIdentity = identity("q4.gguf", "b100-aaaa")
	same := Build(in)
	if !same.Served.Same || !strings.Contains(render(same, TextOptions{}), "the same") {
		t.Errorf("one identity on both sides is not reported as the same:\n%s", render(same, TextOptions{}))
	}

	in.Run.ChangedIdentity = identity("other.gguf", "b300-cccc")
	changed := render(Build(in), TextOptions{})
	if !strings.Contains(changed, "other.gguf") || !strings.Contains(changed, "b300-cccc") || !strings.Contains(changed, "changed during the run") {
		t.Errorf("a change during the run is not reported:\n%s", changed)
	}

	// Without identities the report has nothing to say about them.
	plain := Build(fixture())
	if plain.Served != nil || strings.Contains(render(plain, TextOptions{}), "served") {
		t.Errorf("a run with no identity mentions one")
	}

	// A name from a server is text from outside: control characters never
	// reach the terminal.
	hostile := fixture()
	hostile.Run.TargetIdentity = &model.ServedModel{ServedName: "evil\x1b[2Jname", FileBase: "f.gguf", Build: "b1"}
	if strings.ContainsRune(render(Build(hostile), TextOptions{}), 0x1b) {
		t.Error("an escape sequence from a served name reached the report")
	}
}
