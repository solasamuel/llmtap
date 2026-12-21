package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/sse"
)

func decode(t *testing.T, b []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, b)
	}
	return v
}

func events(t *testing.T, stream string) []sse.Event {
	t.Helper()
	evs, err := sse.Parse(strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// Each testdata/stream/NAME.sse must reassemble into NAME.json, the response
// the same call would have returned without streaming.
func TestStreamFixturesReassemble(t *testing.T) {
	streams, err := filepath.Glob("testdata/stream/*.sse")
	if err != nil || len(streams) == 0 {
		t.Fatalf("no fixtures (err %v)", err)
	}
	for _, path := range streams {
		name := strings.TrimSuffix(filepath.Base(path), ".sse")
		t.Run(name, func(t *testing.T) {
			stream, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(strings.TrimSuffix(path, ".sse") + ".json")
			if err != nil {
				t.Fatal(err)
			}
			got, err := Adapter{}.ReassembleStream(events(t, string(stream)))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decode(t, got), decode(t, want)) {
				t.Errorf("reassembled:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// TC-031: a stream without its terminal event never becomes a response.
func TestTruncatedStreamsAreIncomplete(t *testing.T) {
	streams, _ := filepath.Glob("testdata/stream/*.sse")
	for _, path := range streams {
		stream, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		evs := events(t, string(stream))
		for cut := 0; cut < len(evs); cut++ {
			if _, err := (Adapter{}).ReassembleStream(evs[:cut]); !errors.Is(err, sse.ErrIncomplete) {
				t.Fatalf("%s cut to %d of %d events: err = %v, want ErrIncomplete", filepath.Base(path), cut, len(evs), err)
			}
		}
	}
}

func TestErrorChunkAndMalformedStreams(t *testing.T) {
	first := "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"
	done := "data: [DONE]\n\n"
	tests := map[string]string{
		"error chunk":            first + "data: {\"error\":{\"message\":\"server error\",\"type\":\"server_error\"}}\n\n" + done,
		"data is not JSON":       first + "data: {oops\n\n" + done,
		"only DONE":              done,
		"negative choice index":  "data: {\"id\":\"c\",\"choices\":[{\"index\":-1,\"delta\":{\"content\":\"x\"}}]}\n\n" + done,
		"absurd choice index":    "data: {\"id\":\"c\",\"choices\":[{\"index\":99999999,\"delta\":{\"content\":\"x\"}}]}\n\n" + done,
		"absurd tool call index": "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":99999999,\"function\":{\"arguments\":\"x\"}}]}}]}\n\n" + done,
	}
	for name, stream := range tests {
		t.Run(name, func(t *testing.T) {
			if got, err := (Adapter{}).ReassembleStream(events(t, stream)); err == nil {
				t.Fatalf("accepted a bad stream: %s", got)
			}
		})
	}
}

func TestEventsAfterDoneAreIgnored(t *testing.T) {
	stream := "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\ndata: {oops\n\n"
	if _, err := (Adapter{}).ReassembleStream(events(t, stream)); err != nil {
		t.Fatal(err)
	}
}

func FuzzReassembleStream(f *testing.F) {
	streams, _ := filepath.Glob("testdata/stream/*.sse")
	for _, path := range streams {
		b, _ := os.ReadFile(path)
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		evs, _ := sse.Parse(bytes.NewReader(in))
		if out, err := (Adapter{}).ReassembleStream(evs); err == nil && !json.Valid(out) {
			t.Fatalf("returned invalid JSON without an error: %s", out)
		}
	})
}

// TC-280: top-level fields the adapter does not model are kept from every
// chunk, the last value winning; choices and usage are handled as before
// (AC3.6.1). Servers put per-request figures on the closing chunk.
func TestUnknownTopLevelFieldsLastChunkWins(t *testing.T) {
	chunk := func(extra, delta, finish string) string {
		return `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m"` + extra +
			`,"choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}` + "\n\n"
	}
	const usage = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}` + "\n\n"
	for _, tc := range []struct {
		name, first, last string
		want              any
	}{
		{"first chunk only", `,"x_field":{"n":1}`, ``, map[string]any{"n": json.Number("1")}},
		{"last chunk only", ``, `,"x_field":{"n":2}`, map[string]any{"n": json.Number("2")}},
		{"both: the last wins", `,"x_field":{"n":1}`, `,"x_field":{"n":2}`, map[string]any{"n": json.Number("2")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := chunk(tc.first, `{"role":"assistant","content":"Hel"}`, "null") +
				chunk("", `{"content":"lo"}`, "null") +
				chunk(tc.last, `{}`, `"stop"`) + usage + "data: [DONE]\n\n"
			raw, err := Adapter{}.ReassembleStream(events(t, stream))
			if err != nil {
				t.Fatal(err)
			}
			got := decode(t, raw).(map[string]any)
			if !reflect.DeepEqual(got["x_field"], tc.want) {
				t.Errorf("x_field = %v, want %v", got["x_field"], tc.want)
			}
			want := decode(t, []byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m",
				"choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)).(map[string]any)
			delete(got, "x_field")
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the rest changed:\n%v\nwant:\n%v", got, want)
			}
		})
	}
}
