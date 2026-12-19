package anthropic

import (
	"errors"

	"github.com/solasamuel/llmtap/internal/model"
)

// Hosts lists the provider's own API hosts.
func (Adapter) Hosts() []string { return []string{"api.anthropic.com"} }

// Normalise wraps the pair in a case. The canonical view arrives with the
// provider's normalisation feature.
func (a Adapter) Normalise(req, resp []byte) (model.Case, error) {
	return model.Case{Provider: a.Name(), Request: req, Response: resp}, nil
}

// ParseResponse is not implemented yet.
func (Adapter) ParseResponse([]byte) (model.Output, model.Usage, error) {
	return model.Output{}, model.Usage{}, errors.New("anthropic: ParseResponse is not implemented")
}
