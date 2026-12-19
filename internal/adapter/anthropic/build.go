package anthropic

import (
	"errors"

	"github.com/solasamuel/llmtap/internal/model"
)

// BuildRequest is not implemented yet.
func (Adapter) BuildRequest(model.Case, model.Override) ([]byte, error) {
	return nil, errors.New("anthropic: BuildRequest is not implemented")
}
