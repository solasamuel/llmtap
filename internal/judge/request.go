package judge

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/solasamuel/llmtap/internal/jsonx"
)

// verdictSchema is the shape of the judge's answer. It uses only what
// both providers' structured output accepts: no numeric bounds, which are
// checked here instead (see Parse).
const verdictSchema = `{"type":"object","properties":{"outcome":{"type":"string","enum":["equivalent","improved","regressed"]},"score":{"type":"number"},"reason":{"type":"string"}},"required":["outcome","score","reason"],"additionalProperties":false}`

// maxTokens bounds a judge reply. A verdict is short; the room is for a
// model that thinks before it answers.
const maxTokens = 4096

// Request is a judge call ready to send.
type Request struct {
	Endpoint string
	Body     []byte
}

// BuildRequest writes the provider request that asks a model for a
// verdict on a rendered prompt.
//
// The answer's shape is asked for through the provider's structured
// output. Nothing forces a tool call and nothing prefills the answer:
// current Claude models reject both. Sampling parameters are left out for
// Claude for the same reason; for OpenAI, pinTemperature sends
// temperature 0, which makes a judge repeat itself where the model
// accepts it.
func BuildRequest(m Model, prompt string, pinTemperature bool) (Request, error) {
	messages := []any{map[string]any{"role": "user", "content": prompt}}
	var endpoint string
	var body map[string]any
	switch m.Provider {
	case "anthropic":
		endpoint = "/v1/messages"
		config := map[string]any{"format": map[string]any{"type": "json_schema", "schema": json.RawMessage(verdictSchema)}}
		// Low effort is enough to compare two texts, and it is what keeps
		// a judge cheap. Only the default judges are known to accept the
		// setting, so only they are sent it.
		if slices.ContainsFunc(defaults, func(d Model) bool { return SameModel(d.Name, m.Name) }) {
			config["effort"] = "low"
		}
		body = map[string]any{"model": m.Name, "max_tokens": maxTokens, "messages": messages, "output_config": config}
	case "openai":
		endpoint = "/v1/chat/completions"
		body = map[string]any{"messages": messages, "response_format": map[string]any{
			"type": "json_schema", "json_schema": map[string]any{"name": "verdict", "strict": true, "schema": json.RawMessage(verdictSchema)}}}
		// A judge on a route may name no model: a single-model server
		// answers with the one it has loaded.
		if m.Name != "" || m.Route == "" {
			body["model"] = m.Name
		}
		if pinTemperature {
			body["temperature"] = 0
		}
	default:
		return Request{}, fmt.Errorf("judge: no request shape for provider %q", m.Provider)
	}
	b, err := jsonx.Marshal(body)
	if err != nil {
		return Request{}, err
	}
	return Request{Endpoint: endpoint, Body: b}, nil
}
