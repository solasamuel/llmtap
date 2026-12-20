// Package redact keeps secrets and personal data out of the golden store.
// It is the only package that can produce a Redacted case, and the store
// accepts nothing else, so a case that skipped redaction cannot be saved.
package redact

import (
	"fmt"
	"net/http"
	"strings"
)

// defaultAllow are the request headers stored with a case: the ones a
// replay needs to send again. Everything else is dropped.
var defaultAllow = []string{"Content-Type", "Anthropic-Version", "Anthropic-Beta"}

// deniedExact are headers that carry credentials.
var deniedExact = map[string]bool{
	"Authorization": true, "Proxy-Authorization": true,
	"X-Api-Key": true, "Api-Key": true,
	"Cookie": true, "Set-Cookie": true,
	// Not a secret, but it names the account's workspace, and a replay
	// runs in whatever workspace its own credential belongs to.
	"Anthropic-Workspace-Id": true,
}

// deniedParts mark a header name as carrying a credential wherever they
// appear in it. The list errs towards refusing: a header wrongly refused
// costs a line of config that cannot be written; one wrongly allowed puts
// a credential in a file meant to be committed.
var deniedParts = []string{"authorization", "api-key", "apikey", "token", "secret", "cookie", "credential", "password", "signature"}

// DeniedHeader reports whether a header may never be stored, whatever the
// allowlist says.
func DeniedHeader(name string) bool {
	name = http.CanonicalHeaderKey(strings.TrimSpace(name))
	if deniedExact[name] {
		return true
	}
	lower := strings.ToLower(name)
	for _, part := range deniedParts {
		if strings.Contains(lower, part) {
			return true
		}
	}
	return false
}

// ValidateAllowHeaders checks additions to the header allowlist: each must
// be a header name, and none may be a credential header.
func ValidateAllowHeaders(names []string) error {
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		if !isToken(trimmed) {
			return fmt.Errorf("%q is not a header name", name)
		}
		if DeniedHeader(trimmed) {
			return fmt.Errorf("%s carries credentials and can never be stored", name)
		}
	}
	return nil
}

// isToken reports whether s is an HTTP token (RFC 9110), which is what a
// header name must be.
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// Headers is the header allowlist. The zero value allows the defaults.
type Headers struct {
	allow map[string]bool // canonical names; nil means defaultAllow
}

// NewHeaders returns the default allowlist plus extra.
func NewHeaders(extra []string) (Headers, error) {
	if err := ValidateAllowHeaders(extra); err != nil {
		return Headers{}, err
	}
	allow := make(map[string]bool, len(defaultAllow)+len(extra))
	for _, name := range defaultAllow {
		allow[name] = true
	}
	for _, name := range extra {
		allow[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
	}
	return Headers{allow: allow}, nil
}

// Filter returns a copy of the allowed headers of in.
func (h Headers) Filter(in http.Header) http.Header {
	out := http.Header{}
	for name, values := range in {
		name = http.CanonicalHeaderKey(name)
		if len(values) == 0 || !h.allowed(name) || DeniedHeader(name) {
			continue
		}
		out[name] = append(out[name], values...)
	}
	return out
}

func (h Headers) allowed(name string) bool {
	if h.allow != nil {
		return h.allow[name]
	}
	for _, d := range defaultAllow {
		if d == name {
			return true
		}
	}
	return false
}
