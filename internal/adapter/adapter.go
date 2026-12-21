// Package adapter is the seam between provider wire formats and the rest of
// llmtap. Everything downstream of an adapter works on one shape, whichever
// provider produced it.
package adapter

import (
	"encoding/json"
	"errors"
	"net"
	"strings"

	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/sse"
)

// Adapter handles one provider API.
type Adapter interface {
	// Name identifies the provider in stored cases, e.g. "anthropic".
	Name() string
	// Hosts lists the provider's own API hosts. It is only a tiebreak for
	// Detect; an adapter matches its paths on any host.
	Hosts() []string
	// Match reports whether a request is a generation call this adapter
	// understands. Detection is by method and path, not host, so gateways
	// and compatible servers work.
	Match(method, path string) bool

	// ReassembleStream turns the provider's event stream into the response
	// a non-streaming call would have returned.
	ReassembleStream(events []sse.Event) (json.RawMessage, error)
	// Normalise turns a request and its non-streaming-shaped response into
	// a case. It returns an Unsupported error for a request it recognises
	// but cannot represent.
	Normalise(req, resp []byte) (model.Case, error)

	// BuildRequest rebuilds the provider request of a case captured from
	// this provider, changing only what the override names. The result is
	// never a streaming request.
	BuildRequest(c model.Case, o model.Override) ([]byte, error)
	// ParseResponse reads a non-streaming response.
	ParseResponse(resp []byte) (model.Output, model.Usage, error)

	// Portable picks out, from the parameters of a case captured from this
	// provider, the ones every provider has, and names the rest.
	Portable(params map[string]json.RawMessage) (p Portable, notPortable []string)
	// Translate builds this provider's request for a case captured from
	// another provider. Registry.Build is the way in: it checks that the
	// case can be translated at all.
	Translate(p Portable) ([]byte, error)
}

// ErrUnsupported reports an endpoint no adapter handles, or a request an
// adapter recognises but cannot represent. On the record path it becomes a
// counted skip and never an error to the client.
var ErrUnsupported = errors.New("unsupported")

// UnsupportedError is ErrUnsupported with the reason.
type UnsupportedError struct{ Reason string }

func (e *UnsupportedError) Error() string        { return "unsupported: " + e.Reason }
func (e *UnsupportedError) Is(target error) bool { return target == ErrUnsupported }

// Unsupported returns an ErrUnsupported that says why.
func Unsupported(reason string) error { return &UnsupportedError{Reason: reason} }

// Reason is the reason carried by an Unsupported error, or "".
func Reason(err error) string {
	var u *UnsupportedError
	if errors.As(err, &u) {
		return u.Reason
	}
	return ""
}

// Registry is an ordered list of adapters.
type Registry []Adapter

// Detect returns the adapter for a request, or ErrUnsupported. Method and
// path decide. If more than one adapter understands the path, the one that
// lists host as its own wins, and failing that the first registered.
func (r Registry) Detect(method, path, host string) (Adapter, error) {
	var first Adapter
	host = hostname(host)
	for _, a := range r {
		if !a.Match(method, path) {
			continue
		}
		if first == nil {
			first = a
		}
		for _, h := range a.Hosts() {
			if host != "" && strings.EqualFold(h, host) {
				return a, nil
			}
		}
	}
	if first == nil {
		return nil, Unsupported("no adapter for " + method + " " + path)
	}
	return first, nil
}

// ByName returns the adapter with the given name.
func (r Registry) ByName(name string) (Adapter, bool) {
	for _, a := range r {
		if a.Name() == name {
			return a, true
		}
	}
	return nil, false
}

// hostname drops the port from a host, if it has one.
func hostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}
