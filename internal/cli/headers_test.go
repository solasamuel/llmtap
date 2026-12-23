package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
)

// headerSession records two Messages calls with two more headers on the
// allowlist: one sends them, with credentials beside them, and one does not.
func headerSession(t *testing.T, extra map[string]string) string {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "llmtap.yaml")
	if err := os.WriteFile(cfg, []byte("redact:\n  allow_headers: [x-jalingo-trace-id, x-llmtap-agent]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := startRecording(t, nil, "--config", cfg)
	body := func(q string) string {
		return `{"model":"claude-test","max_tokens":64,"messages":[{"role":"user","content":"` + q + `"}]}`
	}
	platformPost(t, r, "/v1/messages", body("With headers"), extra)
	r.settle(1)
	platformPost(t, r, "/v1/messages", body("Without headers"), nil)
	r.stop()
	return storeOf(t, r)
}

// TC-277: cases show prints the stored headers, sorted, and says when
// there are none beyond what every case has (AC5.6.1).
func TestCasesShowPrintsStoredHeaders(t *testing.T) {
	store := headerSession(t, map[string]string{"x-llmtap-agent": "planner", "X-JALINGO-TRACE-ID": "run7:trial2:turn1", "Anthropic-Version": "2023-06-01"})
	code, stdout, stderr := run(t, noEnv, "cases", "show", "1", "--store", store)
	if code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	want := []string{"Anthropic-Version: 2023-06-01", "Content-Type: application/json", "X-Jalingo-Trace-Id: run7:trial2:turn1", "X-Llmtap-Agent: planner"}
	at := 0
	for _, line := range want {
		i := strings.Index(stdout[at:], line)
		if i < 0 {
			t.Fatalf("no %q, or out of order:\n%s", line, stdout)
		}
		at += i
	}
	if head, _, _ := strings.Cut(stdout, "--- request ---"); !strings.Contains(head, "X-Llmtap-Agent") {
		t.Errorf("the headers are not in the metadata block:\n%s", stdout)
	}
}

func TestCasesShowSaysWhenThereAreNoHeaders(t *testing.T) {
	r := newReplayRig(t)
	c := rawCase(t, `{"model":"claude-bare","max_tokens":64,"messages":[{"role":"user","content":"No headers"}]}`, plainReply)
	c.Headers = nil
	addRaw(t, r.store, c)
	code, stdout, stderr := run(t, noEnv, "cases", "show", "5", "--store", r.store)
	if code != exit.OK || !strings.Contains(stdout, "headers       none") {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
}

// TC-278: a credential header sent with the request is in neither view,
// and a secret in an allowlisted header's value is not either (AC5.6.2).
func TestCasesShowNeverPrintsACredentialHeader(t *testing.T) {
	canary := "sk-" + "ant-api03-" + strings.Repeat("Hdr9", 12)
	store := headerSession(t, map[string]string{
		"Authorization": "Bearer " + canary, "x-api-key": canary, "Cookie": "session=" + canary,
		"x-llmtap-agent": "planner", "x-jalingo-trace-id": canary,
	})
	for _, args := range [][]string{{"cases", "show", "1", "--store", store}, {"cases", "show", "1", "--store", store, "--json"}} {
		code, stdout, stderr := run(t, noEnv, args...)
		if code != exit.OK {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
		lower := strings.ToLower(stdout)
		for _, bad := range []string{canary, "authorization", "x-api-key", "cookie"} {
			if strings.Contains(lower, strings.ToLower(bad)) {
				t.Errorf("%v shows %q:\n%s", args, bad, stdout)
			}
		}
		if !strings.Contains(lower, "x-llmtap-agent") || !strings.Contains(stdout, "planner") || !strings.Contains(lower, "x-jalingo-trace-id") {
			t.Errorf("%v lacks the allowlisted headers:\n%s", args, stdout)
		}
	}
}
