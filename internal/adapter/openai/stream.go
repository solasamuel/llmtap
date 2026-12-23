// Package openai adapts the OpenAI Chat Completions API, and servers
// compatible with it, to llmtap.
package openai

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/solasamuel/llmtap/internal/sse"
)

// Adapter implements llmtap's provider adapter for Chat Completions.
type Adapter struct{}

// Name identifies the provider in stored cases.
func (Adapter) Name() string { return "openai" }

// maxIndex bounds choice and tool-call indexes so a malformed stream cannot
// make the accumulator allocate without limit.
const maxIndex = 1024

type toolCall struct {
	id, typ, name string
	args          strings.Builder
}

type choice struct {
	role         string
	content      strings.Builder
	hasContent   bool
	refusal      strings.Builder
	hasRefusal   bool
	reasoning    strings.Builder // reasoning_content, from compatible servers
	hasReasoning bool
	toolCalls    []*toolCall
	finishReason any
}

// ReassembleStream turns a stream of chat.completion.chunk objects into the
// chat.completion the same request would have returned without streaming.
// Top-level fields llmtap does not model are carried over from every
// chunk, the last value winning: servers put per-request figures on the
// closing chunk, as llama-server does with its timings.
func (Adapter) ReassembleStream(events []sse.Event) (json.RawMessage, error) {
	var (
		out     map[string]any
		choices []*choice
		done    bool
	)
	for _, ev := range events {
		if strings.TrimSpace(ev.Data) == "[DONE]" {
			done = true
			break
		}
		chunk, err := object(ev.Data)
		if err != nil {
			return nil, err
		}
		if _, failed := chunk["error"]; failed {
			return nil, fmt.Errorf("%w: the upstream sent an error chunk", sse.ErrIncomplete)
		}
		if out == nil {
			out = map[string]any{}
		}
		for k, v := range chunk {
			if k != "choices" && k != "usage" {
				out[k] = v
			}
		}
		if usage, ok := chunk["usage"].(map[string]any); ok {
			out["usage"] = usage
		}
		list, _ := chunk["choices"].([]any)
		for _, raw := range list {
			c, ok := raw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("choice is not an object")
			}
			i, err := index(c, "choice")
			if err != nil {
				return nil, err
			}
			for len(choices) <= i {
				choices = append(choices, &choice{role: "assistant"})
			}
			if err := choices[i].apply(c); err != nil {
				return nil, err
			}
		}
	}
	if !done || out == nil {
		return nil, sse.ErrIncomplete
	}

	rendered := make([]any, len(choices))
	for i, c := range choices {
		msg := map[string]any{"role": c.role, "content": nil}
		if c.hasContent {
			msg["content"] = c.content.String()
		}
		if c.hasRefusal {
			msg["refusal"] = c.refusal.String()
		}
		if c.hasReasoning {
			msg["reasoning_content"] = c.reasoning.String()
		}
		if len(c.toolCalls) > 0 {
			calls := make([]any, len(c.toolCalls))
			for j, tc := range c.toolCalls {
				if tc == nil {
					return nil, fmt.Errorf("tool call %d was never started", j)
				}
				typ := tc.typ
				if typ == "" {
					typ = "function"
				}
				calls[j] = map[string]any{"id": tc.id, "type": typ, "function": map[string]any{"name": tc.name, "arguments": tc.args.String()}}
			}
			msg["tool_calls"] = calls
		}
		rendered[i] = map[string]any{"index": i, "message": msg, "finish_reason": c.finishReason}
	}
	out["object"] = "chat.completion"
	out["choices"] = rendered
	return json.Marshal(out)
}

func (c *choice) apply(chunk map[string]any) error {
	if fr := chunk["finish_reason"]; fr != nil {
		c.finishReason = fr
	}
	delta, _ := chunk["delta"].(map[string]any)
	if role, ok := delta["role"].(string); ok && role != "" {
		c.role = role
	}
	// A streamed message opens with content "" (or refusal "") even when it
	// goes on to carry only tool calls or a refusal; the non-streaming form
	// of such a message has content null. Only non-empty text counts.
	if s, ok := delta["content"].(string); ok && s != "" {
		c.content.WriteString(s)
		c.hasContent = true
	}
	if s, ok := delta["refusal"].(string); ok && s != "" {
		c.refusal.WriteString(s)
		c.hasRefusal = true
	}
	if s, ok := delta["reasoning_content"].(string); ok && s != "" {
		c.reasoning.WriteString(s)
		c.hasReasoning = true
	}
	calls, _ := delta["tool_calls"].([]any)
	for _, raw := range calls {
		d, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("tool call delta is not an object")
		}
		i, err := index(d, "tool call")
		if err != nil {
			return err
		}
		for len(c.toolCalls) <= i {
			c.toolCalls = append(c.toolCalls, nil)
		}
		if c.toolCalls[i] == nil {
			c.toolCalls[i] = &toolCall{}
		}
		tc := c.toolCalls[i]
		if id, ok := d["id"].(string); ok && id != "" {
			tc.id = id
		}
		if typ, ok := d["type"].(string); ok && typ != "" {
			tc.typ = typ
		}
		if fn, ok := d["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok {
				tc.name += name
			}
			if args, ok := fn["arguments"].(string); ok {
				tc.args.WriteString(args)
			}
		}
	}
	return nil
}

func index(obj map[string]any, what string) (int, error) {
	n, ok := obj["index"].(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s without a numeric index", what)
	}
	i, err := n.Int64()
	if err != nil || i < 0 || i >= maxIndex {
		return 0, fmt.Errorf("%s index %s out of range", what, n)
	}
	return int(i), nil
}

func object(s string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("chunk is not valid JSON: %w", err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("chunk is not a JSON object")
	}
	return m, nil
}
