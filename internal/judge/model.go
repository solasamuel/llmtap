package judge

import (
	"fmt"
	"slices"
	"strings"

	"github.com/solasamuel/llmtap/internal/model"
)

// Model names a judge: a provider and one of its models, or a configured
// route and, where the server behind it serves more than one, a model.
type Model struct {
	Provider string // adapter name: the wire format the judge speaks
	Name     string
	// Route is the configured route the judge is reached through, or ""
	// for the provider's own API. A route judge speaks Chat Completions,
	// and Name may be empty: a single-model server serves what it has.
	Route string
}

// routePrefix starts a judge on a route: route:NAME[/MODEL].
const routePrefix = "route:"

// String is the form ParseModel reads.
func (m Model) String() string {
	switch {
	case m.Route == "":
		return m.Provider + ":" + m.Name
	case m.Name == "":
		return routePrefix + m.Route
	}
	return routePrefix + m.Route + "/" + m.Name
}

// defaults are the judges llmtap picks from when none is configured, the
// cheapest first. The first that is not also generating the answers under
// test is used: a model marking its own work tends to like it.
var defaults = []Model{
	{Provider: "anthropic", Name: "claude-haiku-5-5"},
	{Provider: "anthropic", Name: "claude-sonnet-5-5"},
	{Provider: "anthropic", Name: "claude-opus-5-5"},
}

// DefaultModel picks the judge for a run whose answers come from the
// given models.
func DefaultModel(generation []string) Model {
	for _, m := range defaults {
		if !slices.ContainsFunc(generation, func(g string) bool { return SameModel(g, m.Name) }) {
			return m
		}
	}
	return defaults[0]
}

// SameModel reports whether two model ids name the same model. A release
// date on the end of one of them does not make it a different model.
func SameModel(a, b string) bool {
	return a != "" && undated(strings.ToLower(a)) == undated(strings.ToLower(b))
}

// undated strips a trailing "-YYYYMMDD".
func undated(name string) string {
	const suffix = len("-20060102")
	if len(name) <= suffix || name[len(name)-suffix] != '-' {
		return name
	}
	for _, c := range name[len(name)-suffix+1:] {
		if c < '0' || c > '9' {
			return name
		}
	}
	return name[:len(name)-suffix]
}

// ParseModel reads a --judge-model value: "provider:model", or a model id
// alone when its name says whose it is.
func ParseModel(s string) (Model, error) {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, routePrefix); ok {
		route, name, named := strings.Cut(rest, "/")
		switch {
		case !model.ValidRouteName(route):
			return Model{}, fmt.Errorf("judge model %q: %q is not the name of a route; write route:NAME or route:NAME/MODEL", s, route)
		case named && strings.TrimSpace(name) == "":
			return Model{}, fmt.Errorf("judge model %q names no model after the route; write route:%s to use what the server has loaded", s, route)
		}
		return Model{Provider: "openai", Name: strings.TrimSpace(name), Route: route}, nil
	}
	if provider, name, ok := strings.Cut(s, ":"); ok {
		provider, name = strings.ToLower(strings.TrimSpace(provider)), strings.TrimSpace(name)
		switch {
		case name == "":
			return Model{}, fmt.Errorf("judge model %q names no model", s)
		case provider != "anthropic" && provider != "openai":
			return Model{}, fmt.Errorf("judge model %q: provider %q is not anthropic or openai", s, provider)
		}
		return Model{Provider: provider, Name: name}, nil
	}
	lower := strings.ToLower(s)
	switch {
	case s == "":
		return Model{}, fmt.Errorf("the judge model is empty")
	case strings.HasPrefix(lower, "claude"):
		return Model{Provider: "anthropic", Name: s}, nil
	case strings.HasPrefix(lower, "gpt-"), strings.HasPrefix(lower, "chatgpt"),
		len(lower) > 1 && lower[0] == 'o' && lower[1] >= '0' && lower[1] <= '9':
		return Model{Provider: "openai", Name: s}, nil
	}
	return Model{}, fmt.Errorf("judge model %q: cannot tell which provider serves it; write anthropic:%s or openai:%s", s, s, s)
}
