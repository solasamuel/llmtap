package openai

import (
	"os"
	"reflect"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

func reassembled(t *testing.T, name string) []byte {
	t.Helper()
	stream, err := os.ReadFile("testdata/stream/" + name + ".sse")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Adapter{}.ReassembleStream(events(t, string(stream)))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TC-237: llama-server puts usage and timings on the chunk that carries
// finish_reason, or on a separate final chunk with empty choices. Both
// layouts give the same non-streaming response, with usage, timings and
// system_fingerprint in it (AC14.2.1).
func TestBothLlamaServerStreamLayoutsReassemble(t *testing.T) {
	onFinish, _ := decode(t, reassembled(t, "llama_server_finish_chunk")).(map[string]any)
	separate, _ := decode(t, reassembled(t, "llama_server_usage_chunk")).(map[string]any)
	if !reflect.DeepEqual(onFinish, separate) {
		t.Fatalf("the two layouts reassemble differently:\n%v\n%v", onFinish, separate)
	}
	for _, key := range []string{"usage", "timings", "system_fingerprint"} {
		if onFinish[key] == nil {
			t.Errorf("the reassembled response has no %s", key)
		}
	}
	for _, name := range []string{"llama_server_finish_chunk", "llama_server_usage_chunk"} {
		out, usage, err := Adapter{}.ParseResponse(reassembled(t, name))
		if err != nil {
			t.Fatal(err)
		}
		want := model.Timings{PromptN: 16, PredictedN: 6, CacheN: 0, PromptMs: 412.5, PredictedMs: 1200}
		if out.Timings == nil || *out.Timings != want {
			t.Errorf("%s: timings %+v, want %+v", name, out.Timings, want)
		}
		if usage.Unknown || usage.InputTokens != 16 || usage.OutputTokens != 6 {
			t.Errorf("%s: usage %+v", name, usage)
		}
	}
}

// TC-238, the adapter's half: reasoning_content, in a complete message or
// as streamed deltas, is a thinking block before the text (AC14.2.2).
func TestReasoningContentIsAThinkingBlock(t *testing.T) {
	whole, err := os.ReadFile("testdata/wire/llama_server_reasoning/response.json")
	if err != nil {
		t.Fatal(err)
	}
	for name, resp := range map[string][]byte{"complete": whole, "streamed": reassembled(t, "llama_server_reasoning")} {
		out, _, err := Adapter{}.ParseResponse(resp)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := []model.Block{
			{Type: model.BlockThinking, Text: "The user asks about the vault."},
			{Type: model.BlockText, Text: "It is closed."},
		}
		if !reflect.DeepEqual(out.Blocks, want) {
			t.Errorf("%s: blocks %+v, want %+v", name, out.Blocks, want)
		}
		if out.Text() != "It is closed." {
			t.Errorf("%s: the visible text is %q", name, out.Text())
		}
	}
}

// TC-239, the adapter's half: timings are read by Normalise and by
// ParseResponse, and a response without them has none, not zeros
// (AC14.2.3).
func TestTimingsAreParsedAndNullWhenAbsent(t *testing.T) {
	req := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	with := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"Hi."},"finish_reason":"stop"}],
	  "usage":{"prompt_tokens":40,"completion_tokens":12},
	  "timings":{"prompt_n":16,"prompt_ms":412.5,"predicted_n":12,"predicted_ms":2400,"cache_n":24,"predicted_per_second":5}}`)
	c, err := Adapter{}.Normalise(req, with)
	if err != nil {
		t.Fatal(err)
	}
	want := model.Timings{PromptN: 16, PredictedN: 12, CacheN: 24, PromptMs: 412.5, PredictedMs: 2400}
	if c.Timings == nil || *c.Timings != want {
		t.Errorf("Normalise: timings %+v, want %+v", c.Timings, want)
	}
	out, _, err := Adapter{}.ParseResponse(with)
	if err != nil || out.Timings == nil || *out.Timings != want {
		t.Errorf("ParseResponse: timings %+v, %v", out.Timings, err)
	}

	for name, resp := range map[string]string{
		"absent":        `{"choices":[{"index":0,"message":{"role":"assistant","content":"Hi."},"finish_reason":"stop"}]}`,
		"null":          `{"choices":[{"index":0,"message":{"role":"assistant","content":"Hi."},"finish_reason":"stop"}],"timings":null}`,
		"not an object": `{"choices":[{"index":0,"message":{"role":"assistant","content":"Hi."},"finish_reason":"stop"}],"timings":"fast"}`,
		"no counts":     `{"choices":[{"index":0,"message":{"role":"assistant","content":"Hi."},"finish_reason":"stop"}],"timings":{"note":"x"}}`,
	} {
		c, err := Adapter{}.Normalise(req, []byte(resp))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c.Timings != nil {
			t.Errorf("%s: timings %+v, want none", name, c.Timings)
		}
	}
}
