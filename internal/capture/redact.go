package capture

import (
	"context"
	"errors"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

// Applier redacts a case. *redact.Engine is the implementation.
type Applier interface {
	Apply(model.Case) (redact.Redacted, error)
}

// Sink persists a case. It takes redact.Redacted and nothing else, so the
// only way to reach a sink is through redaction.
type Sink func(ctx context.Context, r redact.Redacted) error

// Redact returns the Handler that redacts a normalised exchange and hands
// the result to sink. It is the last step of the capture path and the only
// one that leads to storage.
//
// It fails closed: if redaction fails, nothing is stored and the failure
// is counted under the redact stage. Either way the exchange lets go of
// its raw bodies before the sink runs.
func Redact(engine Applier, sink Sink) Handler {
	return func(ctx context.Context, ex *Exchange) error {
		c := ex.Case
		ex.RequestBody, ex.ResponseBody, ex.Response, ex.Case = nil, nil, nil, nil
		if c == nil {
			return StageErr(StageRedact, errors.New("the exchange was not normalised"))
		}
		r, err := engine.Apply(*c)
		if err != nil {
			return StageErr(StageRedact, err)
		}
		err = sink(ctx, r)
		var skip *SkipError
		var stage *StageError
		switch {
		case err == nil, errors.Is(err, ErrDuplicate), errors.As(err, &skip), errors.As(err, &stage):
			return err
		default:
			return StageErr(StageStore, err)
		}
	}
}
