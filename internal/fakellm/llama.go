package fakellm

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// Llama describes the llama-server a Server stands in for: what it says
// it is serving, and how fast it pretends to be.
type Llama struct {
	Model        string // the served name: /v1/models id and the model of every reply
	ModelPath    string // /props model_path
	Build        string // /props build_info and system_fingerprint
	ChatTemplate string // /props chat_template
	Size         int64  // /v1/models meta.size
	NParams      int64  // /v1/models meta.n_params
	Loading      bool   // /v1/models meta is null, as while a model loads
	Slots        int    // /props total_slots; requests beyond it wait. Default 1
	Context      int    // /props default_generation_settings.n_ctx. Default 4096

	// PrefillRate and DecodeRate are tokens a second for reading the
	// prompt and for generating. A token is a whitespace-separated word.
	// Zero means no delay.
	PrefillRate, DecodeRate float64

	Reply     string // the answer's content. Default "Hello from fakellm."
	Reasoning string // reasoning_content, when not empty

	// UsageOnFinishChunk streams usage on the chunk that carries
	// finish_reason, as older builds did, whatever the request asks. By
	// default usage is streamed only when the request sets
	// stream_options.include_usage, on a separate final chunk with empty
	// choices. Timings are on the finish chunk, or on that final chunk.
	UsageOnFinishChunk bool

	// PropsDelay is how long /props takes to answer.
	PropsDelay time.Duration
}

type llamaState struct {
	cfg        Llama
	slots      chan struct{}
	inUse, max int
}

// ServeLlama makes the server answer as llama-server: POST
// /v1/chat/completions with timings, at the configured rates and through
// the configured number of slots, and GET /props and /v1/models with the
// configured identity. Calling it again changes what is served, as
// restarting llama-server with another model would. A Respond function
// still runs first.
func (s *Server) ServeLlama(l Llama) {
	if l.Slots < 1 {
		l.Slots = 1
	}
	if l.Context < 1 {
		l.Context = 4096
	}
	if l.Model == "" {
		l.Model = "fake-gguf"
	}
	if l.Reply == "" {
		l.Reply = "Hello from fakellm."
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.llama != nil && cap(s.llama.slots) == l.Slots {
		s.llama.cfg = l
		return
	}
	s.llama = &llamaState{cfg: l, slots: make(chan struct{}, l.Slots)}
}

// MaxSlotsInUse is the highest number of generations that ran at the
// same time in llama-server mode.
func (s *Server) MaxSlotsInUse() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.llama == nil {
		return 0
	}
	return s.llama.max
}

// llamaReply answers a request in llama-server mode, or returns nil when
// the mode is off or the request is not one it serves. A generation holds
// a slot until release is called.
func (s *Server) llamaReply(r *http.Request, rec Request) (reply *Response, release func()) {
	s.mu.Lock()
	st := s.llama
	s.mu.Unlock()
	if st == nil {
		return nil, nil
	}
	s.mu.Lock()
	l := st.cfg
	s.mu.Unlock()
	none := func() {}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/props":
		return &Response{Body: []byte(mustJSON(map[string]any{
			"model_path": l.ModelPath, "chat_template": l.ChatTemplate, "build_info": l.Build, "total_slots": l.Slots,
			"default_generation_settings": map[string]any{"n_ctx": l.Context},
		})), Delay: l.PropsDelay}, none
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		var meta any
		if !l.Loading {
			meta = map[string]any{"n_params": l.NParams, "size": l.Size, "n_ctx_train": l.Context}
		}
		return &Response{Body: []byte(mustJSON(map[string]any{"object": "list",
			"data": []any{map[string]any{"id": l.Model, "object": "model", "owned_by": "llamacpp", "meta": meta}}}))}, none
	case r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions":
		return nil, nil
	}

	// One generation per slot: the rest wait, as they do on the server.
	select {
	case st.slots <- struct{}{}:
	case <-r.Context().Done():
		return &Response{Status: 499, Body: []byte(`{}`)}, none
	}
	s.mu.Lock()
	st.inUse++
	st.max = max(st.max, st.inUse)
	l = st.cfg // what is loaded when the slot comes free is what answers
	s.mu.Unlock()
	release = func() {
		s.mu.Lock()
		st.inUse--
		s.mu.Unlock()
		<-st.slots
	}

	var req struct {
		Stream        bool `json:"stream"`
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(rec.Body, &req)
	promptN := 0
	for _, m := range req.Messages {
		if text, ok := m.Content.(string); ok {
			promptN += len(strings.Fields(text))
		}
	}
	promptN = max(promptN, 1)
	predictedN := len(strings.Fields(l.Reply)) + len(strings.Fields(l.Reasoning))
	ms := func(n int, rate float64) float64 {
		if rate <= 0 {
			return 0
		}
		return float64(n) / rate * 1000
	}
	promptMs, predictedMs := ms(promptN, l.PrefillRate), ms(predictedN, l.DecodeRate)
	timings := map[string]any{"cache_n": 0, "prompt_n": promptN, "prompt_ms": promptMs, "predicted_n": predictedN, "predicted_ms": predictedMs}
	if l.PrefillRate > 0 {
		timings["prompt_per_second"] = l.PrefillRate
	}
	if l.DecodeRate > 0 {
		timings["predicted_per_second"] = l.DecodeRate
	}
	usage := map[string]any{"prompt_tokens": promptN, "completion_tokens": predictedN, "total_tokens": promptN + predictedN}
	delay := time.Duration((promptMs + predictedMs) * float64(time.Millisecond))
	base := func(object string) map[string]any {
		return map[string]any{"id": "chatcmpl-llama-fake", "object": object, "created": 1798000000, "model": l.Model, "system_fingerprint": l.Build}
	}

	if !req.Stream {
		msg := map[string]any{"role": "assistant", "content": l.Reply}
		if l.Reasoning != "" {
			msg["reasoning_content"] = l.Reasoning
		}
		doc := base("chat.completion")
		doc["choices"] = []any{map[string]any{"index": 0, "message": msg, "finish_reason": "stop"}}
		doc["usage"], doc["timings"] = usage, timings
		return &Response{Body: []byte(mustJSON(doc)), Delay: delay}, release
	}

	chunk := func(choices []any, extra map[string]any) Chunk {
		doc := base("chat.completion.chunk")
		doc["choices"] = choices
		for k, v := range extra {
			doc[k] = v
		}
		return Chunk{Data: "data: " + mustJSON(doc) + "\n\n"}
	}
	delta := func(d map[string]any, finish any) []any {
		return []any{map[string]any{"index": 0, "delta": d, "finish_reason": finish}}
	}
	chunks := []Chunk{chunk(delta(map[string]any{"role": "assistant", "content": nil}, nil), nil)}
	if l.Reasoning != "" {
		chunks = append(chunks, chunk(delta(map[string]any{"reasoning_content": l.Reasoning}, nil), nil))
	}
	half := len(l.Reply) / 2
	chunks = append(chunks,
		chunk(delta(map[string]any{"content": l.Reply[:half]}, nil), nil),
		chunk(delta(map[string]any{"content": l.Reply[half:]}, nil), nil))
	switch {
	case l.UsageOnFinishChunk:
		chunks = append(chunks, chunk(delta(map[string]any{}, "stop"), map[string]any{"usage": usage, "timings": timings}))
	case req.StreamOptions.IncludeUsage:
		chunks = append(chunks, chunk(delta(map[string]any{}, "stop"), nil), chunk([]any{}, map[string]any{"usage": usage, "timings": timings}))
	default:
		chunks = append(chunks, chunk(delta(map[string]any{}, "stop"), map[string]any{"timings": timings}))
	}
	chunks = append(chunks, Chunk{Data: "data: [DONE]\n\n"})
	return &Response{Chunks: chunks, Delay: delay}, release
}
