package openai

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
		case "max_completion_tokens":
			p.MaxTokens = v
		case "max_tokens": // the older name; the newer one wins if both are set
			if jsonx.Absent(params["max_completion_tokens"]) {
				p.MaxTokens = v
			}
		case "temperature":
			p.Temperature = v
		case "top_p":
			p.TopP = v
		case "stop":
			if s, err := jsonx.String(v); err == nil {
				p.Stop = []string{s}
			} else if json.Unmarshal(v, &p.Stop) != nil {
				rest = append(rest, name)
			}
		default:
			rest = append(rest, name)
		}
	}
	return p, rest
}

// Translate builds a Chat Completions request for a case captured
// elsewhere. The token cap goes out as max_completion_tokens, the current
// name; a compatible server that only knows max_tokens needs a parameter
// override that sets max_tokens and removes max_completion_tokens.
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
	msgs := make([]map[string]any, 0, len(p.Messages)+1)
	if p.System != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": p.System})
	}
	for _, m := range p.Messages {
		msgs = append(msgs, map[string]any{"role": m.Role, "content": textContent(m.Content)})
	}
	if err := set("model", p.Model); err != nil {
		return nil, err
	}
	if err := set("messages", msgs); err != nil {
		return nil, err
	}
	if len(p.Stop) > 0 {
		if err := set("stop", p.Stop); err != nil {
			return nil, err
		}
	}
	for name, v := range map[string]json.RawMessage{"max_completion_tokens": p.MaxTokens, "temperature": p.Temperature, "top_p": p.TopP} {
		if v != nil {
			top[name] = v
		}
	}
	if err := adapter.MergeParams(top, p.Extra); err != nil {
		return nil, fail("%w", err)
	}
	return jsonx.Marshal(top)
}

// textContent is the simplest content value for text blocks: a string for
// one block, a list of text parts otherwise.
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
