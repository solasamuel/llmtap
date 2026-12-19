// Package jsonx has the small JSON helpers the provider adapters share.
// They work on raw JSON so that values llmtap does not interpret keep
// their exact text: 0.10 stays 0.10 and a 20-digit integer stays an integer.
package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// Kind is the JSON type of a raw value, as its first significant byte:
// '{', '[', '"', 't', 'f', 'n', a digit or '-'. Zero means there is no value.
func Kind(raw json.RawMessage) byte {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	if len(raw) == 0 {
		return 0
	}
	if raw[0] >= '0' && raw[0] <= '9' {
		return '0'
	}
	return raw[0]
}

// Absent reports whether a value is missing or null.
func Absent(raw json.RawMessage) bool {
	k := Kind(raw)
	return k == 0 || k == 'n'
}

// Object decodes a JSON object, keeping each value raw.
func Object(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if Kind(raw) != '{' {
		return nil, errors.New("not a JSON object")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	return m, nil
}

// Array decodes a JSON array, keeping each element raw.
func Array(raw json.RawMessage) ([]json.RawMessage, error) {
	if Kind(raw) != '[' {
		return nil, errors.New("not a JSON array")
	}
	var a []json.RawMessage
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	return a, nil
}

// String decodes a JSON string. A missing or null value is "".
func String(raw json.RawMessage) (string, error) {
	if Absent(raw) {
		return "", nil
	}
	if Kind(raw) != '"' {
		return "", errors.New("not a string")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("invalid JSON: %w", err)
	}
	return s, nil
}

// Bool decodes a JSON boolean. A missing or null value is false.
func Bool(raw json.RawMessage) (bool, error) {
	if Absent(raw) {
		return false, nil
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, errors.New("not a boolean")
	}
	return b, nil
}

// Int decodes a JSON integer. A missing or null value is 0.
func Int(raw json.RawMessage) (int64, error) {
	if Absent(raw) {
		return 0, nil
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, errors.New("not an integer")
	}
	return n, nil
}

// Compact removes insignificant whitespace. Invalid JSON is returned as it is.
func Compact(raw json.RawMessage) json.RawMessage {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return raw
	}
	return buf.Bytes()
}

// Marshal encodes v compactly without escaping HTML characters, so text
// that passes through llmtap is not rewritten on the way.
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// HasKey reports whether an object anywhere inside raw has the given key.
func HasKey(raw json.RawMessage, key string) bool {
	switch Kind(raw) {
	case '{':
		m, err := Object(raw)
		if err != nil {
			return false
		}
		if _, ok := m[key]; ok {
			return true
		}
		for _, v := range m {
			if HasKey(v, key) {
				return true
			}
		}
	case '[':
		a, err := Array(raw)
		if err != nil {
			return false
		}
		for _, v := range a {
			if HasKey(v, key) {
				return true
			}
		}
	}
	return false
}
