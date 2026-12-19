package anthropic

import (
	"encoding/json"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
)

// BuildRequest rebuilds the Messages API request of a captured case,
// changing only what the override names. It edits the raw request, not the
// canonical view, so every field llmtap does not model is carried over as
// it was. The result is never a streaming request.
func (a Adapter) BuildRequest(c model.Case, o model.Override) ([]byte, error) {
	if c.Provider != "" && c.Provider != a.Name() {
		return nil, fail("the case was captured from %s", c.Provider)
	}
	if err := o.Validate(); err != nil {
		return nil, fail("override: %w", err)
	}
	top, err := jsonx.Object(c.Request)
	if err != nil {
		return nil, fail("captured request: %w", err)
	}
	top["stream"] = json.RawMessage("false")

	if o.Model != nil {
		if top["model"], err = jsonx.Marshal(*o.Model); err != nil {
			return nil, fail("model: %w", err)
		}
	}
	switch {
	case o.Prompt != nil && *o.Prompt == "":
		delete(top, "system")
	case o.Prompt != nil:
		if top["system"], err = jsonx.Marshal(*o.Prompt); err != nil {
			return nil, fail("prompt: %w", err)
		}
	case len(o.PromptPatch) > 0:
		system, err := patchSystem(top["system"], o.PromptPatch)
		if err != nil {
			return nil, err
		}
		top["system"] = system
	}
	if err := adapter.MergeParams(top, o.Params); err != nil {
		return nil, fail("%w", err)
	}
	return jsonx.Marshal(top)
}

// patchSystem edits the text of a system prompt in place. In block form
// only the text of text blocks changes; cache control and anything else on
// a block stays.
func patchSystem(system json.RawMessage, patches []model.Patch) (json.RawMessage, error) {
	switch jsonx.Kind(system) {
	case '"':
		s, err := jsonx.String(system)
		if err != nil {
			return nil, fail("captured request: system: %w", err)
		}
		out, err := model.ApplyPatches([]string{s}, patches)
		if err != nil {
			return nil, err
		}
		return jsonx.Marshal(out[0])
	case '[':
		items, err := jsonx.Array(system)
		if err != nil {
			return nil, fail("captured request: system: %w", err)
		}
		blocks := make([]map[string]json.RawMessage, len(items))
		var texts []string
		var at []int // block index of each text
		for i, item := range items {
			if blocks[i], err = jsonx.Object(item); err != nil {
				return nil, fail("captured request: system block %d: %w", i, err)
			}
			if typ, _ := jsonx.String(blocks[i]["type"]); typ != "text" {
				continue
			}
			s, err := jsonx.String(blocks[i]["text"])
			if err != nil {
				return nil, fail("captured request: system block %d: %w", i, err)
			}
			texts, at = append(texts, s), append(at, i)
		}
		out, err := model.ApplyPatches(texts, patches)
		if err != nil {
			return nil, err
		}
		for j, i := range at {
			if out[j] == texts[j] {
				continue // untouched blocks keep their exact bytes
			}
			if blocks[i]["text"], err = jsonx.Marshal(out[j]); err != nil {
				return nil, fail("system block %d: %w", i, err)
			}
			if items[i], err = jsonx.Marshal(blocks[i]); err != nil {
				return nil, fail("system block %d: %w", i, err)
			}
		}
		return jsonx.Marshal(items)
	default: // no system prompt: nothing for a patch to find
		_, err := model.ApplyPatches(nil, patches)
		return nil, err
	}
}
