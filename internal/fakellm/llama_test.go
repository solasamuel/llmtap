package fakellm

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func llamaPost(t *testing.T, url, body string) (map[string]any, time.Duration) {
	t.Helper()
	start := time.Now()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	took := time.Since(start)
	var doc map[string]any
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%v\n%s", err, raw)
		}
	} else {
		doc = map[string]any{"stream": string(raw)}
	}
	return doc, took
}

func getJSON(t *testing.T, url string) map[string]any {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var doc map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// TC-241: in llama-server mode the fake has one slot, takes as long as the
// configured prefill and decode rates say, and answers /props and
// /v1/models with the configured identity (AC14.2.4).
func TestLlamaServerMode(t *testing.T) {
	s := New(t)
	id := Llama{
		Model: "qwen3.5-4b", ModelPath: "/home/someone/models/qwen3.5-4b-q4_k_m.gguf", Build: "b13556-07fd344e1",
		ChatTemplate: "{{ messages }}", Size: 2800000000, NParams: 4000000000, Context: 4096,
		PrefillRate: 20, DecodeRate: 5, Reply: "closed now",
	}
	s.ServeLlama(id)

	// Four prompt words at 20 a second, two reply words at 5 a second.
	const body = `{"model":"anything","messages":[{"role":"user","content":"is the vault open"}]}`
	want := 4.0/20 + 2.0/5
	var wg sync.WaitGroup
	took := make([]time.Duration, 2)
	docs := make([]map[string]any, 2)
	start := time.Now()
	for i := range 2 {
		wg.Go(func() { docs[i], took[i] = llamaPost(t, s.URL+"/v1/chat/completions", body) })
	}
	wg.Wait()
	total := time.Since(start).Seconds()
	if s.MaxSlotsInUse() != 1 {
		t.Errorf("%d requests were generated at once, want one slot", s.MaxSlotsInUse())
	}
	first, second := min(took[0], took[1]).Seconds(), max(took[0], took[1]).Seconds()
	// A busy machine makes a request slower, never faster: the delay the
	// rates ask for is a floor, and the ceiling is only a sanity check.
	within := func(got, want float64) bool { return got >= 0.95*want && got <= want+2 }
	if !within(first, want) {
		t.Errorf("the first request took %.3fs, want about %.3fs", first, want)
	}
	if !within(second, 2*want) || !within(total, 2*want) {
		t.Errorf("the second request took %.3fs (both %.3fs), want about %.3fs: it waits for the slot", second, total, 2*want)
	}
	doc := docs[0]
	timings, _ := doc["timings"].(map[string]any)
	if doc["model"] != "qwen3.5-4b" || doc["system_fingerprint"] != id.Build || timings["prompt_n"] != 4.0 || timings["predicted_n"] != 2.0 ||
		timings["prompt_ms"] != 200.0 || timings["predicted_ms"] != 400.0 {
		t.Errorf("reply: %v", doc)
	}
	if usage, _ := doc["usage"].(map[string]any); usage["prompt_tokens"] != 4.0 || usage["completion_tokens"] != 2.0 {
		t.Errorf("usage: %v", doc["usage"])
	}

	props := getJSON(t, s.URL+"/props")
	if props["model_path"] != id.ModelPath || props["build_info"] != id.Build || props["chat_template"] != id.ChatTemplate || props["total_slots"] != 1.0 {
		t.Errorf("/props: %v", props)
	}
	if gen, _ := props["default_generation_settings"].(map[string]any); gen["n_ctx"] != 4096.0 {
		t.Errorf("/props context: %v", props["default_generation_settings"])
	}
	models := getJSON(t, s.URL+"/v1/models")
	entry := models["data"].([]any)[0].(map[string]any)
	meta, _ := entry["meta"].(map[string]any)
	if entry["id"] != "qwen3.5-4b" || meta["size"] != 2800000000.0 || meta["n_params"] != 4000000000.0 {
		t.Errorf("/v1/models: %v", models)
	}

	// While the model loads, meta is null.
	id.Loading = true
	s.ServeLlama(id)
	if entry := getJSON(t, s.URL+"/v1/models")["data"].([]any)[0].(map[string]any); entry["meta"] != nil {
		t.Errorf("/v1/models while loading: %v", entry)
	}
}

// The stream has timings on the finish chunk, and usage only when the
// request asks for it: on a separate final chunk, or, as older builds
// did, on the finish chunk.
func TestLlamaServerStreamLayouts(t *testing.T) {
	s := New(t)
	s.ServeLlama(Llama{Reply: "closed now", Reasoning: "they ask"})
	plain, _ := llamaPost(t, s.URL+"/v1/chat/completions", `{"stream":true,"messages":[{"role":"user","content":"open?"}]}`)
	stream := plain["stream"].(string)
	if !strings.Contains(stream, `"timings"`) || strings.Contains(stream, `"usage"`) || !strings.Contains(stream, `"reasoning_content":"they ask"`) || !strings.HasSuffix(stream, "data: [DONE]\n\n") {
		t.Errorf("stream without include_usage:\n%s", stream)
	}
	asked, _ := llamaPost(t, s.URL+"/v1/chat/completions", `{"stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"open?"}]}`)
	stream = asked["stream"].(string)
	if !strings.Contains(stream, `"choices":[],`) || !strings.Contains(stream, `"usage"`) {
		t.Errorf("stream with include_usage has no separate usage chunk:\n%s", stream)
	}
	s.ServeLlama(Llama{Reply: "closed now", UsageOnFinishChunk: true})
	old, _ := llamaPost(t, s.URL+"/v1/chat/completions", `{"stream":true,"messages":[{"role":"user","content":"open?"}]}`)
	stream = old["stream"].(string)
	if strings.Contains(stream, `"choices":[]`) || !strings.Contains(stream, `"usage"`) || !strings.Contains(stream, `"timings"`) {
		t.Errorf("older layout:\n%s", stream)
	}
}
