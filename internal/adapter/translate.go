package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/solasamuel/llmtap/internal/model"
)

// Portable is the part of a case that every provider can express: a model,
// a system prompt, a conversation of text, and the generation parameters
// the providers have in common. It is what crosses from one provider to
// another in a cross-provider replay.
type Portable struct {
	Model    string
	System   string
	Messages []model.Message // user and assistant turns of text blocks only

	// Common parameters, as raw JSON so numbers keep their text. Nil means
	// the case did not set one.
	MaxTokens   json.RawMessage
	Temperature json.RawMessage
	TopP        json.RawMessage
	Stop        []string

	// Extra is the override's parameters, in the target provider's own
	// names. The target applies them last: a nil value removes a field.
	Extra map[string]any
}

// ErrUntranslatable reports a case that cannot be replayed on another
// provider because it uses something with no equivalent there. A replay
// skips such a case and says why; it is not a failure of the run.
var ErrUntranslatable = errors.New("cannot be replayed on another provider")

// UntranslatableError is ErrUntranslatable naming the feature in the way.
type UntranslatableError struct{ Feature string }

func (e *UntranslatableError) Error() string {
	return "cannot be replayed on another provider: it uses " + e.Feature
}
func (e *UntranslatableError) Is(target error) bool { return target == ErrUntranslatable }

// Untranslatable returns an ErrUntranslatable that names the feature.
func Untranslatable(feature string) error { return &UntranslatableError{Feature: feature} }

// Feature is the feature named by an Untranslatable error, or "".
func Feature(err error) string {
	var u *UntranslatableError
	if errors.As(err, &u) {
		return u.Feature
	}
	return ""
}

// Build returns the request that replays a case on the target provider.
//
// For the provider the case was captured from, that is the target's
// BuildRequest: the raw request with the override applied. For any other
// provider the case goes through its canonical view, which carries less,
// so Build first checks that nothing would be lost and returns an
// Untranslatable error if something would. A cross-provider replay must
// name a model, since the captured one does not exist on the target.
func (r Registry) Build(target string, c model.Case, o model.Override) ([]byte, error) {
	to, ok := r.ByName(target)
	if !ok {
		return nil, fmt.Errorf("no adapter named %q", target)
	}
	if c.Provider == target {
		return to.BuildRequest(c, o)
	}
	if err := o.Validate(); err != nil {
		return nil, fmt.Errorf("override: %w", err)
	}
	if o.Model == nil {
		return nil, fmt.Errorf("replaying a %s case on %s needs a model override: %q is not a %s model", c.Provider, target, c.Model, target)
	}
	from, ok := r.ByName(c.Provider)
	if !ok {
		return nil, fmt.Errorf("the case was captured from %q, which has no adapter", c.Provider)
	}

	conv := c.Canonical
	switch {
	case len(conv.ProviderFeatures) > 0:
		return nil, Untranslatable(conv.ProviderFeatures[0])
	case len(conv.Tools) > 0:
		return nil, Untranslatable("tools")
	case len(conv.ToolChoice) > 0:
		return nil, Untranslatable("tool_choice")
	}
	for _, m := range conv.Messages {
		switch m.Role {
		case model.RoleUser, model.RoleAssistant:
		case model.RoleSystem:
			return nil, Untranslatable("system message inside the conversation")
		default:
			return nil, Untranslatable(fmt.Sprintf("message role %q", m.Role))
		}
		if err := textOnly(m.Content); err != nil {
			return nil, err
		}
	}

	// A parameter the override removes is one the user has agreed to drop.
	params := make(map[string]json.RawMessage, len(c.Params))
	for k, v := range c.Params {
		if drop, named := o.Params[k]; !named || drop != nil {
			params[k] = v
		}
	}
	p, rest := from.Portable(params)
	if len(rest) > 0 {
		sort.Strings(rest)
		word := "parameter "
		if len(rest) > 1 {
			word = "parameters "
		}
		return nil, Untranslatable(word + strings.Join(rest, ", "))
	}

	p.Model, p.Messages, p.Extra = *o.Model, conv.Messages, o.Params
	if o.Prompt != nil {
		p.System = *o.Prompt
	} else {
		if err := textOnly(conv.System); err != nil {
			return nil, err
		}
		texts := make([]string, len(conv.System))
		for i, b := range conv.System {
			texts[i] = b.Text
		}
		texts, err := model.ApplyPatches(texts, o.PromptPatch)
		if err != nil {
			return nil, err
		}
		p.System = strings.Join(texts, "\n")
	}
	return to.Translate(p)
}

func textOnly(blocks []model.Block) error {
	for _, b := range blocks {
		if b.Type != model.BlockText {
			return Untranslatable(b.Type + " block")
		}
	}
	return nil
}
