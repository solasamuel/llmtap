package capture

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/solasamuel/llmtap/internal/sse"
)

// Assembler rebuilds a non-streaming response from a provider's event stream.
type Assembler interface {
	ReassembleStream(events []sse.Event) (json.RawMessage, error)
}

// NewProcessor returns the Handler that prepares a raw exchange for storage:
// it decodes the response copy, reassembles a stream into the response a
// non-streaming call would have returned, checks both bodies are JSON, and
// passes the exchange to next with Response filled in.
//
// assemblers is keyed by Exchange.Provider. maxDecoded bounds the decoded
// size of a compressed body, so a small malicious response cannot expand
// without limit.
func NewProcessor(assemblers map[string]Assembler, next Handler, maxDecoded int64) Handler {
	return func(ctx context.Context, ex *Exchange) error {
		body, err := decodeBody(ex.ResponseBody, ex.ContentEncoding, maxDecoded)
		if err != nil {
			return Skip(SkipUndecodable)
		}
		if !json.Valid(ex.RequestBody) {
			return StageErr(StageDecode, errors.New("request body is not JSON"))
		}
		if ex.Stream {
			asm, ok := assemblers[ex.Provider]
			if !ok {
				return Skip(SkipUnsupported)
			}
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
