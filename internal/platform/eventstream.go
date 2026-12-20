package platform

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"

	"github.com/solasamuel/llmtap/internal/sse"
)

// AWS event-stream framing, as Bedrock's InvokeModelWithResponseStream
// sends it. A stream is a run of messages, each:
//
//	total length   uint32, big endian, of the whole message
//	headers length uint32
//	prelude CRC    uint32, CRC-32 of the eight bytes before it
//	headers        name length (1), name, value type (1), then for a
//	               string (type 7) a length (2) and the value
//	payload
//	message CRC    uint32, CRC-32 of everything before it
//
// A message whose :message-type is "event" and :event-type is "chunk" has
// a JSON payload {"bytes": "<base64>"}; decoded, that is one event of the
// Messages API stream, the same JSON a server-sent event carries.
const (
	preludeLen  = 12
	minMessage  = preludeLen + 4
	maxMessage  = 16 << 20
	typeString  = 7
	headerEvent = ":event-type"
	headerKind  = ":message-type"
	headerError = ":exception-type"
)

// DecodeEventStream reads a whole event-stream response into the events
// it carries. Any framing fault is an error: a stream is decoded whole or
// not at all, since a case built from part of an answer would be wrong.
func DecodeEventStream(data []byte) ([]sse.Event, error) {
	var out []sse.Event
	for n := 1; len(data) > 0; n++ {
		if len(data) < minMessage {
			return nil, fmt.Errorf("event stream: message %d is cut short", n)
		}
		total, headersLen := binary.BigEndian.Uint32(data[0:4]), binary.BigEndian.Uint32(data[4:8])
		if crc32.ChecksumIEEE(data[:8]) != binary.BigEndian.Uint32(data[8:12]) {
			return nil, fmt.Errorf("event stream: message %d: the prelude checksum does not match", n)
		}
		if total < minMessage || total > maxMessage || uint64(headersLen) > uint64(total)-minMessage {
			return nil, fmt.Errorf("event stream: message %d: impossible lengths", n)
		}
		if uint64(len(data)) < uint64(total) {
			return nil, fmt.Errorf("event stream: message %d is cut short", n)
		}
		msg := data[:total]
		if crc32.ChecksumIEEE(msg[:total-4]) != binary.BigEndian.Uint32(msg[total-4:]) {
			return nil, fmt.Errorf("event stream: message %d: the checksum does not match", n)
		}
		headers, err := parseHeaders(msg[preludeLen : preludeLen+headersLen])
		if err != nil {
			return nil, fmt.Errorf("event stream: message %d: %w", n, err)
		}
		payload := msg[preludeLen+headersLen : total-4]
		data = data[total:]

		switch {
		case headers[headerKind] == "exception" || headers[headerError] != "":
			return nil, fmt.Errorf("event stream: the service ended the stream with %s", headers[headerError])
		case headers[headerKind] != "event" || headers[headerEvent] != "chunk":
			continue // not part of the answer
		}
		var chunk struct {
			Bytes string `json:"bytes"`
		}
		if err := json.Unmarshal(payload, &chunk); err != nil {
			return nil, fmt.Errorf("event stream: message %d: the chunk is not JSON", n)
		}
		inner, err := base64.StdEncoding.DecodeString(chunk.Bytes)
		if err != nil {
			return nil, fmt.Errorf("event stream: message %d: the chunk is not base64", n)
		}
		var typed struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(inner, &typed); err != nil || typed.Type == "" {
			return nil, fmt.Errorf("event stream: message %d: the chunk does not hold a stream event", n)
		}
		out = append(out, sse.Event{Type: typed.Type, Data: string(inner)})
	}
	return out, nil
}

// parseHeaders reads string headers; a header of any other type cannot be
// skipped safely without its own length rules, so it is an error.
func parseHeaders(b []byte) (map[string]string, error) {
	out := map[string]string{}
	for len(b) > 0 {
		nameLen := int(b[0])
		if len(b) < 1+nameLen+1 {
			return nil, errors.New("a header is cut short")
		}
		name, kind := string(b[1:1+nameLen]), b[1+nameLen]
		b = b[1+nameLen+1:]
		if kind != typeString {
			return nil, fmt.Errorf("header %q has a type llmtap does not read", name)
		}
		if len(b) < 2 || len(b) < 2+int(binary.BigEndian.Uint16(b)) {
			return nil, errors.New("a header value is cut short")
		}
		n := int(binary.BigEndian.Uint16(b))
		out[name] = string(b[2 : 2+n])
		b = b[2+n:]
	}
	return out, nil
}

// EncodeEventStream writes events in the framing DecodeEventStream reads.
// llmtap never sends such a stream; this is for tests and for the fake
// provider.
func EncodeEventStream(events []sse.Event) []byte {
	var out bytes.Buffer
	for _, e := range events {
		payload, _ := json.Marshal(map[string]string{"bytes": base64.StdEncoding.EncodeToString([]byte(e.Data))})
		out.Write(encodeMessage(map[string]string{headerEvent: "chunk", ":content-type": "application/json", headerKind: "event"}, payload))
	}
	return out.Bytes()
}

func encodeException(kind, payload string) []byte {
	return encodeMessage(map[string]string{headerError: kind, ":content-type": "application/json", headerKind: "exception"}, []byte(payload))
}

func encodeMessage(headers map[string]string, payload []byte) []byte {
	var h bytes.Buffer
	for _, name := range []string{headerEvent, headerError, ":content-type", headerKind} {
		value, ok := headers[name]
		if !ok {
			continue
		}
		h.WriteByte(byte(len(name)))
		h.WriteString(name)
		h.WriteByte(typeString)
		_ = binary.Write(&h, binary.BigEndian, uint16(len(value))) //nolint:gosec // header values here are short constants
		h.WriteString(value)
	}
	total := preludeLen + h.Len() + len(payload) + 4
	msg := make([]byte, 0, total)
	msg = binary.BigEndian.AppendUint32(msg, uint32(total))   //nolint:gosec // bounded by the test's own data
	msg = binary.BigEndian.AppendUint32(msg, uint32(h.Len())) //nolint:gosec // as above
	msg = binary.BigEndian.AppendUint32(msg, crc32.ChecksumIEEE(msg))
	msg = append(msg, h.Bytes()...)
	msg = append(msg, payload...)
	return binary.BigEndian.AppendUint32(msg, crc32.ChecksumIEEE(msg))
}
