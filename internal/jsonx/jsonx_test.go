package jsonx

import (
	"encoding/json"
	"testing"
)

func r(s string) json.RawMessage { return json.RawMessage(s) }

func TestKindAndAbsent(t *testing.T) {
	for in, want := range map[string]byte{
		``: 0, `  `: 0, ` {"a":1}`: '{', `[1]`: '[', `"s"`: '"', `true`: 't', `false`: 'f', `null`: 'n', `12`: '0', `-1.5`: '-',
	} {
		if got := Kind(r(in)); got != want {
			t.Errorf("Kind(%q) = %q, want %q", in, got, want)
		}
	}
	if !Absent(nil) || !Absent(r(` null`)) || Absent(r(`0`)) || Absent(r(`""`)) {
		t.Error("Absent is wrong for nil, null, 0 or an empty string")
	}
}

func TestObjectAndArrayKeepValuesRaw(t *testing.T) {
	m, err := Object(r(`{"n": 0.10, "big": 12345678901234567890}`))
	if err != nil || string(m["n"]) != `0.10` || string(m["big"]) != `12345678901234567890` {
		t.Errorf("Object = %v, %v", m, err)
	}
	a, err := Array(r(`[1.0, {"k": "v"}]`))
	if err != nil || len(a) != 2 || string(a[0]) != `1.0` {
		t.Errorf("Array = %v, %v", a, err)
	}
	for _, bad := range []string{``, `[]`, `"s"`, `{`, `{"a":}`} {
		if _, err := Object(r(bad)); err == nil {
			t.Errorf("Object(%q) accepted", bad)
		}
	}
	for _, bad := range []string{``, `{}`, `[`, `[1,]`} {
		if _, err := Array(r(bad)); err == nil {
			t.Errorf("Array(%q) accepted", bad)
		}
	}
}

func TestScalars(t *testing.T) {
	if s, err := String(r(`"a\nb"`)); err != nil || s != "a\nb" {
		t.Errorf("String = %q, %v", s, err)
	}
	if s, err := String(r(`null`)); err != nil || s != "" {
		t.Errorf("String(null) = %q, %v", s, err)
	}
	if _, err := String(r(`5`)); err == nil {
		t.Error("String(5) accepted")
	}
	if _, err := String(r(`"unterminated`)); err == nil {
		t.Error("String of invalid JSON accepted")
	}
	if b, err := Bool(r(`true`)); err != nil || !b {
		t.Errorf("Bool = %v, %v", b, err)
	}
	if b, err := Bool(nil); err != nil || b {
		t.Errorf("Bool(nil) = %v, %v", b, err)
	}
	if _, err := Bool(r(`"yes"`)); err == nil {
		t.Error(`Bool("yes") accepted`)
	}
	if n, err := Int(r(`42`)); err != nil || n != 42 {
		t.Errorf("Int = %d, %v", n, err)
	}
	if n, err := Int(r(`null`)); err != nil || n != 0 {
		t.Errorf("Int(null) = %d, %v", n, err)
	}
	for _, bad := range []string{`"1"`, `1.5`, `{}`} {
		if _, err := Int(r(bad)); err == nil {
			t.Errorf("Int(%s) accepted", bad)
		}
	}
}

func TestCompactAndMarshal(t *testing.T) {
	if got := Compact(r("{ \"a\" : [ 1 , 2 ] }\n")); string(got) != `{"a":[1,2]}` {
		t.Errorf("Compact = %s", got)
	}
	if got := Compact(r(`{oops`)); string(got) != `{oops` {
		t.Errorf("Compact of invalid JSON = %s", got)
	}
	got, err := Marshal(map[string]any{"b": r(`{ "x": 1.50 }`), "a": "<p>&"})
	if err != nil || string(got) != `{"a":"<p>&","b":{"x":1.50}}` {
		t.Errorf("Marshal = %s, %v", got, err)
	}
	if _, err := Marshal(func() {}); err == nil {
		t.Error("Marshal of a function accepted")
	}
}

func TestHasKey(t *testing.T) {
	doc := r(`{"a":[{"b":{"cache_control":{"type":"ephemeral"}}}],"text":"cache_control"}`)
	if !HasKey(doc, "cache_control") || !HasKey(doc, "a") {
		t.Error("key not found")
	}
	if HasKey(doc, "ephemeral") || HasKey(r(`"cache_control"`), "cache_control") || HasKey(r(`{`), "a") || HasKey(r(`[`), "a") {
		t.Error("a value or invalid JSON was taken for a key")
	}
}
