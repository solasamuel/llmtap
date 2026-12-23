package capture

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/sse"
)

// Provider is the part of a provider adapter the capture path uses.
type Provider interface {
	// ReassembleStream rebuilds a non-streaming response from an event stream.
	ReassembleStream(events []sse.Event) (json.RawMessage, error)
	// Normalise turns a request and response into a case.
	Normalise(req, resp []byte) (model.Case, error)
}

// NewProcessor returns the Handler that prepares a raw exchange for storage:
// it decodes the response copy, reassembles a stream into the response a
// non-streaming call would have returned, checks both bodies are JSON,
// normalises the pair into a case, and passes the exchange to next with
// Response and Case filled in.
//
// providers is keyed by Exchange.Provider. maxDecoded bounds the decoded
// size of a compressed body, so a small malicious response cannot expand
// without limit.
func NewProcessor(providers map[string]Provider, next Handler, maxDecoded int64) Handler {
	return func(ctx context.Context, ex *Exchange) error {
		body, err := decodeBody(ex.ResponseBody, ex.ContentEncoding, maxDecoded)
		if err != nil {
			return Skip(SkipUndecodable)
		}
		if !json.Valid(ex.RequestBody) {
			return StageErr(StageDecode, errors.New("request body is not JSON"))
		}
		asm, ok := providers[ex.Provider]
		if !ok {
			return Skip(SkipUnsupported)
		}
		if ex.Stream {
			events, err := sse.Parse(bytes.NewReader(body))
			if err != nil {
				return StageErr(StageReassemble, err)
			}
			body, err = asm.ReassembleStream(events)
			switch {
			case errors.Is(err, sse.ErrIncomplete):
				return Skip(SkipIncomplete)
			case err != nil:
				return StageErr(StageReassemble, err)
			}
		}
		if !json.Valid(body) {
			return StageErr(StageDecode, errors.New("response body is not JSON"))
		}
		ex.Response = body

		c, err := asm.Normalise(ex.RequestBody, body)
		switch {
		case errors.Is(err, adapter.ErrUnsupported):
			return Skip(SkipUnsupported)
		case err != nil:
			return StageErr(StageNormalise, err)
		}
		c.Provider = ex.Provider
		c.Canonical.Platform = ex.Platform
		c.Endpoint = ex.Path
		if c.Route = ex.Route; c.Route == model.DefaultRoute {
			c.Route = ""
		}
		if ex.Private {
			c.Egress = model.EgressLocal
		}
		c.Agent = ex.Agent
		c.Headers = ex.Header
		c.Stream = ex.Stream
		c.CapturedAt = ex.StartedAt
		c.TTFBMs = ex.TTFB.Milliseconds()
		c.LatencyMs = ex.Latency.Milliseconds()
		ex.Case = &c
		return next(ctx, ex)
	}
}

// Identify says which model a route's server was serving when it sent a
// reply carrying the given model and build, or nil when that is not
// known. It may ask the server, so it is only ever called from a capture
// worker.
type Identify func(ctx context.Context, route, replyModel, build string) *model.ServedModel

// Served returns the Handler that records, with each normalised case,
// the identity of the model that answered. It runs in the capture
// worker, after the client has its response.
func Served(identify Identify, next Handler) Handler {
	if identify == nil {
		return next
	}
	return func(ctx context.Context, ex *Exchange) error {
		if ex.Case != nil {
			var reply struct {
				Model string `json:"model"`
				Build string `json:"system_fingerprint"`
			}
			_ = json.Unmarshal(ex.Response, &reply) // fields of another type are simply not seen
			ex.Case.ServedModel = identify(ctx, ex.Route, reply.Model, reply.Build)
		}
		return next(ctx, ex)
	}
}

// decodeBody undoes the response's Content-Encoding on the captured copy.
// The proxy narrows Accept-Encoding so that an upstream honouring it only
// ever sends gzip or identity; anything else cannot be read and is skipped.
func decodeBody(body []byte, encoding string, maxDecoded int64) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return body, nil
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		defer func() { _ = zr.Close() }()
		out, err := io.ReadAll(io.LimitReader(zr, maxDecoded+1))
		if err != nil {
			return nil, err
		}
		if int64(len(out)) > maxDecoded {
			return nil, errors.New("decoded body exceeds the limit")
		}
		return out, nil
	default:
		return nil, errors.New("unsupported content encoding")
	}
}
