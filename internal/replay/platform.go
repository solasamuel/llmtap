package replay

import (
	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/platform"
)

// NeedsModelMap reports whether a case was captured through a platform
// whose model ids are not the Claude API's: Bedrock's carry a vendor
// prefix, Vertex's older ones a date after an @, and Foundry's are
// deployment names the user chose. Such a case is replayed against the
// Claude API, which needs to be told which model it meant.
func NeedsModelMap(c model.Case) bool {
	switch c.Canonical.Platform {
	case platform.Bedrock, platform.Vertex, platform.Foundry:
		return true
	}
	return false
}

// MapModel returns the case as the Claude API would have been sent it:
// the same request, naming the model to. The case it is given is left
// alone.
func MapModel(c model.Case, to string) (model.Case, error) {
	top, err := jsonx.Object(c.Request)
	if err != nil {
		return c, err
	}
	if top["model"], err = jsonx.Marshal(to); err != nil {
		return c, err
	}
	if c.Request, err = jsonx.Marshal(top); err != nil {
		return c, err
	}
	c.Model = to
	return c, nil
}

// MapModels applies a run's model mapping to the cases it was made for,
// so that a resumed run and a report see the cases as the run sent them.
func MapModels(cases []model.Case, mapping map[string]string) []model.Case {
	if len(mapping) == 0 {
		return cases
	}
	out := make([]model.Case, len(cases))
	for i, c := range cases {
		out[i] = c
		if to, ok := mapping[c.Model]; ok && NeedsModelMap(c) {
			if mapped, err := MapModel(c, to); err == nil {
				out[i] = mapped
			}
		}
	}
	return out
}
