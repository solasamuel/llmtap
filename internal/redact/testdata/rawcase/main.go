// This program must not compile: it tries to make a Redacted case without
// going through the engine. TestRawCaseCannotBecomeRedacted builds it and
// expects the build to fail.
package main

import (
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

func main() {
	raw := model.Case{Request: []byte(`{"secret":"sk-raw"}`)}
	_ = redact.Redacted{c: raw}
}
