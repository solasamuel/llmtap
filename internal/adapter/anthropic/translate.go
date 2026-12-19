package anthropic

import (
	"encoding/json"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
)

// Portable picks out the parameters every provider has.
func (Adapter) Portable(params map[string]json.RawMessage) (adapter.Portable, []string) {
	var p adapter.Portable
	var rest []string
	for name, v := range params {
		if jsonx.Absent(v) {
			continue
		}
		switch name {
		case "max_tokens":
			p.MaxTokens = v
		case "temperature":
			p.Temperature = v
		case "top_p":
			p.TopP = v
		case "stop_sequences":
			if json.Unmarshal(v, &p.Stop) != nil {
				rest = append(rest, name)
			}
		default:
			rest = append(rest, name)
		}
	}
	return p, rest
}

// Translate builds a Messages API request for a case captured elsewhere.
func (Adapter) Translate(p adapter.Portable) ([]byte, error) {
	top := map[string]json.RawMessage{"stream": json.RawMessage("false")}
	set := func(name string, v any) error {
		raw, err := jsonx.Marshal(v)
		if err != nil {
			return fail("%s: %w", name, err)
		}
		top[name] = raw
		return nil
	}
	msgs := make([]map[string]any, len(p.Messages))
	for i, m := range p.Messages {
		msgs[i] = map[string]any{"role": m.Role, "content": textContent(m.Content)}
	}
	if err := set("model", p.Model); err != nil {
		return nil, err
	}
	if err := set("messages", msgs); err != nil {
		return nil, err
	}
	if p.System != "" {
		if err := set("system", p.System); err != nil {
			return nil, err
		}
	}
	if len(p.Stop) > 0 {
		if err := set("stop_sequences", p.Stop); err != nil {
			return nil, err
		}
	}
	for name, v := range map[string]json.RawMessage{"max_tokens": p.MaxTokens, "temperature": p.Temperature, "top_p": p.TopP} {
		if v != nil {
			top[name] = v
		}
	}
	if err := adapter.MergeParams(top, p.Extra); err != nil {
		return nil, fail("%w", err)
	}
	if jsonx.Absent(top["max_tokens"]) {
		return nil, adapter.Untranslatable("no max_tokens, which the Messages API requires; set max_tokens with a parameter override")
	}
	return jsonx.Marshal(top)
}

// textContent is the simplest content value for text blocks: a string for
// one block, a list of text blocks otherwise.
func textContent(blocks []model.Block) any {
	if len(blocks) == 1 {
		return blocks[0].Text
	}
	out := make([]map[string]string, len(blocks))
	for i, b := range blocks {
		out[i] = map[string]string{"type": "text", "text": b.Text}
	}
	return out
}
