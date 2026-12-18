// Package anthropic adapts the Anthropic Messages API to llmtap.
package anthropic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/solasamuel/llmtap/internal/sse"
)

// Adapter implements llmtap's provider adapter for the Messages API.
type Adapter struct{}

// Name identifies the provider in stored cases.
func (Adapter) Name() string { return "anthropic" }

// maxBlocks bounds content block indexes so a malformed stream cannot make
// the accumulator allocate without limit.
const maxBlocks = 4096

// ReassembleStream turns a Messages API event stream into the Message JSON
// the same request would have returned without streaming.
//
// It works on generic JSON objects rather than typed structs so that fields
// llmtap does not know about survive. Unknown event and delta types are
// ignored, as the API's versioning policy asks of clients.
func (Adapter) ReassembleStream(events []sse.Event) (json.RawMessage, error) {
	var (
		msg     map[string]any
		content []any
		partial = map[int]*strings.Builder{} // tool input JSON, by block index
		done    bool
	)
	block := func(d map[string]any) (map[string]any, int, error) {
		i, err := index(d)
		if err != nil {
			return nil, 0, err
		}
		if i >= len(content) {
			return nil, 0, fmt.Errorf("event for content block %d, which was never started", i)
		}
		b, ok := content[i].(map[string]any)
		if !ok {
			return nil, 0, fmt.Errorf("content block %d is not an object", i)
		}
		return b, i, nil
	}

	for _, ev := range events {
		if done {
			break
		}
		d, err := object(ev.Data)
		if err != nil {
			return nil, fmt.Errorf("event %q: %w", ev.Type, err)
		}
		typ, _ := d["type"].(string)
		if typ == "" {
			typ = ev.Type
		}
		if msg == nil && typ != "message_start" && typ != "ping" && typ != "error" && typ != "message_stop" {
			if strings.HasPrefix(typ, "content_block_") || typ == "message_delta" {
				return nil, fmt.Errorf("%s before message_start", typ)
			}
		}
		switch typ {
		case "message_start":
			m, ok := d["message"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("message_start without a message object")
			}
			msg, content = m, nil

		case "content_block_start":
			i, err := index(d)
			if err != nil {
				return nil, err
			}
			b, ok := d["content_block"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("content_block_start %d without a content_block object", i)
			}
			for len(content) <= i {
				content = append(content, nil)
			}
			content[i] = b

		case "content_block_delta":
			b, i, err := block(d)
			if err != nil {
				return nil, err
			}
			delta, _ := d["delta"].(map[string]any)
			switch delta["type"] {
			case "text_delta":
				appendString(b, "text", delta["text"])
			case "thinking_delta":
				appendString(b, "thinking", delta["thinking"])
			case "signature_delta":
				b["signature"] = delta["signature"]
			case "citations_delta":
				list, _ := b["citations"].([]any)
				b["citations"] = append(list, delta["citation"])
			case "input_json_delta":
				if partial[i] == nil {
					partial[i] = &strings.Builder{}
				}
				s, _ := delta["partial_json"].(string)
				partial[i].WriteString(s)
			}

		case "content_block_stop":
			b, i, err := block(d)
			if err != nil {
				return nil, err
			}
			if p := partial[i]; p != nil && strings.TrimSpace(p.String()) != "" {
				input, err := value(p.String())
				if err != nil {
					return nil, fmt.Errorf("tool input of content block %d: %w", i, err)
				}
				b["input"] = input
			}

		case "message_delta":
			if delta, ok := d["delta"].(map[string]any); ok {
				for k, v := range delta {
					msg[k] = v
				}
			}
			if usage, ok := d["usage"].(map[string]any); ok {
				total, _ := msg["usage"].(map[string]any)
				if total == nil {
					total = map[string]any{}
				}
				for k, v := range usage {
					total[k] = v
				}
				msg["usage"] = total
			}

		case "message_stop":
			done = true

		case "error":
			return nil, fmt.Errorf("%w: the upstream sent an error event", sse.ErrIncomplete)
		}
	}
	if !done || msg == nil {
		return nil, sse.ErrIncomplete
	}
	for i, b := range content {
		if b == nil {
			return nil, fmt.Errorf("content block %d was never started", i)
		}
	}
	if content == nil {
		content = []any{}
	}
	msg["content"] = content
	return json.Marshal(msg)
}

func appendString(obj map[string]any, key string, add any) {
	cur, _ := obj[key].(string)
	s, _ := add.(string)
	obj[key] = cur + s
}

func index(d map[string]any) (int, error) {
	n, ok := d["index"].(json.Number)
	if !ok {
		return 0, fmt.Errorf("event without a numeric index")
	}
	i, err := n.Int64()
	if err != nil || i < 0 || i >= maxBlocks {
		return 0, fmt.Errorf("content block index %s out of range", n)
	}
	return int(i), nil
}

// value decodes JSON keeping numbers exact.
func value(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("invalid JSON: trailing data")
	}
	return v, nil
}

func object(s string) (map[string]any, error) {
	if len(bytes.TrimSpace([]byte(s))) == 0 {
		return map[string]any{}, nil
	}
	v, err := value(s)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("event data is not a JSON object")
	}
	return m, nil
}
