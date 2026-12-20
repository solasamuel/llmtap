package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
)

// fakeAnt puts an `ant` on a PATH of its own that prints token for
// `ant auth print-credentials --access-token`, and returns that PATH.
func fakeAnt(t *testing.T, token string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake ant is a shell script")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1 $2 $3\" = \"auth print-credentials --access-token\" ]; then echo '" + token + "'; exit 0; fi\necho \"unexpected: $*\" >&2; exit 64\n"
	if token == "" {
		script = "#!/bin/sh\necho 'not signed in' >&2; exit 1\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "ant"), []byte(script), 0o755); err != nil { //nolint:gosec // an executable for the test
		t.Fatal(err)
	}
	return dir
}

// TC-154: replay finds its Claude credential the way the SDKs do: the API
// key, then the auth token as a bearer header, then a token from the ant
// CLI (AC11.1.2).
func TestClaudeCredentialResolutionOrder(t *testing.T) {
	apiKey := replayAnthropicKey
	authToken := "sk-" + "ant-oat01-" + strings.Repeat("AuthT0k", 6)
	antToken := "sk-" + "ant-oat01-" + strings.Repeat("AntCl1T", 6)
	antPath := fakeAnt(t, antToken)
	for name, tc := range map[string]struct {
		env                 map[string]string
		wantKey, wantBearer string
	}{
		"api key wins":          {map[string]string{"ANTHROPIC_API_KEY": apiKey, "ANTHROPIC_AUTH_TOKEN": authToken, "PATH": antPath}, apiKey, ""},
		"then the auth token":   {map[string]string{"ANTHROPIC_AUTH_TOKEN": authToken, "PATH": antPath}, "", authToken},
		"then the ant CLI":      {map[string]string{"PATH": antPath}, "", antToken},
		"an empty key is unset": {map[string]string{"ANTHROPIC_API_KEY": "", "ANTHROPIC_AUTH_TOKEN": authToken}, "", authToken},
	} {
		r := newReplayRig(t)
		r.env = tc.env
		r.scriptJudge()
		code, stdout, stderr := r.run("--model", "claude-sonnet-5-5", "--filter", "provider=anthropic", "--judge")
		if code != exit.OK {
			t.Errorf("%s: exit %d\n%s\n%s", name, code, stdout, stderr)
			continue
		}
		reqs := r.up.Requests()
		if len(reqs) < 4 {
			t.Errorf("%s: %d requests", name, len(reqs))
		}
		for _, req := range reqs { // the replays and the judge calls alike
			key, auth := req.Header.Get("X-Api-Key"), strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			if key != tc.wantKey || auth != tc.wantBearer {
				t.Errorf("%s: x-api-key %q, bearer %q; want %q, %q", name, key, auth, tc.wantKey, tc.wantBearer)
				break
			}
		}
		for _, secret := range []string{apiKey, authToken, antToken} {
			if strings.Contains(stdout+stderr, secret) {
				t.Errorf("%s: a credential was printed", name)
			}
		}
	}
}

// TC-155: with no credential at all, replay stops before sending anything
// and says how to sign in, the ant CLI first (AC11.1.3).
func TestNoClaudeCredentialExits2WithSignInGuidance(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"nothing set":       {},
		"ant not signed in": {"PATH": fakeAnt(t, "")},
	} {
		r := newReplayRig(t)
		r.env = env
		code, _, stderr := r.run("--model", "claude-sonnet-5-5", "--filter", "provider=anthropic")
		login, key := strings.Index(stderr, "ant auth login"), strings.Index(stderr, "ANTHROPIC_API_KEY")
		if code != exit.Usage || login < 0 || key < 0 || login > key {
			t.Errorf("%s: exit %d; want exit 2 naming `ant auth login` and then ANTHROPIC_API_KEY:\n%s", name, code, stderr)
		}
		r.nothingSent(name)
	}
	// The judge needs one too.
	r := newReplayRig(t)
	r.env = map[string]string{"OPENAI_API_KEY": replayOpenAIKey}
	code, _, stderr := r.run("--model", "gpt-next", "--filter", "provider=openai", "--judge")
	if code != exit.Usage || !strings.Contains(stderr, "ant auth login") || !strings.Contains(stderr, "judge") {
		t.Errorf("the judge without a credential: exit %d\n%s", code, stderr)
	}
	r.nothingSent("judge without a credential")
}

// TC-156: the version and beta headers stored with a case are sent when
// it is replayed, and the flags replace them (AC11.1.4).
func TestVersionAndBetaHeadersAreReplayed(t *testing.T) {
	r := newReplayRig(t)
	c := seed{"anthropic", "claude-hdr", sysCareful, "With headers", "Yes.", time.Now(), nil}.build(t)
	c.Headers = map[string][]string{"Anthropic-Version": {"2023-06-01"}, "Anthropic-Beta": {"beta-one-2026-01-01", "beta-two-2026-02-02"}}
	addRaw(t, r.store, c)
	args := []string{"--model", "claude-sonnet-5-5", "--filter", "model=claude-hdr"}
	if code, _, stderr := r.run(args...); code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	h := r.up.Requests()[0].Header
	if h.Get("Anthropic-Version") != "2023-06-01" || strings.Join(h.Values("Anthropic-Beta"), ",") != "beta-one-2026-01-01,beta-two-2026-02-02" {
		t.Errorf("stored headers were not sent: version %q, beta %v", h.Get("Anthropic-Version"), h.Values("Anthropic-Beta"))
	}
	if code, _, stderr := r.run(append(args, "--anthropic-version", "2026-10-21", "--anthropic-beta", "beta-three-2026-03-03")...); code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	h = r.up.Requests()[1].Header
	if h.Get("Anthropic-Version") != "2026-10-21" || strings.Join(h.Values("Anthropic-Beta"), ",") != "beta-three-2026-03-03" {
		t.Errorf("the flags did not replace the stored headers: version %q, beta %v", h.Get("Anthropic-Version"), h.Values("Anthropic-Beta"))
	}
	// One flag leaves the other header as stored.
	if code, _, stderr := r.run(append(args, "--anthropic-version", "2026-10-21")...); code != exit.OK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if h = r.up.Requests()[2].Header; len(h.Values("Anthropic-Beta")) != 2 {
		t.Errorf("beta %v, want the two stored values", h.Values("Anthropic-Beta"))
	}
	for _, bad := range [][]string{{"--anthropic-version", ""}, {"--anthropic-beta", "has space"}, {"--anthropic-version", "x\ny"}} {
		if code, _, _ := r.run(append(args, bad...)...); code != exit.Usage {
			t.Errorf("%v: exit %d, want 2", bad, code)
		}
	}
}
