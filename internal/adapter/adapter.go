// Package adapter is the seam between provider wire formats and the rest of
// llmtap. Everything downstream of an adapter works on one shape, whichever
// provider produced it.
package adapter

import (
	"encoding/json"

	"github.com/solasamuel/llmtap/internal/sse"
)

// Adapter handles one provider API. Normalisation and request building for
// replay join this interface with epic E3.
type Adapter interface {
	// Name identifies the provider in stored cases, e.g. "anthropic".
	Name() string
	// Match reports whether a request is a generation call this adapter
	// understands. Detection is by method and path, not host, so gateways
	// and compatible servers work.
	Match(method, path string) bool
	// ReassembleStream turns the provider's event stream into the response
	// a non-streaming call would have returned.
	ReassembleStream(events []sse.Event) (json.RawMessage, error)
}

// Registry is an ordered list of adapters; the first match wins.
type Registry []Adapter

// Find returns the adapter for a request, if any.
func (r Registry) Find(method, path string) (Adapter, bool) {
	for _, a := range r {
		if a.Match(method, path) {
			return a, true
		}
	}
	return nil, false
}
