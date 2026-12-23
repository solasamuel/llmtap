package redact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/solasamuel/llmtap/internal/jsonx"
	"github.com/solasamuel/llmtap/internal/model"
)

// Normaliser derives the provider-neutral views of a case from its
// request and response. The adapter registry provides it.
type Normaliser func(provider string, req, resp []byte) (model.Case, error)

// Redacted is a case that has been through Engine.Apply. Its field is
// unexported and this package exports no way to set it, so code elsewhere
// cannot make one from a raw case; a store that accepts only Redacted
// therefore cannot be handed anything unredacted. The zero value holds an
// empty case.
type Redacted struct {
	c        model.Case
	findings Findings
}

// Case returns a copy of the redacted case.
func (r Redacted) Case() model.Case {
	c := r.c
	c.Request = bytes.Clone(c.Request)
	c.Response = bytes.Clone(c.Response)
	if c.Headers != nil {
		c.Headers = http.Header(c.Headers).Clone()
	}
	c.Tags = slices.Clone(c.Tags)
	if c.Params != nil {
		params := make(map[string]json.RawMessage, len(c.Params))
		for k, v := range c.Params {
			params[k] = bytes.Clone(v)
		}
		c.Params = params
	}
	return c
}

// Findings says what was redacted from the case, by rule.
func (r Redacted) Findings() Findings {
	out := Findings{}
	out.Add(r.findings)
	return out
}

// Apply redacts a captured case. It fails closed: on any error the result
// is the zero Redacted and the case must be dropped.
//
// The raw request and response are redacted, then the canonical view, the
// output and the parameters are derived again from the redacted bodies, so
// they cannot hold anything the bodies do not. The request hash is taken
// last, over the redacted request.
func (e *Engine) Apply(c model.Case) (Redacted, error) {
	if e.normalise == nil {
		return Redacted{}, errors.New("redact: the engine has no normaliser, so it cannot build a case")
	}
	found := Findings{}
	req, f, err := e.JSON(c.Request)
	if err != nil {
		return Redacted{}, errors.New("redact: the request is not valid JSON")
	}
	found.Add(f)
	resp, f, err := e.JSON(c.Response)
	if err != nil {
		return Redacted{}, errors.New("redact: the response is not valid JSON")
	}
	found.Add(f)

	// Errors from here on may quote the bodies, which are already redacted.
	derived, err := e.normalise(c.Provider, req, resp)
	if err != nil {
		return Redacted{}, fmt.Errorf("redact: the redacted exchange no longer normalises: %w", err)
	}
	out := c // capture metadata: id, time, provider, stream flag, timings, cost
	out.Request, out.Response = bytes.Clone(req), bytes.Clone(resp)
	out.Model, out.Params = derived.Model, derived.Params
	out.Canonical, out.Output = derived.Canonical, derived.Output
	// Like every derived field, the timings come from the redacted body.
	out.Timings = derived.Timings
	// Token counts are numbers, not captured text. They come from the
	// response; when it carries none, counts the case already has (an
	// exported case from before counts could be unknown) are kept.
	if !derived.Usage.Unknown || c.Usage.Unknown {
		out.Usage = derived.Usage
	}
	// Where the request was sent is not in its body, so deriving the view
	// again cannot recover it. It is a platform name, never captured text.
	out.Canonical.Platform = c.Canonical.Platform
	out.Endpoint, _ = e.text(c.Endpoint, found, maxDepth)

	out.Headers = nil
	for name, values := range e.headers.Filter(c.Headers) {
		for _, v := range values {
			v, _ = e.text(v, found, maxDepth)
			if out.Headers == nil {
				out.Headers = map[string][]string{}
			}
			out.Headers[name] = append(out.Headers[name], v)
		}
	}

	// What a server calls itself is text from outside like any other.
	if c.ServedModel != nil {
		served := *c.ServedModel
		served.ServedName, _ = e.text(served.ServedName, found, maxDepth)
		served.FileBase, _ = e.text(served.FileBase, found, maxDepth)
		served.Build, _ = e.text(served.Build, found, maxDepth)
		out.ServedModel = &served
	}

	// Tags are free text that a person may have typed into a fixture file.
	out.Tags = nil
	for _, tag := range c.Tags {
		tag, _ = e.text(tag, found, maxDepth)
		out.Tags = append(out.Tags, tag)
	}

	// An agent label is a label or it is nothing: one that is not, or
	// that a detector matches, is never stored.
	if out.Agent != "" {
		if !model.ValidAgent(out.Agent) {
			return Redacted{}, errors.New("redact: the agent is not a label of at most 64 letters, digits, '.', '_' and '-'; dropping the case")
		}
		if clean, _ := e.text(out.Agent, Findings{}, maxDepth); clean != out.Agent {
			return Redacted{}, errors.New("redact: the agent label matches a redaction rule; dropping the case")
		}
	}

	if out.RequestHash, err = requestHash(out.Provider, out.Endpoint, out.Agent, req); err != nil {
		return Redacted{}, fmt.Errorf("redact: request hash: %w", err)
	}
	if err := e.verify(out); err != nil {
		return Redacted{}, err
	}
	return Redacted{c: out, findings: found}, nil
}

// verify is the engine checking its own work. Everything derived after
// redaction is scanned once more as plain text; a match means a value got
// round the rules, and the case is refused rather than trusted. Key rules
// are not part of this check: they are about where a value sits in the
// provider's JSON, and the derived views have a different shape.
func (e *Engine) verify(c model.Case) error {
	view, err := jsonx.Marshal(struct {
		Model     string
		Endpoint  string
		Headers   map[string][]string
		Params    map[string]json.RawMessage
		Canonical model.Conversation
		Output    model.Output
		Tags      []string
	}{c.Model, c.Endpoint, c.Headers, c.Params, c.Canonical, c.Output, c.Tags})
	if err != nil {
		return fmt.Errorf("redact: the redacted case does not encode: %w", err)
	}
	left := Findings{}
	e.text(string(view), left, maxDepth) // maxDepth: scan as text, do not unpack
	if left.Total() > 0 {
		return fmt.Errorf("redact: the derived case still matches rules (%s); dropping it", left)
	}
	return nil
}

// requestHash identifies a request for deduplication: SHA-256 over the
// provider, the endpoint and the redacted request in a canonical encoding
// (sorted keys, no insignificant whitespace). Being computed after
// redaction, it says nothing about the values that were removed.
//
// The agent is part of it only when there is one, so the same request
// from two agents is two cases, and a hash computed before agents existed
// is the hash of the same request today.
func requestHash(provider, endpoint, agent string, redacted []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(redacted))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	canonical, err := jsonx.Marshal(v)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(provider))
	h.Write([]byte{0})
	h.Write([]byte(endpoint))
	h.Write([]byte{0})
	h.Write(canonical)
	if agent != "" {
		// Canonical JSON holds no NUL byte, so this cannot be confused
		// with the end of a request.
		h.Write([]byte{0})
		h.Write([]byte("agent"))
		h.Write([]byte{0})
		h.Write([]byte(agent))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
