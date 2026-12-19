// This program must not compile: it hands a raw case to the golden store,
// which takes only redact.Redacted. TestRawCaseCannotBeSaved builds it and
// expects the build to fail.
package main

import (
	"context"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

func main() {
	g, _ := store.OpenGolden(context.Background(), "cases.db", store.ReadWrite)
	raw := model.Case{Request: []byte(`{"secret":"sk-raw"}`)}
	_, _ = g.SaveCase(context.Background(), raw, store.SaveOptions{})
	_, _ = g.SaveCases(context.Background(), []model.Case{raw}, store.SaveOptions{})
}
