package judge

import (
	"fmt"
	"slices"
	"strings"
)

// Model names a judge: a provider and one of its models.
type Model struct {
	Provider string // adapter name
	Name     string
}

// String is the form ParseModel reads.
func (m Model) String() string { return m.Provider + ":" + m.Name }

// defaults are the judges llmtap picks from when none is configured, the
// cheapest first. The first that is not also generating the answers under
// test is used: a model marking its own work tends to like it.
var defaults = []Model{
	{"anthropic", "claude-haiku-5-5"},
	{"anthropic", "claude-sonnet-5-5"},
	{"anthropic", "claude-opus-5-5"},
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
	if provider, name, ok := strings.Cut(s, ":"); ok {
		provider, name = strings.ToLower(strings.TrimSpace(provider)), strings.TrimSpace(name)
		switch {
		case name == "":
			return Model{}, fmt.Errorf("judge model %q names no model", s)
		case provider != "anthropic" && provider != "openai":
			return Model{}, fmt.Errorf("judge model %q: provider %q is not anthropic or openai", s, provider)
		}
		return Model{provider, name}, nil
	}
	lower := strings.ToLower(s)
	switch {
	case s == "":
		return Model{}, fmt.Errorf("the judge model is empty")
	case strings.HasPrefix(lower, "claude"):
		return Model{"anthropic", s}, nil
	case strings.HasPrefix(lower, "gpt-"), strings.HasPrefix(lower, "chatgpt"),
		len(lower) > 1 && lower[0] == 'o' && lower[1] >= '0' && lower[1] <= '9':
		return Model{"openai", s}, nil
	}
	return Model{}, fmt.Errorf("judge model %q: cannot tell which provider serves it; write anthropic:%s or openai:%s", s, s, s)
}
