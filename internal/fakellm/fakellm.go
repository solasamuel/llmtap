// Package fakellm is a scriptable stand-in for the Anthropic and OpenAI
// APIs. No test in the default suite calls a real provider: integration and
// end-to-end tests, and later the offline demo, run against this server.
//
// Unscripted routes answer with plausible defaults: POST /v1/messages and
// POST /v1/chat/completions return a short reply (as an SSE stream when the
// request body has "stream": true), GET /v1/models returns a list, and
// anything else is a 404.
package fakellm

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"
)

// Chunk is one flushed write of a response body, sent after Delay.
type Chunk struct {
	Data  string
	Delay time.Duration
}

// Response scripts one reply.
type Response struct {
	Status int           // default 200
	Header http.Header   // Content-Type defaults to application/json, or text/event-stream when Chunks is set
	Body   []byte        // written in one piece, after Delay
	Chunks []Chunk       // written and flushed one at a time; used instead of Body
	Delay  time.Duration // wait before the status line is sent
	Gzip   bool          // gzip Body and set Content-Encoding
	// Truncate aborts the connection after the body or chunks are written,
	// so the client sees the response end without its proper terminator.
	Truncate bool
}

// Request is one request the server received.
type Request struct {
	Method, Path, RawQuery, Host string
	Header                       http.Header
	Body                         []byte
	FirstByteAt                  time.Time // first byte of the body read (or headers, if no body)
	DoneAt                       time.Time // body fully read
	EndedAt                      time.Time // the handler returned; zero while it has not
}

// Server is the fake provider.
type Server struct {
	*httptest.Server

	mu          sync.Mutex
	scripts     map[string][]Response
	requests    []Request
	inFlight    int
	maxInFlight int
	respond     func(Request) *Response
	llama       *llamaState // nil unless the server stands in for llama-server
}

// TB is the part of testing.TB the server needs; it lets the demo use the
// server without a test.
type TB interface{ Cleanup(func()) }

// New starts a server and stops it when the test ends.
func New(tb TB) *Server {
	s := Start()
	tb.Cleanup(s.Close)
	return s
}

// Start starts a server that the caller closes.
func Start() *Server {
	s := &Server{scripts: map[string][]Response{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// On scripts the replies for a method and path. They are served in order;
// the last one repeats.
func (s *Server) On(method, path string, replies ...Response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scripts[method+" "+path] = replies
}

// Respond installs a function that may answer any request itself, for
// replies that depend on what was asked. It runs before the scripts; a nil
// result leaves the request to them.
func (s *Server) Respond(fn func(Request) *Response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.respond = fn
}

// Requests returns a copy of the request log.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// MaxInFlight is the highest number of requests served at the same time.
func (s *Server) MaxInFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxInFlight
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.inFlight++
	s.maxInFlight = max(s.maxInFlight, s.inFlight)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.mu.Unlock()
	}()

	rec := Request{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Host: r.Host, Header: r.Header.Clone()}
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Body.Read(buf)
		if n > 0 && rec.FirstByteAt.IsZero() {
			rec.FirstByteAt = time.Now()
		}
		rec.Body = append(rec.Body, buf[:n]...)
		if err != nil {
			break
		}
	}
	rec.DoneAt = time.Now()
	if rec.FirstByteAt.IsZero() {
		rec.FirstByteAt = rec.DoneAt
	}

	s.mu.Lock()
	s.requests = append(s.requests, rec)
	index := len(s.requests) - 1
	respond := s.respond
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.requests[index].EndedAt = time.Now()
		s.mu.Unlock()
	}()
	if respond != nil {
		if reply := respond(rec); reply != nil {
			write(w, r, *reply)
			return
		}
	}
	if reply, release := s.llamaReply(r, rec); reply != nil {
		defer release()
		write(w, r, *reply)
		return
	}
	s.mu.Lock()
	key := r.Method + " " + r.URL.Path
	script, scripted := s.scripts[key]
	var reply Response
	if scripted && len(script) > 0 {
		reply = script[0]
		if len(script) > 1 {
			s.scripts[key] = script[1:]
		}
	}
	s.mu.Unlock()
	if !scripted || len(script) == 0 {
		reply = defaultReply(r.Method, r.URL.Path, rec.Body)
	}
	write(w, r, reply)
}

func write(w http.ResponseWriter, r *http.Request, reply Response) {
	if reply.Delay > 0 {
		// A client that gives up is not kept waiting for: the handler
		// ends, so closing the server is never held up by a long delay.
		t := time.NewTimer(reply.Delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-r.Context().Done():
			return
		}
	}
	for k, v := range reply.Header {
		w.Header()[k] = v
	}
	if w.Header().Get("Content-Type") == "" {
		if reply.Chunks != nil {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
	}
	body := reply.Body
	if reply.Gzip {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = zw.Write(body)
		_ = zw.Close()
		body = b.Bytes()
		w.Header().Set("Content-Encoding", "gzip")
	}
	status := reply.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	flusher, _ := w.(http.Flusher)
	if reply.Chunks != nil {
		for _, c := range reply.Chunks {
			if c.Delay > 0 {
				t := time.NewTimer(c.Delay)
				select {
				case <-t.C:
				case <-r.Context().Done(): // as above: nobody is listening
					t.Stop()
					return
				}
			}
			_, _ = io.WriteString(w, c.Data)
			if flusher != nil {
				flusher.Flush()
			}
		}
	} else {
		_, _ = w.Write(body)
	}
	if reply.Truncate {
		if flusher != nil {
			flusher.Flush()
		}
		panic(http.ErrAbortHandler) // closes the connection without a clean end
	}
}

func defaultReply(method, path string, body []byte) Response {
	var req struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &req)
	switch {
	case method == http.MethodPost && path == "/v1/messages":
		if req.Stream {
			return Response{Chunks: AnthropicStream("Hello from fakellm.")}
		}
		return Response{Body: AnthropicMessage("Hello from fakellm.")}
	case method == http.MethodPost && path == "/v1/chat/completions":
		if req.Stream {
			return Response{Chunks: OpenAIStream("Hello from fakellm.")}
		}
		return Response{Body: OpenAIChat("Hello from fakellm.")}
	case method == http.MethodGet && path == "/v1/models":
		return Response{Body: []byte(`{"data":[{"id":"fake-model","type":"model"}],"has_more":false}`)}
	}
	return Response{Status: http.StatusNotFound, Body: []byte(`{"type":"error","error":{"type":"not_found_error","message":"not found"}}`)}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// AnthropicMessage is a non-streaming Messages API response with one text block.
func AnthropicMessage(text string) []byte {
	return []byte(mustJSON(map[string]any{
		"id": "msg_fake01", "type": "message", "role": "assistant", "model": "fake-model",
		"content":     []any{map[string]any{"type": "text", "text": text}},
		"stop_reason": "end_turn", "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 12, "output_tokens": 6},
	}))
}

// AnthropicStream is the SSE form of AnthropicMessage(text): the text is
// split into two deltas so reassembly has something to join.
func AnthropicStream(text string) []Chunk {
	half := len(text) / 2
	event := func(name string, data any) Chunk {
		return Chunk{Data: "event: " + name + "\ndata: " + mustJSON(data) + "\n\n"}
	}
	return []Chunk{
		event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": "msg_fake01", "type": "message", "role": "assistant", "model": "fake-model",
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 12, "output_tokens": 1},
		}}),
		event("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}),
		event("ping", map[string]any{"type": "ping"}),
		event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text[:half]}}),
		event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text[half:]}}),
		event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
		event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 6}}),
		event("message_stop", map[string]any{"type": "message_stop"}),
	}
}

// OpenAIChat is a non-streaming Chat Completions response.
func OpenAIChat(text string) []byte {
	return []byte(mustJSON(map[string]any{
		"id": "chatcmpl-fake01", "object": "chat.completion", "created": 1700000000, "model": "fake-model",
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 6, "total_tokens": 18},
	}))
}

// OpenAIStream is the SSE form of OpenAIChat(text), with a final usage chunk.
func OpenAIStream(text string) []Chunk {
	half := len(text) / 2
	chunk := func(choices []any, usage any) Chunk {
		m := map[string]any{"id": "chatcmpl-fake01", "object": "chat.completion.chunk", "created": 1700000000, "model": "fake-model", "choices": choices}
		if usage != nil {
			m["usage"] = usage
		}
		return Chunk{Data: "data: " + mustJSON(m) + "\n\n"}
	}
	choice := func(delta map[string]any, finish any) []any {
		return []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}
	}
	return []Chunk{
		chunk(choice(map[string]any{"role": "assistant", "content": ""}, nil), nil),
		chunk(choice(map[string]any{"content": text[:half]}, nil), nil),
		chunk(choice(map[string]any{"content": text[half:]}, nil), nil),
		chunk(choice(map[string]any{}, "stop"), nil),
		chunk([]any{}, map[string]any{"prompt_tokens": 12, "completion_tokens": 6, "total_tokens": 18}),
		{Data: "data: [DONE]\n\n"},
	}
}
