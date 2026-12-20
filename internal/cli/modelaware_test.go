package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
)

const oldReply = `{"type":"message","role":"assistant","content":[{"type":"text","text":"Done."}],"stop_reason":"end_turn","usage":{"input_tokens":30,"output_tokens":4}}`

// oldModelCases adds four cases captured on an older model: one plain
// (id 5), one with a fixed thinking budget (6), one with a forced tool
// choice (7) and one that ends in a prefill (8).
func oldModelCases(t *testing.T, r *replayRig) {
	t.Helper()
	tool := `"tools":[{"name":"get_order","description":"Look an order up.","input_schema":{"type":"object","properties":{"id":{"type":"string"}}}}]`
	addRaw(t, r.store,
		rawCase(t, "anthropic", `{"model":"claude-old","max_tokens":64,"messages":[{"role":"user","content":"Plain question"}]}`, oldReply),
		rawCase(t, "anthropic", `{"model":"claude-old","max_tokens":8000,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"Think about it"}]}`, oldReply),
		rawCase(t, "anthropic", `{"model":"claude-old","max_tokens":64,`+tool+`,"tool_choice":{"type":"tool","name":"get_order"},"messages":[{"role":"user","content":"Order 7?"}]}`, oldReply),
		rawCase(t, "anthropic", `{"model":"claude-old","max_tokens":64,"messages":[{"role":"user","content":"Answer in JSON"},{"role":"assistant","content":"{"}]}`, oldReply))
}

type reportDoc struct {
	Notes   []string `json:"notes"`
	Skipped []struct {
		ID     int64 `json:"id"`
		Issues []struct {
			Code   string `json:"code"`
			Reason string `json:"reason"`
		} `json:"issues"`
	} `json:"skipped"`
	Cases []struct {
		ID      int64    `json:"id"`
		Status  string   `json:"status"`
		Adapted []string `json:"adapted"`
	} `json:"cases"`
}

func readReport(t *testing.T, path string) reportDoc {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc reportDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func bodies(r *replayRig) []map[string]any {
	var out []map[string]any
	for _, req := range r.up.Requests() {
		var m map[string]any
		_ = json.Unmarshal(req.Body, &m)
		out = append(out, m)
	}
	return out
}

// TC-162: --temperature-zero is not applied to a model that rejects
// sampling parameters; that is said once and noted in the report (AC11.3.2).
func TestTemperatureIsNotPinnedWhereItIsRejected(t *testing.T) {
	r := newReplayRig(t)
	code, stdout, stderr := r.run("--model", "claude-opus-5-5", "--temperature-zero", "--filter", "provider=anthropic")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if len(r.up.Requests()) != 3 {
		t.Fatalf("%d requests, want 3", len(r.up.Requests()))
	}
	for _, b := range bodies(r) {
		if _, sent := b["temperature"]; sent || b["model"] != "claude-opus-5-5" {
			t.Errorf("request: %v", b)
		}
	}
	if n := strings.Count(stderr, "level=WARN"); n != 1 || !strings.Contains(stderr, "temperature") {
		t.Errorf("%d warnings, want one about temperature:\n%s", n, stderr)
	}
	if !strings.Contains(stdout, "not pinned") || !strings.Contains(stdout, "claude-opus-5-5") {
		t.Errorf("the report does not note it:\n%s", stdout)
	}
	if strings.Contains(stdout, "temperature   (unset) → 0") {
		t.Errorf("the report lists a change that was not made:\n%s", stdout)
	}

	// A model that takes it gets it.
	r = newReplayRig(t)
	if code, _, stderr := r.run("--model", "claude-haiku-4-5", "--temperature-zero", "--filter", "provider=anthropic"); code != exit.OK || strings.Contains(stderr, "level=WARN") {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, b := range bodies(r) {
		if b["temperature"] != float64(0) {
			t.Errorf("temperature %v, want 0", b["temperature"])
		}
	}
	// A temperature the user set themselves is theirs: the cases are
	// incompatible, and with nothing left to replay the run is refused.
	r = newReplayRig(t)
	code, _, stderr = r.run("--model", "claude-opus-5-5", "--param", "temperature=0", "--filter", "provider=anthropic")
	if code != exit.Usage || !strings.Contains(stderr, "--adapt") || !strings.Contains(stderr, "temperature") {
		t.Errorf("explicit temperature: exit %d\n%s", code, stderr)
	}
	r.nothingSent("explicit temperature")
}

// TC-163: cases the new model cannot take are listed by reason and
// skipped; nothing is sent for them and they do not fail the run (AC11.3.3).
func TestPreflightSkipsIncompatibleCases(t *testing.T) {
	r := newReplayRig(t)
	oldModelCases(t, r)
	out := filepath.Join(t.TempDir(), "report.json")
	args := []string{"--model", "claude-opus-5-5", "--filter", "model=claude-old", "--report-json", out}

	code, stdout, _ := r.run(append(args, "--dry-run")...)
	if code != exit.OK || !strings.Contains(stdout, "incompatible") || !strings.Contains(stdout, "--adapt") {
		t.Errorf("dry run: exit %d\n%s", code, stdout)
	}
	r.nothingSent("dry run")

	code, stdout, stderr := r.run(args...)
	if code != exit.OK {
		t.Fatalf("exit %d: skipped cases alone must not fail a run\n%s\n%s", code, stdout, stderr)
	}
	if got := bodies(r); len(got) != 1 || !strings.Contains(string(r.up.Requests()[0].Body), "Plain question") {
		t.Fatalf("%d requests, want only the plain case", len(got))
	}
	for _, want := range []string{"Skipped as incompatible with claude-opus-5-5", "fixed thinking budget", "forced tool choice", "prefill", "case 6", "case 7", "case 8", "1 cases: 1 replayed"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the report lacks %q:\n%s", want, stdout)
		}
	}
	doc := readReport(t, out)
	got := map[int64]string{}
	for _, s := range doc.Skipped {
		for _, i := range s.Issues {
			got[s.ID] += i.Code + " "
		}
	}
	want := map[int64]string{6: "thinking_budget ", 7: "forced_tool_choice ", 8: "prefill "}
	if !reflect.DeepEqual(got, want) || len(doc.Cases) != 1 {
		t.Errorf("skipped %v, want %v; %d cases in the report", got, want, len(doc.Cases))
	}

	// A resumed run stays as it was planned.
	runs, _ := r.runs()
	before := len(r.up.Requests())
	if code, stdout, _ := r.run("--resume", runs[len(runs)-1].ID); code != exit.OK || len(r.up.Requests()) != before || !strings.Contains(stdout, "Skipped as incompatible") {
		t.Errorf("resume: exit %d, %d new requests\n%s", code, len(r.up.Requests())-before, stdout)
	}
	// The captured model is not checked against itself.
	r2 := newReplayRig(t)
	oldModelCases(t, r2)
	if code, _, _ := r2.run("--baseline", "--filter", "model=claude-old"); code != exit.OK || len(r2.up.Requests()) != 4 {
		t.Errorf("baseline: exit %d, %d requests, want all 4", code, len(r2.up.Requests()))
	}
}

// TC-164: --adapt rewrites what can be rewritten and records it per case;
// a prefill is still skipped (AC11.3.4).
func TestAdaptRewritesAndRecords(t *testing.T) {
	r := newReplayRig(t)
	oldModelCases(t, r)
	out := filepath.Join(t.TempDir(), "report.json")
	code, stdout, stderr := r.run("--model", "claude-opus-5-5", "--filter", "model=claude-old", "--adapt", "--report-json", out)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	sent := map[string]map[string]any{}
	for _, b := range bodies(r) {
		raw, _ := json.Marshal(b["messages"])
		for _, name := range []string{"Plain question", "Think about it", "Order 7?", "Answer in JSON"} {
			if strings.Contains(string(raw), name) {
				sent[name] = b
			}
		}
	}
	if len(sent) != 3 || sent["Answer in JSON"] != nil {
		t.Fatalf("sent %d cases, want the three that can be adapted", len(sent))
	}
	if th, _ := sent["Think about it"]["thinking"].(map[string]any); th["type"] != "adaptive" || th["budget_tokens"] != nil {
		t.Errorf("thinking: %v", sent["Think about it"]["thinking"])
	}
	if tc, _ := sent["Order 7?"]["tool_choice"].(map[string]any); tc["type"] != "auto" {
		t.Errorf("tool_choice: %v", sent["Order 7?"]["tool_choice"])
	}
	doc := readReport(t, out)
	adapted := map[int64]int{}
	for _, c := range doc.Cases {
		adapted[c.ID] = len(c.Adapted)
	}
	if !reflect.DeepEqual(adapted, map[int64]int{5: 0, 6: 1, 7: 1}) {
		t.Errorf("adapted per case: %v", adapted)
	}
	if len(doc.Skipped) != 1 || doc.Skipped[0].ID != 8 {
		t.Errorf("skipped: %+v", doc.Skipped)
	}
	for _, want := range []string{"Adapted to claude-opus-5-5", "case 6", "adaptive", "case 7", "auto", "prefill"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the report lacks %q:\n%s", want, stdout)
		}
	}
	_, results := r.runs()
	for _, list := range results {
		for _, res := range list {
			if (res.CaseID == 6 || res.CaseID == 7) != (len(res.Adapted) == 1) {
				t.Errorf("case %d: stored adaptations %q", res.CaseID, res.Adapted)
			}
		}
	}
}

// TC-165: thinking blocks in a conversation's history are sent as stored,
// and the report says so (AC11.3.5).
func TestThinkingBlocksInHistoryAreSentAsStored(t *testing.T) {
	r := newReplayRig(t)
	history := `{"role":"assistant","content":[{"type":"thinking","thinking":"The order id is seven.","signature":"EqQBCgIYAhIM1gbcDa9GJwZA2b3h"},{"type":"redacted_thinking","data":"EmwKAhgBEgy3va3pzix"},{"type":"tool_use","id":"toolu_01","name":"get_order","input":{"id":"7"}}]}`
	addRaw(t, r.store, rawCase(t, "anthropic", `{"model":"claude-old","max_tokens":8000,"thinking":{"type":"adaptive"},
		"tools":[{"name":"get_order","input_schema":{"type":"object"}}],
		"messages":[{"role":"user","content":"Order 7?"},`+history+`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"shipped"}]}]}`, oldReply))
	code, stdout, stderr := r.run("--model", "claude-opus-5-5", "--filter", "model=claude-old")
	if code != exit.OK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	var want any
	_ = json.Unmarshal([]byte(history), &want)
	msgs, _ := bodies(r)[0]["messages"].([]any)
	if len(msgs) != 3 || !reflect.DeepEqual(msgs[1], want) {
		t.Errorf("the assistant turn was changed:\n%v", msgs)
	}
	if !strings.Contains(stdout, "thinking blocks") || !strings.Contains(stdout, "sent as stored") {
		t.Errorf("the report does not state the policy:\n%s", stdout)
	}
	// No such note for a run without them.
	r = newReplayRig(t)
	if _, stdout, _ := r.run("--model", "claude-opus-5-5", "--filter", "provider=anthropic"); strings.Contains(stdout, "thinking blocks") {
		t.Errorf("a note about thinking blocks where there are none:\n%s", stdout)
	}
}
