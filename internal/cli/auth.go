package cli

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
)

// antTimeout bounds the call to the ant CLI. It reads a file and, at
// worst, refreshes a token over the network.
const antTimeout = 15 * time.Second

// signIn is how to get a Claude API credential, the sign-in first: it
// needs no key to be created, copied or stored.
const signIn = "Sign in with `ant auth login`, or set ANTHROPIC_API_KEY"

// credential is what llmtap authenticates to a provider with.
type credential struct {
	secret string
	bearer bool // an OAuth access token, sent as "Authorization: Bearer"
}

// claudeCredential finds the Claude API credential the way the SDKs do,
// first match winning: ANTHROPIC_API_KEY, then ANTHROPIC_AUTH_TOKEN, then
// the profile the ant CLI is signed in to. A variable set to nothing is
// not set. The second result is false when there is none.
func (a *app) claudeCredential(ctx context.Context) (credential, bool) {
	if a.claude != nil {
		return *a.claude, a.claude.secret != ""
	}
	var c credential
	switch {
	case a.cfg.Keys.Anthropic != "":
		c = credential{secret: a.cfg.Keys.Anthropic}
	case a.cfg.Keys.AnthropicAuthToken != "":
		c = credential{secret: a.cfg.Keys.AnthropicAuthToken, bearer: true}
	case a.cfg.EgressPolicy().LocalOnly:
		// The ant CLI may go to the network for a token: not asked.
	default:
		c = credential{secret: a.antToken(ctx), bearer: true}
	}
	a.claude = &c
	return c, c.secret != ""
}

// antToken asks the ant CLI, if there is one on PATH, for a short-lived
// access token. Any failure means there is no token: the caller says how
// to sign in, which is the fix for every one of them.
func (a *app) antToken(ctx context.Context) string {
	path, _ := a.env("PATH")
	bin := findExecutable("ant", path)
	if bin == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, antTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "auth", "print-credentials", "--access-token").Output() //nolint:gosec // the user's own ant, found on their PATH
	if err != nil {
		a.log.Debug("the ant CLI gave no credential", "error", err.Error())
		return ""
	}
	token := strings.TrimSpace(string(out))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return ""
	}
	return token
}

// findExecutable looks name up in a PATH value. exec.LookPath reads the
// process environment; this reads the one llmtap was given.
func findExecutable(name, path string) string {
	names := []string{name}
	if runtime.GOOS == "windows" {
		names = []string{name + ".exe", name + ".cmd", name + ".bat"}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		for _, n := range names {
			full := filepath.Join(dir, n)
			info, err := os.Stat(full)
			if err != nil || info.IsDir() {
				continue
			}
			if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
				continue
			}
			return full
		}
	}
	return ""
}

// versionHeaders reads --anthropic-version and --anthropic-beta into the
// headers that replace the ones stored with each case.
func versionHeaders(version string, versionSet bool, betas []string, betasSet bool) (http.Header, error) {
	h := http.Header{}
	if versionSet {
		if !headerValue(version) {
			return nil, exit.Usagef("--anthropic-version: %q is not an API version", version)
		}
		h.Set("Anthropic-Version", version)
	}
	if betasSet {
		for _, b := range betas {
			if !headerValue(b) {
				return nil, exit.Usagef("--anthropic-beta: %q is not a beta name", b)
			}
		}
		h["Anthropic-Beta"] = append([]string(nil), betas...)
	}
	return h, nil
}

// headerValue accepts what a version or a beta name is made of.
func headerValue(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}
