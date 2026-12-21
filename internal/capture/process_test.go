package capture

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/sse"
)

func gz(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// joiner is a fake provider: it joins event data and wraps the bodies in a
// case, or fails as scripted.
type joiner struct {
	err     error // from ReassembleStream
	normErr error // from Normalise
}

func (j joiner) Normalise(req, resp []byte) (model.Case, error) {
	if j.normErr != nil {
		return model.Case{}, j.normErr
	}
	return model.Case{Provider: "fake", Model: "m", Request: req, Response: resp}, nil
}

// one is the provider table most tests use: exchanges with no Provider set
// resolve to a well-behaved fake.
var one = map[string]Provider{"": joiner{}}

func (j joiner) ReassembleStream(events []sse.Event) (json.RawMessage, error) {
	if j.err != nil {
		return nil, j.err
	}
	var parts []string
	for _, ev := range events {
		parts = append(parts, ev.Data)
	}
	return json.Marshal(parts)
}

type sink struct{ got []*Exchange }

func (s *sink) save(_ context.Context, ex *Exchange) error { s.got = append(s.got, ex); return nil }

func process(t *testing.T, ex *Exchange, asm map[string]Provider) (*sink, error) {
	t.Helper()
	s := &sink{}
	err := NewProcessor(asm, s.save, 1<<20)(context.Background(), ex)
	return s, err
}

func skipReason(err error) (SkipReason, bool) {
	var s *SkipError
	if errors.As(err, &s) {
		return s.Reason, true
	}
	return 0, false
}

func stageOf(err error) (Stage, bool) {
	var s *StageError
	if errors.As(err, &s) {
		return s.Stage, true
	}
	return 0, false
}

func TestProcessPlainJSON(t *testing.T) {
	ex := &Exchange{RequestBody: []byte(`{"model":"m"}`), ResponseBody: []byte(`{"id":"msg"}`)}
	s, err := process(t, ex, one)
	if err != nil || len(s.got) != 1 || string(s.got[0].Response) != `{"id":"msg"}` {
		t.Fatalf("err %v, sink %v", err, s.got)
	}
}

// TC-027: the gzip copy is decoded for the capture path; the bytes that
// went to the client are left as they were (AC2.4.1).
func TestProcessDecodesGzipCopy(t *testing.T) {
	wire := gz(t, `{"id":"msg"}`)
	for _, enc := range []string{"gzip", "GZIP", "x-gzip", " gzip "} {
		ex := &Exchange{RequestBody: []byte(`{}`), ResponseBody: wire, ContentEncoding: enc}
		s, err := process(t, ex, one)
		if err != nil {
			t.Fatalf("%q: %v", enc, err)
		}
		if string(s.got[0].Response) != `{"id":"msg"}` {
			t.Errorf("%q: decoded response = %s", enc, s.got[0].Response)
		}
		if !bytes.Equal(ex.ResponseBody, wire) {
			t.Errorf("%q: the wire copy was modified", enc)
		}
	}
}

func TestProcessUndecodableEncodings(t *testing.T) {
	tests := map[string]*Exchange{
		"brotli":       {RequestBody: []byte(`{}`), ResponseBody: []byte("\x0b\x02\x80{}\x03"), ContentEncoding: "br"},
		"zstd":         {RequestBody: []byte(`{}`), ResponseBody: []byte("x"), ContentEncoding: "zstd"},
		"stacked":      {RequestBody: []byte(`{}`), ResponseBody: gz(t, "{}"), ContentEncoding: "gzip, br"},
		"corrupt gzip": {RequestBody: []byte(`{}`), ResponseBody: []byte("not gzip at all"), ContentEncoding: "gzip"},
		"truncated":    {RequestBody: []byte(`{}`), ResponseBody: gz(t, `{"a":"`+string(bytes.Repeat([]byte("x"), 4096))+`"}`)[:40], ContentEncoding: "gzip"},
		"gzip bomb":    {RequestBody: []byte(`{}`), ResponseBody: gz(t, string(bytes.Repeat([]byte(" "), 4<<20))), ContentEncoding: "gzip"},
	}
	for name, ex := range tests {
		t.Run(name, func(t *testing.T) {
			s, err := process(t, ex, one)
			if r, ok := skipReason(err); !ok || r != SkipUndecodable || len(s.got) != 0 {
				t.Fatalf("err = %v, saved %d; want skip undecodable and nothing saved", err, len(s.got))
			}
		})
	}
}

func TestProcessReassemblesStreams(t *testing.T) {
	asm := map[string]Provider{"anthropic": joiner{}}
	ex := &Exchange{Provider: "anthropic", Stream: true, RequestBody: []byte(`{"stream":true}`), ResponseBody: []byte("data: a\n\ndata: b\n\n")}
	s, err := process(t, ex, asm)
	if err != nil || string(s.got[0].Response) != `["a","b"]` {
		t.Fatalf("err %v, sink %v", err, s.got)
	}

	gzipped := &Exchange{Provider: "anthropic", Stream: true, RequestBody: []byte(`{}`), ResponseBody: gz(t, "data: z\n\n"), ContentEncoding: "gzip"}
	if s, err := process(t, gzipped, asm); err != nil || string(s.got[0].Response) != `["z"]` {
		t.Fatalf("gzip stream: err %v", err)
	}
}

// TC-031: a truncated or malformed stream is discarded and counted; a
// partial response never becomes a case (AC2.4.4).
func TestProcessDiscardsBadStreams(t *testing.T) {
	stream := &Exchange{Provider: "p", Stream: true, RequestBody: []byte(`{}`), ResponseBody: []byte("data: a\n\n")}

	s, err := process(t, stream, map[string]Provider{"p": joiner{err: fmt.Errorf("no message_stop: %w", sse.ErrIncomplete)}})
	if r, ok := skipReason(err); !ok || r != SkipIncomplete || len(s.got) != 0 {
		t.Fatalf("incomplete stream: err = %v, saved %d", err, len(s.got))
	}

	s, err = process(t, stream, map[string]Provider{"p": joiner{err: errors.New("data is not JSON")}})
	if st, ok := stageOf(err); !ok || st != StageReassemble || len(s.got) != 0 {
		t.Fatalf("malformed stream: err = %v, saved %d", err, len(s.got))
	}

	s, err = process(t, stream, nil)
	if r, ok := skipReason(err); !ok || r != SkipUnsupported || len(s.got) != 0 {
		t.Fatalf("stream with no provider: err = %v, saved %d", err, len(s.got))
	}
}

// A request the adapter recognises but cannot represent is a counted skip;
// any other normalisation failure is a counted error. Neither is stored
// (AC3.1.3).
func TestProcessNormalises(t *testing.T) {
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	ex := &Exchange{
		Provider: "p", Path: "/v1/messages", Stream: true, StartedAt: started,
		Header: http.Header{"Anthropic-Version": {"2023-06-01"}},
		TTFB:   250 * time.Millisecond, Latency: 1500 * time.Millisecond,
		RequestBody: []byte(`{"model":"m"}`), ResponseBody: []byte("data: a\n\n"),
	}
	s, err := process(t, ex, map[string]Provider{"p": joiner{}})
	if err != nil || len(s.got) != 1 || s.got[0].Case == nil {
		t.Fatalf("err %v, sink %v", err, s.got)
	}
	c := s.got[0].Case
	if string(c.Request) != `{"model":"m"}` || string(c.Response) != `["a"]` {
		t.Errorf("case bodies = %s, %s", c.Request, c.Response)
	}
	if len(c.Headers) != 1 || c.Headers["Anthropic-Version"][0] != "2023-06-01" {
		t.Errorf("case headers = %v", c.Headers)
	}
	if c.Provider != "p" || c.Endpoint != "/v1/messages" || !c.Stream || !c.CapturedAt.Equal(started) || c.TTFBMs != 250 || c.LatencyMs != 1500 {
		t.Errorf("case metadata = %+v", c)
	}

	plain := &Exchange{Provider: "p", RequestBody: []byte(`{}`), ResponseBody: []byte(`{}`)}
	s, err = process(t, plain, map[string]Provider{"p": joiner{normErr: adapter.Unsupported("multi-choice")}})
	if r, ok := skipReason(err); !ok || r != SkipUnsupported || len(s.got) != 0 {
		t.Fatalf("unsupported request: err = %v, saved %d", err, len(s.got))
	}
	s, err = process(t, plain, map[string]Provider{"p": joiner{normErr: errors.New("messages is not an array")}})
	if st, ok := stageOf(err); !ok || st != StageNormalise || len(s.got) != 0 {
		t.Fatalf("malformed request: err = %v, saved %d", err, len(s.got))
	}
	s, err = process(t, plain, nil)
	if r, ok := skipReason(err); !ok || r != SkipUnsupported || len(s.got) != 0 {
		t.Fatalf("no provider: err = %v, saved %d", err, len(s.got))
	}
}

func TestProcessRejectsNonJSONBodies(t *testing.T) {
	for name, ex := range map[string]*Exchange{
		"response is not JSON": {RequestBody: []byte(`{}`), ResponseBody: []byte("<html>")},
		"request is not JSON":  {RequestBody: []byte(`model=m`), ResponseBody: []byte(`{}`)},
		"empty request":        {ResponseBody: []byte(`{}`)},
		"empty response":       {RequestBody: []byte(`{}`)},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := process(t, ex, one)
			if st, ok := stageOf(err); !ok || st != StageDecode || len(s.got) != 0 {
				t.Fatalf("err = %v, saved %d; want a decode error", err, len(s.got))
			}
		})
	}
}

func TestProcessReturnsTheSinkResult(t *testing.T) {
	ex := &Exchange{RequestBody: []byte(`{}`), ResponseBody: []byte(`{}`)}
	err := NewProcessor(one, func(context.Context, *Exchange) error { return ErrDuplicate }, 1<<20)(context.Background(), ex)
	if !errors.Is(err, ErrDuplicate) {
		t.Fatalf("err = %v", err)
	}
}
