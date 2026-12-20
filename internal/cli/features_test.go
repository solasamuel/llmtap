package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/store"
)

const plainReply = `{"type":"message","role":"assistant","content":[{"type":"text","text":"Order 7 is out for delivery."}],"stop_reason":"end_turn","usage":{"input_tokens":40,"output_tokens":8}}`

// TC-158 at the command line: the case summary says the conversation
// holds a system message, and --prompt leaves that message alone.
func TestSystemMessageInConversationIsFlaggedAndKept(t *testing.T) {
	r := newReplayRig(t)
	inConversation := `{"role":"system","content":"The customer is now verified."}`
	addRaw(t, r.store, rawCase(t, "anthropic", `{"model":"claude-mid","max_tokens":64,"system":"You are a support agent.","messages":[
		{"role":"user","content":"Where is my parcel?"},{"role":"assistant","content":"Let me check."},`+inConversation+`,{"role":"user","content":"It is order 7."}]}`, plainReply))

	code, stdout, stderr := run(t, noEnv, "cases", "show", "5", "--store", r.store)
	if code != exit.OK || !strings.Contains(stdout, "system message in the conversation") {
		t.Errorf("cases show: exit %d, no flag in the summary\n%s\n%s", code, stdout, stderr)
	}
	code, stdout, _ = run(t, noEnv, "cases", "show", "1", "--store", r.store)
	if code != exit.OK || strings.Contains(stdout, "system message in the conversation") {
		t.Errorf("a plain case is flagged:\n%s", stdout)
	}

	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(prompt, []byte("You are a sales agent."), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := r.run("--prompt", prompt, "--filter", "model=claude-mid"); code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	body := string(r.up.Requests()[0].Body)
	if !strings.Contains(body, `"system":"You are a sales agent."`) || !strings.Contains(body, inConversation) {
		t.Errorf("the replayed request:\n%s", body)
	}
}

// TC-160: a case that points at a file or a container the provider no
// longer has fails as an external reference, not as a regression and not
// as an unexplained rejection (AC11.2.4).
func TestExternalReferenceFailureIsReportedAsSuch(t *testing.T) {
	r := newReplayRig(t)
	addRaw(t, r.store,
		rawCase(t, "anthropic", `{"model":"claude-ext","max_tokens":64,"messages":[{"role":"user","content":[
			{"type":"document","source":{"type":"file","file_id":"file_01Gone"}},{"type":"text","text":"Summarise it."}]}]}`, plainReply),
		rawCase(t, "anthropic", `{"model":"claude-ext","max_tokens":64,"messages":[{"role":"user","content":"No file here."}]}`, plainReply))
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		if isJudgeCall(req) {
			return verdictReply("equivalent", "0.9", "Same meaning.")
		}
		return &fakellm.Response{Status: 404, Body: []byte(`{"type":"error","error":{"type":"not_found_error","message":"File not found: file_01Gone"}}`)}
	})
	code, stdout, stderr := r.run("--baseline", "--filter", "model=claude-ext", "--judge")
	if code != exit.Runtime {
		t.Errorf("exit %d, want 3: nothing could be replayed\n%s\n%s", code, stdout, stderr)
	}
	_, results := r.runs()
	kinds := map[string]int{}
	for _, list := range results {
		for _, res := range list {
			if res.Status != store.ResultReplayError {
				t.Errorf("case %d: status %s", res.CaseID, res.Status)
			}
			kinds[res.ErrorKind]++
			if res.ErrorKind == "external_reference" && (!strings.Contains(res.Error, "a file or a container") || !strings.Contains(res.Error, "File not found")) {
				t.Errorf("the error does not explain itself: %s", res.Error)
			}
		}
	}
	if kinds["external_reference"] != 1 || kinds["rejected"] != 1 {
		t.Errorf("error kinds %v, want one external_reference and one rejected", kinds)
	}
	if !strings.Contains(stdout, "external_reference") || !strings.Contains(stdout, "0 regressed") {
		t.Errorf("the report:\n%s", stdout)
	}
	// Tolerated like any other replay error: it is not a regression.
	if code, _, _ := r.run("--baseline", "--filter", "model=claude-ext", "--judge", "--max-errors", "2"); code != exit.OK {
		t.Errorf("with --max-errors 2: exit %d, want 0", code)
	}
}
