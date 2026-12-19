// Package replay re-issues captured requests with one thing changed. It
// works on canonical types and never branches on the provider.
package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/store"
)

// ParseParam reads a --param flag, name=value. The value is JSON, so
// temperature=0 is a number, stop=["x"] a list and top_k=null removes the
// parameter. A value that is not JSON is taken as a string, so
// service_tier=auto needs no quoting.
func ParseParam(s string) (name string, value any, err error) {
	name, raw, ok := strings.Cut(s, "=")
	name, raw = strings.TrimSpace(name), strings.TrimSpace(raw)
	switch {
	case !ok || name == "":
		return "", nil, fmt.Errorf("%q is not name=value", s)
	case raw == "":
		return "", nil, fmt.Errorf("%q has no value; write %s=null to remove the parameter or %s=\"\" for an empty string", s, name, name)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber() // 0.10 stays 0.10
	if err := dec.Decode(&value); err != nil || dec.More() {
		return name, raw, nil //nolint:nilerr // what is not JSON is the text it is, not an error
	}
	return name, value, nil
}

// ParsePatch reads a --prompt-patch flag, old=>new. Everything before the
// first "=>" is the text to find, spaces included; the rest replaces it.
func ParsePatch(s string) (model.Patch, error) {
	find, replace, ok := strings.Cut(s, "=>")
	if !ok || find == "" {
		return model.Patch{}, fmt.Errorf("%q is not 'old=>new'", s)
	}
	return model.Patch{Find: find, Replace: replace}, nil
}

// Flags are the override flags of `llmtap replay` as the user gave them.
type Flags struct {
	Prompt  *string  // contents of the --prompt file; nil when not given
	Patches []string // --prompt-patch, each old=>new
	Model   string
	Params  []string // --param, each name=value
	// TemperatureZero sets temperature to 0 unless a --param names
	// temperature, in which case the user's choice stands.
	TemperatureZero bool
}

// BuildOverride combines the flags into one validated Override.
func BuildOverride(f Flags) (model.Override, error) {
	o := model.Override{Prompt: f.Prompt}
	if f.Model != "" {
		o.Model = &f.Model
	}
	for _, p := range f.Patches {
		patch, err := ParsePatch(p)
		if err != nil {
			return model.Override{}, fmt.Errorf("--prompt-patch: %w", err)
		}
		o.PromptPatch = append(o.PromptPatch, patch)
	}
	for _, p := range f.Params {
		name, value, err := ParseParam(p)
		if err != nil {
			return model.Override{}, fmt.Errorf("--param: %w", err)
		}
		if _, twice := o.Params[name]; twice {
			return model.Override{}, fmt.Errorf("--param: %s is set more than once", name)
		}
		if o.Params == nil {
			o.Params = map[string]any{}
		}
		o.Params[name] = value
	}
	if f.TemperatureZero {
		if _, chosen := o.Params["temperature"]; !chosen {
			if o.Params == nil {
				o.Params = map[string]any{}
			}
			o.Params["temperature"] = json.Number("0")
		}
	}
	if err := o.Validate(); err != nil {
		return model.Override{}, err
	}
	return o, nil
}

// Selection says which cases a replay runs.
type Selection struct {
	// Filter narrows the store. Its Limit is applied last, after sampling.
	Filter store.Filter
	// Sample picks this many of the filtered cases at random; 0 takes all.
	Sample int
	// Seed makes the sample repeatable: the same seed over the same cases
	// picks the same ones.
	Seed uint64
}

// Select returns the cases a selection names, ordered by id.
func Select(ctx context.Context, g *store.Golden, s Selection) ([]model.Case, error) {
	if s.Sample < 0 {
		return nil, errors.New("the sample size cannot be negative")
	}
	f := s.Filter
	limit := f.Limit
	if s.Sample > 0 {
		f.Limit = 0 // sample from everything the filter matches
	}
	cases, err := g.Cases(ctx, f)
	if err != nil {
		return nil, err
	}
	if s.Sample > 0 && s.Sample < len(cases) {
		keep := Sample(idsOf(cases), s.Sample, s.Seed)
		picked := make([]model.Case, 0, len(keep))
		for _, c := range cases {
			if _, ok := slices.BinarySearch(keep, c.ID); ok {
				picked = append(picked, c)
			}
		}
		cases = picked
	}
	if s.Sample > 0 && limit > 0 && limit < len(cases) {
		cases = cases[:limit]
	}
	return cases, nil
}

func idsOf(cases []model.Case) []int64 {
	out := make([]int64, len(cases))
	for i, c := range cases {
		out[i] = c.ID
	}
	return out
}

// Sample picks n of ids with a generator seeded by seed, and returns them
// sorted. With n of 0, or at least len(ids), it returns all of them. The
// choice depends only on ids, n and seed: it is a partial Fisher–Yates
// shuffle over a PCG stream, both of which are fixed by specification, so a
// seed means the same thing in every release.
func Sample(ids []int64, n int, seed uint64) []int64 {
	out := slices.Clone(ids)
	slices.Sort(out)
	if n <= 0 || n >= len(out) {
		return out
	}
	r := rand.New(rand.NewPCG(seed, 0x6c6c6d746170)) // the second word is "llmtap"
	for i := range n {
		j := i + int(r.Uint64N(uint64(len(out)-i)))
		out[i], out[j] = out[j], out[i]
	}
	out = out[:n]
	slices.Sort(out)
	return out
}

// AmbiguousPromptError reports a --prompt that would replace more than one
// distinct system prompt.
type AmbiguousPromptError struct {
	Prompts []store.Prompt // most cases first
}

func (e *AmbiguousPromptError) Error() string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "--prompt would replace %d different system prompts in the selected cases:\n", len(e.Prompts))
	for _, p := range e.Prompts {
		preview := fmt.Sprintf("%q", p.Preview)
		if p.Fingerprint == model.NoPrompt {
			preview = "(no system prompt)"
		}
		fmt.Fprintf(&b, "  %-12s  %d cases  %s\n", p.Fingerprint, p.Cases, preview)
	}
	b.WriteString("choose one with --prompt-id FINGERPRINT, or use --prompt-patch 'old=>new' to edit each prompt in place")
	return b.String()
}

// CheckPromptTarget refuses to replace the system prompt of cases that do
// not all share one: writing a single file over different prompts would
// make most of them regress for a reason that has nothing to do with the
// change under test. A prompt patch edits each prompt in place and is
// always allowed.
func CheckPromptTarget(cases []model.Case, o model.Override) error {
	if o.Prompt == nil {
		return nil
	}
	byFP := map[string]*store.Prompt{}
	for _, c := range cases {
		p := byFP[c.PromptFP]
		if p == nil {
			p = &store.Prompt{Fingerprint: c.PromptFP, Preview: store.Preview(c.Canonical.SystemText(), 60)}
			byFP[c.PromptFP] = p
		}
		p.Cases++
	}
	if len(byFP) <= 1 {
		return nil
	}
	e := &AmbiguousPromptError{}
	for _, p := range byFP {
		e.Prompts = append(e.Prompts, *p)
	}
	sort.Slice(e.Prompts, func(i, j int) bool {
		if e.Prompts[i].Cases != e.Prompts[j].Cases {
			return e.Prompts[i].Cases > e.Prompts[j].Cases
		}
		return e.Prompts[i].Fingerprint < e.Prompts[j].Fingerprint
	})
	return e
}
