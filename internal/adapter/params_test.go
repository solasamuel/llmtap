package adapter_test

import (
	"encoding/json"
	"testing"

	"github.com/solasamuel/llmtap/internal/adapter"
)

func TestMergeParams(t *testing.T) {
	top := map[string]json.RawMessage{"temperature": json.RawMessage(`0.7`), "top_k": json.RawMessage(`40`), "keep": json.RawMessage(`1.50`)}
	err := adapter.MergeParams(top, map[string]any{
		"temperature": 0,
		"top_k":       nil,
		"absent":      nil,
		"thinking":    map[string]any{"type": "adaptive"},
		"raw":         json.RawMessage(`{"n": 2.50}`),
		"text":        "<b>",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"temperature": `0`, "keep": `1.50`, "thinking": `{"type":"adaptive"}`, "raw": `{"n":2.50}`, "text": `"<b>"`}
	if len(top) != len(want) {
		t.Errorf("top = %v", top)
	}
	for k, v := range want {
		if string(top[k]) != v {
			t.Errorf("%s = %s, want %s", k, top[k], v)
		}
	}
	if err := adapter.MergeParams(top, map[string]any{"f": func() {}}); err == nil {
		t.Error("a value that cannot be encoded was accepted")
	}
}
