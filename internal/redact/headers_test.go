package redact

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func header(pairs ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(pairs); i += 2 {
		h.Add(pairs[i], pairs[i+1])
	}
	return h
}

// TC-051: only allowlisted headers survive (AC4.1.1).
func TestOnlyAllowlistedHeadersSurvive(t *testing.T) {
	f, err := NewHeaders(nil)
	if err != nil {
		t.Fatal(err)
	}
	got := f.Filter(header(
		"Authorization", "Bearer secret-token",
		"x-api-key", "sk-ant-secret",
		"Cookie", "session=abc",
		"anthropic-version", "2023-06-01",
		"X-Custom-Trace", "t-1",
		"User-Agent", "my-app/1.0",
	))
	if want := header("Anthropic-Version", "2023-06-01"); !reflect.DeepEqual(got, want) {
		t.Errorf("filtered = %v, want %v", got, want)
	}
}

func TestDefaultAllowlist(t *testing.T) {
	f, _ := NewHeaders(nil)
	in := http.Header{
		"Content-Type":      {"application/json"},
		"Anthropic-Version": {"2023-06-01"},
		"Anthropic-Beta":    {"a-2026-01-01", "b-2026-02-02"},
	}
	got := f.Filter(in)
	if !reflect.DeepEqual(got, in) {
		t.Errorf("filtered = %v, want all three kept with every value", got)
	}
	// The result is a copy: changing it does not reach the live request.
	got["Anthropic-Beta"][0] = "changed"
	if in["Anthropic-Beta"][0] != "a-2026-01-01" {
		t.Error("Filter returned the caller's slices")
	}
	if out := f.Filter(nil); out == nil || len(out) != 0 {
		t.Errorf("Filter(nil) = %v, want an empty header set", out)
	}
	// A zero filter is the default allowlist, not allow-nothing or allow-all.
	if got := (Headers{}).Filter(header("anthropic-version", "v", "x-api-key", "k")); !reflect.DeepEqual(got, header("Anthropic-Version", "v")) {
		t.Errorf("zero filter = %v", got)
	}
}

func TestAllowlistIsExtensible(t *testing.T) {
	f, err := NewHeaders([]string{"x-custom-trace", " OpenAI-Beta "})
	if err != nil {
		t.Fatal(err)
	}
	got := f.Filter(header("X-Custom-Trace", "t-1", "openai-beta", "assistants=v2", "x-other", "no", "content-type", "application/json"))
	want := header("X-Custom-Trace", "t-1", "Openai-Beta", "assistants=v2", "Content-Type", "application/json")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("filtered = %v, want %v", got, want)
	}
}

// TC-052: credential headers cannot be allowlisted (AC4.1.2).
func TestCredentialHeadersCannotBeAllowlisted(t *testing.T) {
	for _, name := range []string{
		"Authorization", "authorization", "Proxy-Authorization", "x-api-key", "X-Api-Key", "api-key",
		"Cookie", "Set-Cookie", "x-goog-api-key", "X-Auth-Token", "x-amz-security-token",
		"Anthropic-Auth-Token", "X-Client-Secret", "x-upstream-password", "X-Signature", "X-Aws-Credential",
	} {
		if !DeniedHeader(name) {
			t.Errorf("DeniedHeader(%q) = false", name)
		}
		_, err := NewHeaders([]string{"x-trace", name})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("NewHeaders accepted %q: err = %v", name, err)
		}
		if err := ValidateAllowHeaders([]string{name}); err == nil {
			t.Errorf("ValidateAllowHeaders accepted %q", name)
		}
	}
	for _, name := range []string{"Content-Type", "anthropic-version", "anthropic-beta", "x-trace-id", "User-Agent", "openai-project", "x-request-id"} {
		if DeniedHeader(name) {
			t.Errorf("DeniedHeader(%q) = true", name)
		}
	}
}

func TestAllowlistRejectsNamesThatAreNotHeaderNames(t *testing.T) {
	for _, name := range []string{"", "  ", "x trace", "x-trace:", "x/trace", "naïve"} {
		if err := ValidateAllowHeaders([]string{name}); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}

// Belt and braces: a denied header is dropped by Filter even if a filter
// that allows it could somehow be built.
func TestFilterDropsDeniedHeadersWhateverTheAllowlistSays(t *testing.T) {
	f := Headers{allow: map[string]bool{"X-Api-Key": true, "X-Trace": true}}
	got := f.Filter(header("x-api-key", "sk-secret", "x-trace", "t"))
	if want := header("X-Trace", "t"); !reflect.DeepEqual(got, want) {
		t.Errorf("filtered = %v, want %v", got, want)
	}
}

// AC11.1.1: the workspace a request was made in is never stored, even if
// the allowlist names its header.
func TestWorkspaceHeaderIsNeverStored(t *testing.T) {
	if !DeniedHeader("anthropic-workspace-id") {
		t.Error("anthropic-workspace-id may be stored")
	}
	if ValidateAllowHeaders([]string{"Anthropic-Workspace-Id"}) == nil {
		t.Error("the allowlist accepted anthropic-workspace-id")
	}
}
