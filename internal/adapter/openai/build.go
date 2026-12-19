package openai

import (
	"encoding/json"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
)

// BuildRequest rebuilds the Chat Completions request of a captured case,
// changing only what the override names. It edits the raw request, not the
// canonical view, so every field llmtap does not model is carried over as
// it was. The result is never a streaming request.
//
// The system prompt is the run of system and developer messages that opens
// the conversation. System messages later in the conversation are part of
// the conversation and are never changed.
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
	delete(top, "stream_options") // only valid on a streaming request

	if o.Model != nil {
		if top["model"], err = jsonx.Marshal(*o.Model); err != nil {
			return nil, fail("model: %w", err)
		}
	}
	if o.Prompt != nil || len(o.PromptPatch) > 0 {
		msgs, err := jsonx.Array(top["messages"])
		if err != nil {
			return nil, fail("captured request: messages: %w", err)
		}
		if o.Prompt != nil {
			msgs, err = replaceSystem(msgs, *o.Prompt)
		} else {
			err = patchSystem(msgs, o.PromptPatch)
		}
		if err != nil {
			return nil, err
		}
		if top["messages"], err = jsonx.Marshal(msgs); err != nil {
			return nil, fail("messages: %w", err)
		}
	}
	if err := adapter.MergeParams(top, o.Params); err != nil {
		return nil, fail("%w", err)
	}
	return jsonx.Marshal(top)
}

// systemRun returns the messages that open the conversation with a system
// or developer role, decoded, and the role of the first.
func systemRun(msgs []json.RawMessage) (run []map[string]json.RawMessage, firstRole string, err error) {
	for i, raw := range msgs {
		m, err := jsonx.Object(raw)
		if err != nil {
			return nil, "", fail("captured request: message %d: %w", i, err)
		}
		role, _ := jsonx.String(m["role"])
		if role != "system" && role != "developer" {
			break
		}
		if firstRole == "" {
			firstRole = role
		}
		run = append(run, m)
	}
	return run, firstRole, nil
}

// replaceSystem swaps the opening system messages for one message holding
// the prompt, in the role the first of them had. An empty prompt removes
// them and adds nothing.
func replaceSystem(msgs []json.RawMessage, prompt string) ([]json.RawMessage, error) {
	run, role, err := systemRun(msgs)
	if err != nil {
		return nil, err
	}
	rest := msgs[len(run):]
	if prompt == "" {
		return append([]json.RawMessage{}, rest...), nil
	}
	if role == "" {
		role = "system"
	}
	msg, err := jsonx.Marshal(map[string]string{"role": role, "content": prompt})
	if err != nil {
		return nil, fail("prompt: %w", err)
	}
	return append([]json.RawMessage{msg}, rest...), nil
}

// patchSystem edits the text of the opening system messages in place.
// Roles, names and non-text parts stay as they were.
func patchSystem(msgs []json.RawMessage, patches []model.Patch) error {
	run, _, err := systemRun(msgs)
	if err != nil {
		return err
	}
	// Each text is either a message's string content (part < 0) or the
	// text of one part of its content list.
	type place struct{ msg, part int }
	var texts []string
	var at []place
	parts := make([][]json.RawMessage, len(run))
	for i, m := range run {
		switch jsonx.Kind(m["content"]) {
		case '"':
			s, err := jsonx.String(m["content"])
			if err != nil {
				return fail("captured request: message %d: %w", i, err)
			}
			texts, at = append(texts, s), append(at, place{i, -1})
		case '[':
			if parts[i], err = jsonx.Array(m["content"]); err != nil {
				return fail("captured request: message %d: %w", i, err)
			}
			for j, raw := range parts[i] {
				p, err := jsonx.Object(raw)
				if err != nil {
					continue
				}
				if typ, _ := jsonx.String(p["type"]); typ != "text" {
					continue
				}
				s, err := jsonx.String(p["text"])
				if err != nil {
					continue
				}
				texts, at = append(texts, s), append(at, place{i, j})
			}
		}
	}
	out, err := model.ApplyPatches(texts, patches)
	if err != nil {
		return err
	}
	changed := make([]bool, len(run))
	for k, pl := range at {
		if out[k] == texts[k] {
			continue // untouched text keeps its exact bytes
		}
		text, err := jsonx.Marshal(out[k])
		if err != nil {
			return fail("message %d: %w", pl.msg, err)
		}
		changed[pl.msg] = true
		if pl.part < 0 {
			run[pl.msg]["content"] = text
			continue
		}
		p, _ := jsonx.Object(parts[pl.msg][pl.part])
		p["text"] = text
		if parts[pl.msg][pl.part], err = jsonx.Marshal(p); err != nil {
			return fail("message %d: %w", pl.msg, err)
		}
		if run[pl.msg]["content"], err = jsonx.Marshal(parts[pl.msg]); err != nil {
			return fail("message %d: %w", pl.msg, err)
		}
	}
	for i, m := range run {
		if !changed[i] {
			continue
		}
		if msgs[i], err = jsonx.Marshal(m); err != nil {
			return fail("message %d: %w", i, err)
		}
	}
	return nil
}
