package anthropic

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
)

// Hosts lists the provider's own API hosts.
func (Adapter) Hosts() []string { return []string{"api.anthropic.com"} }

// notParams are the top-level request fields that are not generation
// parameters: the conversation itself, and fields that identify the caller.
// Every other field is a parameter, including ones llmtap has never seen,
// so that a new API feature shows up in a case without a code change.
var notParams = map[string]bool{
	"model": true, "system": true, "messages": true, "tools": true,
	"tool_choice": true, "stream": true, "metadata": true,
}

// Normalise turns a Messages API request and its non-streaming-shaped
// response into a case. The raw bodies are kept as they were.
func (a Adapter) Normalise(req, resp []byte) (model.Case, error) {
	c := model.Case{Provider: a.Name(), Request: req, Response: resp}
	top, err := jsonx.Object(req)
	if err != nil {
		return c, fail("request: %w", err)
	}
	if !jsonx.Absent(top["thread"]) {
		// The API holds the earlier turns; the request has only the new
		// ones, so replaying it would ask a different question.
		return c, adapter.Unsupported("thread")
	}
	if c.Model, err = jsonx.String(top["model"]); err != nil || c.Model == "" {
		return c, fail("request: model is missing or not a string")
	}
	if c.Stream, err = jsonx.Bool(top["stream"]); err != nil {
		return c, fail("request: stream: %w", err)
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
	if conv.System, err = content(top["system"]); err != nil {
		return c, fail("request: system: %w", err)
	}
	msgs, err := jsonx.Array(top["messages"])
	if err != nil {
		return c, fail("request: messages: %w", err)
	}
	conv.Messages = make([]model.Message, 0, len(msgs))
	systemInside := false
	for i, raw := range msgs {
		m, err := jsonx.Object(raw)
		if err != nil {
			return c, fail("request: message %d: %w", i, err)
		}
		role, err := jsonx.String(m["role"])
		if err != nil {
			return c, fail("request: message %d: role: %w", i, err)
		}
		blocks, err := content(m["content"])
		if err != nil {
			return c, fail("request: message %d: %w", i, err)
		}
		if blocks == nil {
			blocks = []model.Block{}
		}
		conv.Messages = append(conv.Messages, model.Message{Role: role, Content: blocks})
		systemInside = systemInside || role == model.RoleSystem
	}
	if conv.Tools, err = tools(top["tools"]); err != nil {
		return c, fail("request: tools: %w", err)
	}
	if !jsonx.Absent(top["tool_choice"]) {
		conv.ToolChoice = jsonx.Compact(top["tool_choice"])
	}
	if jsonx.HasKey(req, "cache_control") {
		conv.ProviderFeatures = append(conv.ProviderFeatures, model.FeatureCacheControl)
	}
	if systemInside {
		conv.ProviderFeatures = append(conv.ProviderFeatures, model.FeatureSystemInConversation)
	}
	if !jsonx.Absent(top["container"]) || refersToFile(top["messages"]) || refersToFile(top["system"]) {
		conv.ProviderFeatures = append(conv.ProviderFeatures, model.FeatureExternalReference)
	}

	if c.Output, c.Usage, err = a.ParseResponse(resp); err != nil {
		return c, err
	}
	return c, nil
}

// ParseResponse reads a Message.
func (Adapter) ParseResponse(resp []byte) (model.Output, model.Usage, error) {
	var out model.Output
	var usage model.Usage
	top, err := jsonx.Object(resp)
	if err != nil {
		return out, usage, fail("response: %w", err)
	}
	if typ, _ := jsonx.String(top["type"]); typ == "error" {
		return out, usage, fail("response is an error: %s", jsonx.Compact(top["error"]))
	}
	if jsonx.Kind(top["content"]) != '[' {
		return out, usage, fail("response: content is missing or not a list")
	}
	if out.Blocks, err = content(top["content"]); err != nil {
		return out, usage, fail("response: %w", err)
	}
	if out.Blocks == nil {
		out.Blocks = []model.Block{}
	}
	if out.ProviderStopReason, err = jsonx.String(top["stop_reason"]); err != nil {
		return out, usage, fail("response: stop_reason: %w", err)
	}
	out.StopReason = stopReason(out.ProviderStopReason)
	if jsonx.Kind(top["stop_details"]) == '{' {
		// Absent on most responses, and read leniently: a refusal whose
		// details llmtap cannot read is still a refusal.
		if details, err := jsonx.Object(top["stop_details"]); err == nil {
			out.StopCategory, _ = jsonx.String(details["category"])
		}
	}

	if !jsonx.Absent(top["usage"]) {
		u, err := jsonx.Object(top["usage"])
		if err != nil {
			return out, usage, fail("response: usage: %w", err)
		}
		for name, dst := range map[string]*int64{
			"input_tokens":                &usage.InputTokens,
			"output_tokens":               &usage.OutputTokens,
			"cache_creation_input_tokens": &usage.CacheWriteTokens,
			"cache_read_input_tokens":     &usage.CacheReadTokens,
		} {
			if *dst, err = jsonx.Int(u[name]); err != nil {
				return out, usage, fail("response: usage.%s: %w", name, err)
			}
		}
		if jsonx.Kind(u["cache_creation"]) == '{' {
			if split, err := jsonx.Object(u["cache_creation"]); err == nil {
				usage.CacheWrite1hTokens, _ = jsonx.Int(split["ephemeral_1h_input_tokens"])
			}
		}
		if speed, _ := jsonx.String(u["speed"]); speed == "fast" {
			usage.Fast = true
		}
	} else {
		usage.Unknown = true
	}
	return out, usage, nil
}

// refersToFile reports whether content, at any depth, has a block that
// names a file by id: {"source": {"type": "file", "file_id": ...}} on a
// document or an image, or a container_upload block. Text that merely
// mentions file_id is a string, not a key, and does not count.
func refersToFile(raw json.RawMessage) bool {
	switch jsonx.Kind(raw) {
	case '[':
		items, err := jsonx.Array(raw)
		if err != nil {
			return false
		}
		return slices.ContainsFunc(items, refersToFile)
	case '{':
		m, err := jsonx.Object(raw)
		if err != nil {
			return false
		}
		if id, _ := jsonx.String(m["file_id"]); id != "" {
			return true
		}
		return refersToFile(m["source"]) || refersToFile(m["content"])
	}
	return false
}

func stopReason(s string) string {
	switch s {
	case "":
		return ""
	case "end_turn":
		return model.StopEndTurn
	case "max_tokens":
		return model.StopMaxTokens
	case "stop_sequence":
		return model.StopSequence
	case "tool_use":
		return model.StopToolUse
	case "refusal":
		return model.StopRefusal
	case "pause_turn":
		return model.StopPauseTurn
	default:
		return model.StopOther
	}
}

// content reads a content value: a string, a list of blocks, or nothing.
// An empty string is no content.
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
			b, err := block(item)
			if err != nil {
				return nil, fmt.Errorf("content block %d: %w", i, err)
			}
			out = append(out, b)
		}
		return out, nil
	default:
		return nil, errors.New("content is neither a string nor a list of blocks")
	}
}

func block(raw json.RawMessage) (model.Block, error) {
	m, err := jsonx.Object(raw)
	if err != nil {
		return model.Block{}, err
	}
	typ, err := jsonx.String(m["type"])
	if err != nil || typ == "" {
		return model.Block{}, errors.New("type is missing or not a string")
	}
	b := model.Block{Type: typ}
	switch typ {
	case "text":
		b.Text, err = jsonx.String(m["text"])
	case "thinking":
		b.Text, err = jsonx.String(m["thinking"])
	case "image", "document", "redacted_thinking":
		// The payload stays in the raw body; a copy here would double the
		// size of every case that carries one, and nothing downstream can
		// read encrypted thinking.
	case "tool_use":
		if b.ID, err = jsonx.String(m["id"]); err != nil {
			break
		}
		if b.Name, err = jsonx.String(m["name"]); err != nil {
			break
		}
		if !jsonx.Absent(m["input"]) {
			b.Input = jsonx.Compact(m["input"])
		}
	case "tool_result":
		if b.ToolUseID, err = jsonx.String(m["tool_use_id"]); err != nil {
			break
		}
		if b.IsError, err = jsonx.Bool(m["is_error"]); err != nil {
			break
		}
		b.Content, err = content(m["content"])
	default:
		b.Raw = jsonx.Compact(raw)
	}
	if err != nil {
		return model.Block{}, fmt.Errorf("%s block: %w", typ, err)
	}
	return b, nil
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
		t.Name, _ = jsonx.String(m["name"])
		if typ == "" || typ == "custom" {
			t.Description, _ = jsonx.String(m["description"])
			if !jsonx.Absent(m["input_schema"]) {
				t.Schema = jsonx.Compact(m["input_schema"])
			}
		} else {
			// A tool the provider runs: its definition means nothing to
			// another provider, so it is kept whole.
			t.Type = typ
			t.Raw = jsonx.Compact(item)
		}
		out = append(out, t)
	}
	return out, nil
}

func fail(format string, args ...any) error {
	return fmt.Errorf("anthropic: "+format, args...)
}
