// This program must not compile: it hands a raw case to a function that
// takes a Redacted one, which is the signature every store sink has.
// TestRawCaseCannotBecomeRedacted builds it and expects the build to fail.
package main

import (
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

func save(redact.Redacted) error { return nil }

func main() {
	raw := model.Case{Request: []byte(`{"secret":"sk-raw"}`)}
	_ = save(raw)
}
