package judge

import (
	"context"
	"errors"
	"fmt"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/provider"
)

// Status of a Result. The values are the run store's.
const (
	StatusOK    = "ok"
	StatusError = "judge_error" // no verdict could be had; this is not a verdict
)

// Where a verdict came from. The values are the run store's.
const (
	SourceJudge      = "judge"
	SourceIdentical  = "identical"
	SourceStructural = "structural"
)

// maxReplies is how many replies one verdict may take: the first, and two
// more if what came back was not a verdict.
const maxReplies = 3

// Result is the outcome of comparing one pair of outputs.
type Result struct {
	Status string
	Verdict
	Source string
	// Votes are the outcomes of the separate judge calls when more than
	// one was asked for, in the order they were made.
	Votes []string
	// Calls counts requests to the judge, including the ones whose reply
	// was not a verdict. They are all paid for.
	Calls int
	// CostUSD is what the calls cost. CostKnown is false when the judge
	// model has no price; the cost is then unknown, not zero.
	CostUSD   float64
	CostKnown bool
	Raw       string // the judge's last reply, as text
	Error     string // why there is no verdict, when Status is StatusError
}

// Judge asks a model for verdicts.
type Judge struct {
	Client   *provider.Client
	Adapters adapter.Registry
	Model    Model
	// Votes is how many verdicts to take on each pair; the majority
	// decides. Less than 2 means one.
	Votes int
	// PinTemperature sends temperature 0 to providers that take it.
	PinTemperature bool
	Limits         Limits
	Price          func(model string, u model.Usage) (float64, bool)
	// Target is where a judge on a route is sent, with the route's
	// credential or none. Nil: the provider's own API.
	Target *provider.Target
}

// Judge asks the model about one pair. It returns an error only when the
// context ends first: there is then neither a verdict nor a judge error,
// and the pair can be judged another time.
func (j *Judge) Judge(ctx context.Context, in Input) (Result, error) {
	return j.decide(ctx, Render(in, j.Limits))
}

// ask gets one verdict on a rendered prompt.
func (j *Judge) ask(ctx context.Context, prompt string) (res Result, err error) {
	res = Result{Status: StatusError, CostKnown: true}
	defer func() {
		if !res.CostKnown {
			res.CostUSD = 0 // a partial sum would read as the whole
		}
	}()
	req, err := BuildRequest(j.Model, prompt, j.PinTemperature)
	if err != nil {
		return res, err
	}
	ad, ok := j.Adapters.ByName(j.Model.Provider)
	if !ok {
		return res, fmt.Errorf("judge: no adapter for provider %q", j.Model.Provider)
	}
	var last error
	for res.Calls < maxReplies {
		res.Calls++
		resp, err := j.Client.Do(ctx, provider.Request{Provider: j.Model.Provider, Endpoint: req.Endpoint, Body: req.Body, Target: j.Target})
		if err != nil {
			var pe *provider.Error
			if ctx.Err() != nil || (errors.As(err, &pe) && pe.Kind == provider.KindCancelled) {
				return res, context.Cause(ctx)
			}
			// The client has already retried what might pass. What is
			// left will not change for being asked again.
			res.Error = "the judge request failed: " + err.Error()
			return res, nil
		}
		out, usage, err := ad.ParseResponse(resp.Body)
		if err != nil {
			last = fmt.Errorf("the reply is not a %s response: %w", j.Model.Provider, err)
			res.CostKnown = false // something answered; what it billed is not known
			continue
		}
		cost, known := 0.0, false
		if j.Price != nil {
			cost, known = j.Price(j.Model.Name, usage)
		}
		res.CostUSD += cost
		res.CostKnown = res.CostKnown && known
		res.Raw = out.Text()

		switch out.StopReason {
		case model.StopRefusal, model.StopContentFilter:
			res.Error = "the judge refused to answer"
			return res, nil
		case model.StopMaxTokens:
			res.Error = fmt.Sprintf("the judge's reply was cut short at %d tokens", maxTokens)
			return res, nil
		}
		v, err := Parse(res.Raw)
		if err != nil {
			last = err
			continue
		}
		res.Status, res.Verdict, res.Source = StatusOK, v, SourceJudge
		return res, nil
	}
	res.Error = fmt.Sprintf("no verdict in %d replies; the last: %v", res.Calls, last)
	return res, nil
}
