package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
)

// Hosts lists the provider's own API hosts.
func (Adapter) Hosts() []string { return []string{"api.openai.com"} }

// notParams are the top-level request fields that are not generation
// parameters: the conversation itself, transport options, and fields that
// identify or account for the caller. Every other field is a parameter,
// including ones llmtap has never seen and the options of compatible servers.
var notParams = map[string]bool{
	"model": true, "messages": true, "tools": true, "tool_choice": true,
	"stream": true, "stream_options": true, "n": true,
	"user": true, "metadata": true, "store": true,
	"safety_identifier": true, "prompt_cache_key": true,
}

// Normalise turns a Chat Completions request and its non-streaming-shaped
// response into a case. The raw bodies are kept as they were.
func (a Adapter) Normalise(req, resp []byte) (model.Case, error) {
	c := model.Case{Provider: a.Name(), Request: req, Response: resp}
	top, err := jsonx.Object(req)
	if err != nil {
		return c, fail("request: %w", err)
	}
	if c.Model, err = jsonx.String(top["model"]); err != nil || c.Model == "" {
		return c, fail("request: model is missing or not a string")
	}
	if c.Stream, err = jsonx.Bool(top["stream"]); err != nil {
		return c, fail("request: stream: %w", err)
	}
	n, err := jsonx.Int(top["n"])
	if err != nil {
		return c, fail("request: n: %w", err)
	}
	if n > 1 {
		return c, adapter.Unsupported("multi-choice")
	}
	for k, v := range top {
		if !notParams[k] {
			if c.Params == nil {
				c.Params = map[string]json.RawMessage{}
			}
			c.Params[k] = jsonx.Compact(v)
		}
	}

	conv := &c.Canonical
	msgs, err := jsonx.Array(top["messages"])
	if err != nil {
		return c, fail("request: messages: %w", err)
	}
	conv.Messages = make([]model.Message, 0, len(msgs))
	leading := true   // still in the run of system messages that opens the conversation
	prevTool := false // the previous message was a tool result, now a user turn
	for i, raw := range msgs {
		m, err := jsonx.Object(raw)
		if err != nil {
			return c, fail("request: message %d: %w", i, err)
		}
		role, err := jsonx.String(m["role"])
		if err != nil {
			return c, fail("request: message %d: role: %w", i, err)
		}
		blocks, err := messageBlocks(m)
		if err != nil {
			return c, fail("request: message %d: %w", i, err)
		}
		isSystem := role == "system" || role == "developer"
		if leading && isSystem {
			conv.System = append(conv.System, blocks...)
			continue
		}
		leading = false
		isTool := role == "tool"
		switch {
		case isSystem:
			role = model.RoleSystem
		case isTool:
			id, err := jsonx.String(m["tool_call_id"])
			if err != nil {
				return c, fail("request: message %d: tool_call_id: %w", i, err)
			}
			result := model.Block{Type: model.BlockToolResult, ToolUseID: id, Content: blocks}
			if prevTool {
				last := &conv.Messages[len(conv.Messages)-1]
				last.Content = append(last.Content, result)
				continue
			}
			role, blocks = model.RoleUser, []model.Block{result}
		}
		prevTool = isTool
		if blocks == nil {
			blocks = []model.Block{}
		}
		conv.Messages = append(conv.Messages, model.Message{Role: role, Content: blocks})
	}
	if conv.Tools, err = tools(top["tools"]); err != nil {
		return c, fail("request: tools: %w", err)
	}
	if !jsonx.Absent(top["tool_choice"]) {
		conv.ToolChoice = jsonx.Compact(top["tool_choice"])
	}

	if c.Output, c.Usage, err = a.ParseResponse(resp); err != nil {
		return c, err
	}
	c.Timings = c.Output.Timings
	return c, nil
}

// ParseResponse reads a chat completion.
func (Adapter) ParseResponse(resp []byte) (model.Output, model.Usage, error) {
	var out model.Output
	var usage model.Usage
	top, err := jsonx.Object(resp)
	if err != nil {
		return out, usage, fail("response: %w", err)
	}
	if jsonx.Absent(top["choices"]) && !jsonx.Absent(top["error"]) {
		return out, usage, fail("response is an error: %s", jsonx.Compact(top["error"]))
	}
	choices, err := jsonx.Array(top["choices"])
	if err != nil {
		return out, usage, fail("response: choices: %w", err)
	}
	switch {
	case len(choices) == 0:
		return out, usage, fail("response: no choices")
	case len(choices) > 1:
		return out, usage, adapter.Unsupported("multi-choice")
	}
	choice, err := jsonx.Object(choices[0])
	if err != nil {
		return out, usage, fail("response: choice: %w", err)
	}
	msg, err := jsonx.Object(choice["message"])
	if err != nil {
		return out, usage, fail("response: message: %w", err)
	}
	if out.Blocks, err = messageBlocks(msg); err != nil {
		return out, usage, fail("response: %w", err)
	}
	if out.Blocks == nil {
		out.Blocks = []model.Block{}
	}
	if out.ProviderStopReason, err = jsonx.String(choice["finish_reason"]); err != nil {
		return out, usage, fail("response: finish_reason: %w", err)
	}
	out.StopReason = stopReason(out.ProviderStopReason)
	for _, b := range out.Blocks {
		if b.Type == model.BlockRefusal {
			out.StopReason = model.StopRefusal
		}
	}

	if !jsonx.Absent(top["usage"]) {
		u, err := jsonx.Object(top["usage"])
		if err != nil {
			return out, usage, fail("response: usage: %w", err)
		}
		if usage.InputTokens, err = jsonx.Int(u["prompt_tokens"]); err != nil {
			return out, usage, fail("response: usage.prompt_tokens: %w", err)
		}
		if usage.OutputTokens, err = jsonx.Int(u["completion_tokens"]); err != nil {
			return out, usage, fail("response: usage.completion_tokens: %w", err)
		}
		if !jsonx.Absent(u["prompt_tokens_details"]) {
			d, err := jsonx.Object(u["prompt_tokens_details"])
			if err != nil {
				return out, usage, fail("response: usage.prompt_tokens_details: %w", err)
			}
			if usage.CacheReadTokens, err = jsonx.Int(d["cached_tokens"]); err != nil {
				return out, usage, fail("response: usage.prompt_tokens_details.cached_tokens: %w", err)
			}
		}
		// prompt_tokens includes the cached tokens; canonical counts do not overlap.
		usage.InputTokens = max(usage.InputTokens-usage.CacheReadTokens, 0)
	} else {
		// A stream sent without stream_options.include_usage has none.
		usage.Unknown = true
	}
	out.Timings = timings(top["timings"])
	return out, usage, nil
}

// timings reads llama-server's timings object. A response without one, or
// with one that carries no token counts, has no timings: nil, never zeros.
// A malformed object is treated the same way; it is not a reason to lose
// the exchange.
func timings(raw json.RawMessage) *model.Timings {
	if jsonx.Kind(raw) != '{' {
		return nil
	}
	var t struct {
		PromptN     *float64 `json:"prompt_n"`
		PredictedN  *float64 `json:"predicted_n"`
		CacheN      *float64 `json:"cache_n"`
		PromptMs    *float64 `json:"prompt_ms"`
		PredictedMs *float64 `json:"predicted_ms"`
	}
	if json.Unmarshal(raw, &t) != nil || (t.PromptN == nil && t.PredictedN == nil) {
		return nil
	}
	num := func(p *float64) float64 {
		if p == nil || *p < 0 || *p != *p || *p > 1e15 {
			return 0
		}
		return *p
	}
	return &model.Timings{
		PromptN: int(num(t.PromptN)), PredictedN: int(num(t.PredictedN)), CacheN: int(num(t.CacheN)),
		PromptMs: num(t.PromptMs), PredictedMs: num(t.PredictedMs),
	}
}

func stopReason(s string) string {
	switch s {
	case "":
		return ""
	case "stop":
		return model.StopEndTurn
	case "length":
		return model.StopMaxTokens
	case "tool_calls", "function_call":
		return model.StopToolUse
	case "content_filter":
		return model.StopContentFilter
	default:
		return model.StopOther
	}
}

// messageBlocks reads everything a message carries, in a fixed order:
// reasoning (compatible servers), content, refusal, then tool calls.
func messageBlocks(m map[string]json.RawMessage) ([]model.Block, error) {
	var out []model.Block
	if s, _ := jsonx.String(m["reasoning_content"]); s != "" {
		out = append(out, model.Block{Type: model.BlockThinking, Text: s})
	}
	blocks, err := content(m["content"])
	if err != nil {
		return nil, err
	}
	out = append(out, blocks...)
	if s, _ := jsonx.String(m["refusal"]); s != "" {
		out = append(out, model.Block{Type: model.BlockRefusal, Text: s})
	}
	if !jsonx.Absent(m["tool_calls"]) {
		calls, err := jsonx.Array(m["tool_calls"])
		if err != nil {
			return nil, fmt.Errorf("tool_calls: %w", err)
		}
		for i, raw := range calls {
			b, err := toolCallBlock(raw)
			if err != nil {
				return nil, fmt.Errorf("tool call %d: %w", i, err)
			}
			out = append(out, b)
		}
	}
	if !jsonx.Absent(m["function_call"]) { // the API before tool_calls
		if f, err := jsonx.Object(m["function_call"]); err == nil {
			b := model.Block{Type: model.BlockToolUse}
			b.Name, _ = jsonx.String(f["name"])
			b.Input = arguments(f["arguments"])
			out = append(out, b)
		}
	}
	return out, nil
}

// content reads a content value: a string, a list of parts, or nothing.
func content(raw json.RawMessage) ([]model.Block, error) {
	switch jsonx.Kind(raw) {
	case 0, 'n':
		return nil, nil
	case '"':
		s, err := jsonx.String(raw)
		if err != nil {
			return nil, err
		}
		if s == "" {
			return nil, nil
		}
		return []model.Block{{Type: model.BlockText, Text: s}}, nil
	case '[':
		items, err := jsonx.Array(raw)
		if err != nil {
			return nil, err
		}
		out := make([]model.Block, 0, len(items))
		for i, item := range items {
			m, err := jsonx.Object(item)
			if err != nil {
				return nil, fmt.Errorf("content part %d: %w", i, err)
			}
			typ, err := jsonx.String(m["type"])
			if err != nil || typ == "" {
				return nil, fmt.Errorf("content part %d: type is missing or not a string", i)
			}
			var b model.Block
			switch typ {
			case "text":
				b.Type = model.BlockText
				if b.Text, err = jsonx.String(m["text"]); err != nil {
					return nil, fmt.Errorf("content part %d: text: %w", i, err)
				}
			case "refusal":
				b.Type = model.BlockRefusal
				b.Text, _ = jsonx.String(m["refusal"])
			case "image_url":
				b.Type = model.BlockImage // the payload stays in the raw request
			case "file":
				b.Type = model.BlockDocument
			case "input_audio":
				b.Type = typ
			default:
				b.Type, b.Raw = typ, jsonx.Compact(item)
			}
			out = append(out, b)
		}
		return out, nil
	default:
		return nil, errors.New("content is neither a string nor a list of parts")
	}
}

func toolCallBlock(raw json.RawMessage) (model.Block, error) {
	m, err := jsonx.Object(raw)
	if err != nil {
		return model.Block{}, err
	}
	typ, _ := jsonx.String(m["type"])
	b := model.Block{Type: model.BlockToolUse}
	b.ID, _ = jsonx.String(m["id"])
	switch {
	case typ == "function" || (typ == "" && !jsonx.Absent(m["function"])):
		f, err := jsonx.Object(m["function"])
		if err != nil {
			return model.Block{}, fmt.Errorf("function: %w", err)
		}
		b.Name, _ = jsonx.String(f["name"])
		b.Input = arguments(f["arguments"])
	case typ == "custom":
		f, err := jsonx.Object(m["custom"])
		if err != nil {
			return model.Block{}, fmt.Errorf("custom: %w", err)
		}
		b.Name, _ = jsonx.String(f["name"])
		if !jsonx.Absent(f["input"]) {
			b.Input = jsonx.Compact(f["input"]) // free text, kept as a JSON string
		}
	default:
		return model.Block{Type: typ, Raw: jsonx.Compact(raw)}, nil
	}
	return b, nil
}

// arguments turns the arguments string of a function call into the tool
// input. Models do emit invalid JSON here; such arguments are kept as a
// JSON string so that the difference is visible and nothing is dropped.
func arguments(raw json.RawMessage) json.RawMessage {
	s, err := jsonx.String(raw)
	if err != nil { // not a string: some compatible servers send an object
		return jsonx.Compact(raw)
	}
	if strings.TrimSpace(s) == "" {
		return nil
	}
	if json.Valid([]byte(s)) {
		return jsonx.Compact(json.RawMessage(s))
	}
	return jsonx.Compact(raw)
}

func tools(raw json.RawMessage) ([]model.Tool, error) {
	if jsonx.Absent(raw) {
		return nil, nil
	}
	items, err := jsonx.Array(raw)
	if err != nil {
		return nil, err
	}
	out := make([]model.Tool, 0, len(items))
	for i, item := range items {
		m, err := jsonx.Object(item)
		if err != nil {
			return nil, fmt.Errorf("tool %d: %w", i, err)
		}
		var t model.Tool
		typ, _ := jsonx.String(m["type"])
		if f, err := jsonx.Object(m["function"]); typ == "function" && err == nil {
			t.Name, _ = jsonx.String(f["name"])
			t.Description, _ = jsonx.String(f["description"])
			if !jsonx.Absent(f["parameters"]) {
				t.Schema = jsonx.Compact(f["parameters"])
			}
		} else {
			t.Type = typ
			if inner, err := jsonx.Object(m[typ]); err == nil {
				t.Name, _ = jsonx.String(inner["name"])
			}
			t.Raw = jsonx.Compact(item)
		}
		out = append(out, t)
	}
	return out, nil
}

func fail(format string, args ...any) error {
	return fmt.Errorf("openai: "+format, args...)
}
