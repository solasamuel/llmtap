package anthropic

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

func TestErrorEventAndMalformedStreams(t *testing.T) {
	start := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"content\":[],\"usage\":{}}}\n\n"
	stop := "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	tests := map[string]string{
		"error event":               start + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n" + stop,
		"data is not JSON":          start + "event: content_block_delta\ndata: {oops\n\n" + stop,
		"delta for a missing block": start + "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":3,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n" + stop,
		"negative index":            start + "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":-1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" + stop,
		"absurd index":              start + "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":99999999,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" + stop,
		"tool input is not JSON":    start + "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t\",\"name\":\"n\",\"input\":{}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"a\\\":\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" + stop,
		"block before message":      "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" + stop,
		"message is not an object":  "event: message_start\ndata: {\"type\":\"message_start\",\"message\":7}\n\n" + stop,
	}
	for name, stream := range tests {
		t.Run(name, func(t *testing.T) {
			if got, err := (Adapter{}).ReassembleStream(events(t, stream)); err == nil {
				t.Fatalf("accepted a bad stream: %s", got)
			}
		})
	}
}

func TestEventTypeFallsBackToTheSSEEventName(t *testing.T) {
	stream := "event: message_start\ndata: {\"message\":{\"id\":\"m\",\"content\":[]}}\n\nevent: message_stop\ndata: {}\n\n"
	got, err := Adapter{}.ReassembleStream(events(t, stream))
	if err != nil || !strings.Contains(string(got), `"id":"m"`) {
		t.Fatalf("got %s, err %v", got, err)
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
