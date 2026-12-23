package model

import (
	"strings"
	"testing"
)

// AC14.3.4: an expectation is a served name, a file name, or the SHA-256
// of the model file. Two identities are the same only if every part is.
func TestServedModelMatchesAndCompares(t *testing.T) {
	size := int64(100)
	hash := strings.Repeat("ab", 32)
	a := ServedModel{ServedName: "qwen", FileBase: "q4.gguf", FileSize: &size, Build: "b1", ChatTemplateSHA256: "t", GGUFSHA256: hash}
	for _, want := range []string{"qwen", "q4.gguf", hash, strings.ToUpper(hash)} {
		if !a.Matches(want) {
			t.Errorf("%q should match %+v", want, a)
		}
	}
	for _, not := range []string{"", "q8.gguf", "Qwen", strings.Repeat("cd", 32)} {
		if a.Matches(not) {
			t.Errorf("%q should not match", not)
		}
	}
	// Without a file hash, a hash can never match: not even an empty one.
	if (ServedModel{ServedName: "qwen"}).Matches(hash) {
		t.Error("a hash matched an identity that has none")
	}

	same := a
	other := int64(100)
	same.FileSize = &other
	if !a.Equal(same) {
		t.Error("equal sizes behind different pointers must compare equal")
	}
	for name, edit := range map[string]func(*ServedModel){
		"name": func(s *ServedModel) { s.ServedName = "x" }, "file": func(s *ServedModel) { s.FileBase = "x" },
		"size": func(s *ServedModel) { s.FileSize = nil }, "build": func(s *ServedModel) { s.Build = "x" },
		"template": func(s *ServedModel) { s.ChatTemplateSHA256 = "x" }, "hash": func(s *ServedModel) { s.GGUFSHA256 = "" },
	} {
		b := a
		edit(&b)
		if a.Equal(b) {
			t.Errorf("identities that differ in %s compare equal", name)
		}
	}
	if s := a.String(); !strings.Contains(s, "qwen") || !strings.Contains(s, "q4.gguf") || !strings.Contains(s, "b1") {
		t.Errorf("one-line form %q", s)
	}
	if (Override{ExpectServed: "q8.gguf"}).IsZero() {
		t.Error("--expect-served is an override: it is not nothing")
	}
}
