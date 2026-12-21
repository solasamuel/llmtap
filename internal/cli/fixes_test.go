package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
)

// cases show prices a case the way stats does: nothing is stored at
// capture, so the cost is worked out from the tokens at today's prices.
func TestCasesShowPricesTheCase(t *testing.T) {
	r := newReplayRig(t)
	reply := `{"type":"message","role":"assistant","content":[{"type":"text","text":"Done."}],"stop_reason":"end_turn","usage":{"input_tokens":400000,"output_tokens":8000}}`
	addRaw(t, r.store,
		rawCase(t, `{"model":"claude-haiku-4-5","max_tokens":64,"messages":[{"role":"user","content":"Priced"}]}`, reply),
		rawCase(t, `{"model":"some-unlisted-model","max_tokens":64,"messages":[{"role":"user","content":"Not priced"}]}`, reply))

	code, stdout, stderr := run(t, noEnv, "cases", "show", "5", "--store", r.store)
	if code != exit.OK || !strings.Contains(stdout, "$0.44") || !strings.Contains(stdout, "at today's prices") || strings.Contains(stdout, "unknown") {
		t.Errorf("a model with a price: exit %d\n%s\n%s", code, stdout, stderr)
	}
	code, stdout, _ = run(t, noEnv, "cases", "show", "6", "--store", r.store)
	if code != exit.OK || !strings.Contains(stdout, "unknown (no price for this model)") {
		t.Errorf("a model without a price: exit %d\n%s", code, stdout)
	}
	code, stdout, stderr = run(t, noEnv, "cases", "--store", r.store, "--json")
	if code != exit.OK || !strings.Contains(stdout, `"cost_usd": 0.44`) {
		t.Errorf("the listing as JSON has no cost: exit %d\n%s\n%s", code, stdout, stderr)
	}
}

// A case recorded on a platform that sets its own prices says so.
func TestCasesShowDoesNotPriceBedrockAtClaudeRates(t *testing.T) {
	r, _ := platformSession(t)
	code, stdout, stderr := run(t, noEnv, "cases", "show", "1", "--store", storeOf(t, r))
	if code != exit.OK || !strings.Contains(stdout, "unknown (bedrock sets its own prices)") {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
}

// When nothing can be sent, the message reads as a sentence, and it
// suggests --adapt only when --adapt would change something.
func TestNothingCanBeSentMessage(t *testing.T) {
	r, _ := platformSession(t)
	state := filepath.Join(t.TempDir(), "state")
	code, _, stderr := run(t, noEnv, "replay", "--store", storeOf(t, r), "--state-dir", state, "--baseline", "--dry-run", "--ids", "1")
	if code != exit.Usage {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	stderr, _, _ = strings.Cut(stderr, "\n") // the usage text follows
	for _, bad := range []string{"none of the 1 selected case", "--adapt", "1: the request"} {
		if strings.Contains(stderr, bad) {
			t.Errorf("message has %q:\n%s", bad, stderr)
		}
	}
	for _, want := range []string{"the selected case cannot be sent: it was captured on bedrock", "--model-map"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("message lacks %q:\n%s", want, stderr)
		}
	}

	rig := newReplayRig(t)
	addRaw(t, rig.store,
		rawCase(t, `{"model":"claude-old","max_tokens":64,"temperature":0.2,"messages":[{"role":"user","content":"One"}]}`, oldReply),
		rawCase(t, `{"model":"claude-old","max_tokens":64,"temperature":0.3,"messages":[{"role":"user","content":"Two"}]}`, oldReply))
	code, _, stderr = run(t, noEnv, "replay", "--store", rig.store, "--state-dir", state, "--model", "claude-opus-5-5", "--dry-run", "--ids", "5,6")
	if code != exit.Usage {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	stderr, _, _ = strings.Cut(stderr, "\n")
	for _, want := range []string{"none of the 2 selected cases can be sent", "2 cases: the request sets temperature, which the model rejects", "--adapt"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("message lacks %q:\n%s", want, stderr)
		}
	}
}
