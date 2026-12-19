package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

var registry = adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}

func normalise(provider string, req, resp []byte) (model.Case, error) {
	a, ok := registry.ByName(provider)
	if !ok {
		return model.Case{}, errors.New("no adapter for " + provider)
	}
	return a.Normalise(req, resp)
}

func testEngine(t testing.TB) *redact.Engine {
	t.Helper()
	e, err := redact.New(redact.Options{Salt: bytes.Repeat([]byte{0x5a}, 32), Normalise: normalise})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// spec describes a captured exchange in the terms the tests care about.
type spec struct {
	Provider string // "anthropic" (default) or "openai"
	Model    string
	System   string
	User     string
	Reply    string
	At       time.Time
	Stream   bool
	Extra    map[string]any // extra top-level request fields
	Cost     *float64
}

var t0 = time.Date(2026, 12, 1, 9, 30, 0, 123456789, time.UTC)

// redacted builds the case the capture path would hand to the store.
func redacted(t testing.TB, e *redact.Engine, s spec) redact.Redacted {
	t.Helper()
	if s.Provider == "" {
		s.Provider = "anthropic"
	}
	if s.Model == "" {
		s.Model = "claude-test-1"
	}
	if s.At.IsZero() {
		s.At = t0
	}
	req := map[string]any{"model": s.Model}
	for k, v := range s.Extra {
		req[k] = v
	}
	var resp map[string]any
	endpoint := "/v1/messages"
	if s.Provider == "openai" {
		endpoint = "/v1/chat/completions"
		var msgs []any
		if s.System != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": s.System})
		}
		req["messages"] = append(msgs, map[string]any{"role": "user", "content": s.User})
		resp = map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion", "model": s.Model,
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": s.Reply}}},
			"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 7},
		}
	} else {
		req["max_tokens"] = 256
		if s.System != "" {
			req["system"] = s.System
		}
		req["messages"] = []any{map[string]any{"role": "user", "content": s.User}}
		resp = map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": s.Model,
			"content":     []any{map[string]any{"type": "text", "text": s.Reply}},
			"stop_reason": "end_turn",
			"usage":       map[string]any{"input_tokens": 12, "output_tokens": 7, "cache_read_input_tokens": 3, "cache_creation_input_tokens": 2},
		}
	}
	reqJSON, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	respJSON, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	return redactRaw(t, e, s.Provider, endpoint, reqJSON, respJSON, func(c *model.Case) {
		c.CapturedAt, c.Stream, c.CostUSD = s.At, s.Stream, s.Cost
	})
}

func redactRaw(t testing.TB, e *redact.Engine, provider, endpoint string, req, resp []byte, edit func(*model.Case)) redact.Redacted {
	t.Helper()
	c, err := normalise(provider, req, resp)
	if err != nil {
		t.Fatal(err)
	}
	c.Provider, c.Endpoint = provider, endpoint
	c.LatencyMs, c.TTFBMs = 840, 210
	if edit != nil {
		edit(&c)
	}
	r, err := e.Apply(c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func newGolden(t testing.TB) *Golden {
	t.Helper()
	g, err := OpenGolden(ctx, filepath.Join(t.TempDir(), "cases.db"), ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func count(t testing.TB, g *Golden, where string, args ...any) int {
	t.Helper()
	q := "SELECT count(*) FROM cases"
	if where != "" {
		q += " WHERE " + where
	}
	var n int
	if err := g.db.r.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
