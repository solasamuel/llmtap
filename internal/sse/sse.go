// Package sse parses server-sent event streams, the wire format both
// Anthropic and OpenAI use for streamed responses.
package sse

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
)

// ErrIncomplete reports a stream that ended before its terminal event. A
// client that disconnects or an upstream that fails mid-response leaves one
// behind; such a stream must never be stored as a golden response.
var ErrIncomplete = errors.New("stream ended before its terminal event")

// Event is one dispatched event.
type Event struct {
	Type string // the "event" field; empty when the stream did not name the event
	Data string // "data" fields joined with newlines
	ID   string // the "id" field of this event
}

// maxLine bounds one line of a stream. The proxy caps captured bodies well
// below this, so it only guards against a pathological caller.
const maxLine = 64 << 20

// Parse reads a whole stream and returns its events. It follows the
// WHATWG event-stream rules: lines end in LF, CRLF or CR; a blank line
// dispatches the event; an event with no data is not dispatched; lines
// starting with a colon are comments. An event still open when the stream
// ends was never terminated and is dropped.
func Parse(r io.Reader) ([]Event, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxLine)
	sc.Split(splitLines)

	var (
		events  []Event
		cur     Event
		data    strings.Builder
		hasData bool
		first   = true
	)
	for sc.Scan() {
		line := sc.Text()
		if first {
			line = strings.TrimPrefix(line, "\uFEFF")
			first = false
		}
		switch {
		case line == "":
			if hasData {
				cur.Data = strings.TrimSuffix(data.String(), "\n")
				events = append(events, cur)
			}
			cur, hasData = Event{}, false
			data.Reset()
			continue
		case line[0] == ':':
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			cur.Type = value
		case "data":
			data.WriteString(value)
			data.WriteByte('\n')
			hasData = true
		case "id":
			if !strings.ContainsRune(value, 0) {
				cur.ID = value
			}
		}
	}
	return events, sc.Err()
}

// splitLines is a bufio.SplitFunc for lines ending in LF, CRLF or a bare CR.
func splitLines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if len(data) == 0 {
		return 0, nil, nil
	}
	i := bytes.IndexAny(data, "\r\n")
	switch {
	case i < 0:
		if atEOF {
			return len(data), data, nil // unterminated final line
		}
		return 0, nil, nil
	case data[i] == '\n':
		return i + 1, data[:i], nil
	case i+1 < len(data):
		if data[i+1] == '\n' {
			return i + 2, data[:i], nil
		}
		return i + 1, data[:i], nil
	case atEOF:
		return i + 1, data[:i], nil
	default:
		return 0, nil, nil // a CR at the end of the buffer may be half of a CRLF
	}
}
