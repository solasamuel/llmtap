package replay

import (
	"maps"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/capability"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// claude is the provider the capability table describes.
const claude = "anthropic"

// Prepared is the request a case is replayed with.
type Prepared struct {
	Body []byte
	// Adapted lists what was rewritten so that the model would accept the
	// request. Issues are what it would still reject: a case with any is
	// not sent.
	Adapted []string
	Issues  []capability.Issue
	// Unpinned: a temperature of 0 was asked for where possible, and the
	// model does not take one.
	Unpinned bool
}

// Prepare builds the request for a case under an override and fits it to
// the model it will be sent to. The pre-flight check and the executor
// both call it, so what is reported before a run is what the run does.
//
// A request is checked only when the override changes its model or its
// parameters. Sent as captured to the model it was captured from, it is
// what that model once accepted.
func Prepare(adapters adapter.Registry, caps func(string) capability.Caps, c model.Case, o model.Override, compat store.Compat) (Prepared, error) {
	var p Prepared
	checked := c.Provider == claude && caps != nil && (o.Model != nil || len(o.Params) > 0)
	var accepts capability.Caps
	if checked {
		accepts = caps(ReplayModel(c, o))
		if _, set := o.Params["temperature"]; set && compat.SoftTemperature && !accepts.Sampling {
			params := maps.Clone(o.Params)
			delete(params, "temperature")
			o.Params, p.Unpinned = params, true
		}
	}
	body, err := adapters.Build(c.Provider, c, o)
	if err != nil {
		return p, err
	}
	p.Body = body
	if !checked {
		return p, nil
	}
	if !compat.Adapt {
		p.Issues, err = capability.Check(accepts, body)
		return p, err
	}
	p.Body, p.Adapted, p.Issues, err = capability.Adapt(accepts, body)
	return p, err
}
