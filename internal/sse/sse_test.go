package sse

import (
	"bytes"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

// TC-028
func TestParse(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []Event
	}{
		{"empty", "", nil},
		{"data only", "data: hello\n\n", []Event{{Data: "hello"}}},
		{"event and data", "event: message_start\ndata: {\"a\":1}\n\n", []Event{{Type: "message_start", Data: `{"a":1}`}}},
		{"two events", "data: 1\n\ndata: 2\n\n", []Event{{Data: "1"}, {Data: "2"}}},
		{"CRLF line endings", "event: e\r\ndata: x\r\n\r\ndata: y\r\n\r\n", []Event{{Type: "e", Data: "x"}, {Data: "y"}}},
		{"bare CR line endings", "event: e\rdata: x\r\rdata: y\r\r", []Event{{Type: "e", Data: "x"}, {Data: "y"}}},
		{"mixed line endings", "data: a\r\ndata: b\n\r\n", []Event{{Data: "a\nb"}}},
		{"multi-line data joins with newline", "data: line one\ndata: line two\ndata:\ndata: line four\n\n", []Event{{Data: "line one\nline two\n\nline four"}}},
		{"no space after the colon", "data:tight\n\n", []Event{{Data: "tight"}}},
		{"only one leading space is removed", "data:  two spaces\n\n", []Event{{Data: " two spaces"}}},
		{"comments are ignored", ": keep-alive\ndata: x\n: another\n\n: alone\n\n", []Event{{Data: "x"}}},
		{"field name without a colon", "data\n\n", []Event{{Data: ""}}},
		{"event without data is not dispatched", "event: ping\n\ndata: x\n\n", []Event{{Data: "x"}}},
		{"event type does not leak into the next event", "event: a\ndata: 1\n\ndata: 2\n\n", []Event{{Type: "a", Data: "1"}, {Data: "2"}}},
		{"id and retry and unknown fields", "id: 7\nretry: 100\nfoo: bar\ndata: x\n\n", []Event{{ID: "7", Data: "x"}}},
		{"colons inside the value", "data: {\"url\":\"http://x:1\"}\n\n", []Event{{Data: `{"url":"http://x:1"}`}}},
		{"leading byte order mark", "\uFEFFdata: x\n\n", []Event{{Data: "x"}}},
		{"blank lines between events", "\n\ndata: x\n\n\n\ndata: y\n\n", []Event{{Data: "x"}, {Data: "y"}}},
		{"unterminated final event is dropped", "data: done\n\ndata: cut off mid-", []Event{{Data: "done"}}},
		{"final event missing its blank line is dropped", "data: done\n\ndata: no terminator\n", []Event{{Data: "done"}}},
		{"unicode", "data: \u2603 snow\n\n", []Event{{Data: "\u2603 snow"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The same bytes must parse the same however the reads are split.
			readers := map[string]io.Reader{
				"whole":    strings.NewReader(tt.in),
				"one byte": iotest.OneByteReader(strings.NewReader(tt.in)),
				"halves":   iotest.HalfReader(strings.NewReader(tt.in)),
				"data+EOF": iotest.DataErrReader(strings.NewReader(tt.in)),
			}
			for how, r := range readers {
				got, err := Parse(r)
				if err != nil {
					t.Fatalf("%s: %v", how, err)
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("%s:\n got  %#v\n want %#v", how, got, tt.want)
				}
			}
		})
	}
}

func TestParseLongLine(t *testing.T) {
	payload := strings.Repeat("x", 3<<20) // larger than any default scanner buffer
	got, err := Parse(strings.NewReader("data: " + payload + "\n\n"))
	if err != nil || len(got) != 1 || got[0].Data != payload {
		t.Fatalf("err = %v, %d events", err, len(got))
	}
}

func TestParsePropagatesReadErrors(t *testing.T) {
	if _, err := Parse(iotest.TimeoutReader(strings.NewReader("data: x\n\ndata: y\n\n"))); err == nil {
		t.Fatal("a failed read must be reported")
	}
}

// TC-032
func FuzzParse(f *testing.F) {
	for _, seed := range []string{"data: x\n\n", "event: e\r\ndata: {}\r\n\r\n", ":\n\n", "data\rdata\r\r", "\uFEFF", "id: 1\ndata: a\ndata: b\n\n", "data: [DONE]\n\n"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		whole, err := Parse(bytes.NewReader(in))
		if err != nil {
			t.Fatalf("in-memory input cannot fail: %v", err)
		}
		split, err := Parse(iotest.OneByteReader(bytes.NewReader(in)))
		if err != nil || !reflect.DeepEqual(whole, split) {
			t.Fatalf("parse depends on how reads are split (err %v)", err)
		}
		for _, ev := range whole {
			if strings.ContainsAny(ev.Type, "\r\n") || strings.Contains(ev.Data, "\r") {
				t.Fatalf("line terminator leaked into an event: %#v", ev)
			}
		}
	})
}
