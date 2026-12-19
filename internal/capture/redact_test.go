package capture

import (
	"context"
	"errors"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

// applier is a fake redaction engine. It cannot build a real Redacted
// value, which is the point of the type: only the zero value is available
// outside the redact package.
type applier struct {
	err  error
	seen []model.Case
}

func (a *applier) Apply(c model.Case) (redact.Redacted, error) {
	a.seen = append(a.seen, c)
	return redact.Redacted{}, a.err
}

func exchange() *Exchange {
	return &Exchange{
		Provider: "p", RequestBody: []byte(`{"raw":"request"}`), ResponseBody: []byte(`{"raw":"response"}`), Response: []byte(`{"raw":"response"}`),
		Case: &model.Case{Provider: "p", Model: "m", Request: []byte(`{"raw":"request"}`)},
	}
}

func TestRedactStageHandsTheRedactedCaseToTheSink(t *testing.T) {
	a := &applier{}
	saved := 0
	h := Redact(a, func(context.Context, redact.Redacted) error { saved++; return nil })
	ex := exchange()
	if err := h(context.Background(), ex); err != nil {
		t.Fatal(err)
	}
	if saved != 1 || len(a.seen) != 1 || a.seen[0].Model != "m" {
		t.Errorf("saved %d, engine saw %v", saved, a.seen)
	}
	// Once redacted, the raw copies are let go: nothing later in the
	// pipeline can reach an unredacted body.
	if ex.RequestBody != nil || ex.ResponseBody != nil || ex.Response != nil || ex.Case != nil {
		t.Errorf("the exchange still holds raw data: %+v", ex)
	}
}

// TC-061: when redaction fails nothing is stored and the failure is
// counted under the redact stage (AC4.3.3).
func TestRedactionFailureFailsClosed(t *testing.T) {
	saved := 0
	sink := func(context.Context, redact.Redacted) error { saved++; return nil }

	ex := exchange()
	err := Redact(&applier{err: errors.New("rule exploded")}, sink)(context.Background(), ex)
	if st, ok := stageOf(err); !ok || st != StageRedact || saved != 0 {
		t.Fatalf("err = %v, saved %d; want a redact-stage error and nothing saved", err, saved)
	}
	if ex.RequestBody != nil || ex.Case != nil {
		t.Error("raw data was kept after a failed redaction")
	}

	// An exchange that was never normalised has nothing that can be redacted.
	err = Redact(&applier{}, sink)(context.Background(), &Exchange{RequestBody: []byte(`{}`)})
	if st, ok := stageOf(err); !ok || st != StageRedact || saved != 0 {
		t.Fatalf("no case: err = %v, saved %d", err, saved)
	}

	// Through the pipeline, the counter moves.
	c := &Counters{}
	p := NewPipeline(4, 1, Redact(&applier{err: errors.New("rule exploded")}, sink), c, discardLog())
	p.TryEnqueue(exchange())
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := c.Snapshot(); s.Errors[StageRedact] != 1 || s.Captured != 0 || saved != 0 {
		t.Errorf("counters = %+v, saved %d", s, saved)
	}
}

func TestRedactStageClassifiesSinkResults(t *testing.T) {
	run := func(sinkErr error) error {
		return Redact(&applier{}, func(context.Context, redact.Redacted) error { return sinkErr })(context.Background(), exchange())
	}
	if err := run(ErrDuplicate); !errors.Is(err, ErrDuplicate) {
		t.Errorf("duplicate: err = %v", err)
	}
	if st, ok := stageOf(run(errors.New("disk full"))); !ok || st != StageStore {
		t.Errorf("store failure not counted under the store stage")
	}
	// A sink that classifies its own error is left alone.
	if st, ok := stageOf(run(StageErr(StageUnknown, errors.New("x")))); !ok || st != StageUnknown {
		t.Errorf("classified error was reclassified")
	}
	if r, ok := skipReason(run(Skip(SkipUnsupported))); !ok || r != SkipUnsupported {
		t.Errorf("skip was reclassified")
	}
}
