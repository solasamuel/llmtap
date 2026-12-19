package redact

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unsafe"

	"github.com/solasamuel/llmtap/internal/jsonx"
)

// Options configures an Engine.
type Options struct {
	// Salt keys the placeholders. It must stay out of the store: see LoadSalt.
	Salt []byte
	// AllowHeaders adds to the default header allowlist.
	AllowHeaders []string
	// Keys are JSON key names, matched without regard to case, whose
	// values are replaced whole.
	Keys []string
	// Patterns are regular expressions whose matches are replaced.
	Patterns []Pattern
	// Normalise derives the provider-neutral views of a case. Apply needs
	// it; an engine used only for JSON and Text does not.
	Normalise Normaliser
}

// Pattern is a configured regex rule.
type Pattern struct {
	Name  string
	Regex string
}

// minSalt is the shortest salt New accepts, in bytes.
const minSalt = 16

// maxDepth bounds how far JSON inside a string inside JSON is unpacked.
// Below it the content is still scanned, as text.
const maxDepth = 8

// Engine applies the redaction rules. It is safe for concurrent use.
type Engine struct {
	salt      []byte
	headers   Headers
	keys      map[string]string // lower-case key name → placeholder type
	patterns  []pattern
	normalise Normaliser
}

type pattern struct {
	rule string // name in findings
	typ  string // type in placeholders
	re   *regexp.Regexp
}

// New builds an engine, rejecting rules that cannot work.
func New(o Options) (*Engine, error) {
	if len(o.Salt) < minSalt {
		return nil, fmt.Errorf("redaction salt must be at least %d bytes, got %d", minSalt, len(o.Salt))
	}
	e := &Engine{salt: append([]byte(nil), o.Salt...), keys: map[string]string{}, normalise: o.Normalise}
	var err error
	if e.headers, err = NewHeaders(o.AllowHeaders); err != nil {
		return nil, fmt.Errorf("allow_headers: %w", err)
	}
	for _, k := range o.Keys {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			return nil, errors.New("keys: a key name is empty")
		}
		e.keys[k] = typeName(k)
	}
	for i, p := range o.Patterns {
		if strings.TrimSpace(p.Name) == "" {
			return nil, fmt.Errorf("patterns[%d]: name must not be empty", i)
		}
		re, err := regexp.Compile(p.Regex)
		if err != nil {
			return nil, fmt.Errorf("patterns[%d] (%s): %w", i, p.Name, err)
		}
		if re.MatchString("") {
			return nil, fmt.Errorf("patterns[%d] (%s): the expression matches the empty string, so it would match everywhere", i, p.Name)
		}
		typ := typeName(p.Name)
		e.patterns = append(e.patterns, pattern{rule: "pattern:" + typ, typ: typ, re: re})
	}
	return e, nil
}

// Headers is the engine's header allowlist.
func (e *Engine) Headers() Headers { return e.headers }

// typeName turns a rule name into the type part of a placeholder.
func typeName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	b := []byte(name)
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			b[i] = '_'
		}
	}
	return string(b)
}

// Findings counts what was redacted, by rule. It never holds a value.
type Findings map[string]int

// Add merges other into f.
func (f Findings) Add(other Findings) {
	for k, n := range other {
		f[k] += n
	}
}

// Total is the number of values redacted.
func (f Findings) Total() int {
	n := 0
	for _, c := range f {
		n += c
	}
	return n
}

// String lists the counts in rule order, e.g. "card 1, email 3".
func (f Findings) String() string {
	if len(f) == 0 {
		return "none"
	}
	names := make([]string, 0, len(f))
	for k := range f {
		names = append(names, k)
	}
	sort.Strings(names)
	for i, k := range names {
		names[i] = fmt.Sprintf("%s %d", k, f[k])
	}
	return strings.Join(names, ", ")
}

// secret is the placeholder for a credential. It carries nothing derived
// from the value: two requests that differ only in an API key redact to
// the same bytes, and nothing about the key can be confirmed from a store.
func secret(typ string) string { return "[REDACTED:" + typ + "]" }

// keyed is the placeholder for a value that identifies someone or
// something. Its suffix is a truncated HMAC of the value under the salt,
// so one value gets one placeholder everywhere and a conversation still
// reads coherently, while without the salt a guess cannot be confirmed.
func (e *Engine) keyed(typ, value string) string {
	mac := hmac.New(sha256.New, e.salt)
	mac.Write([]byte(typ))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	return "[REDACTED:" + typ + ":" + hex.EncodeToString(mac.Sum(nil))[:8] + "]"
}

var wholePlaceholder = regexp.MustCompile(`^\[REDACTED:[a-z0-9_-]+(?::[0-9a-f]{8})?\]$`)

// Text redacts a string that is not known to be JSON.
func (e *Engine) Text(s string) (string, Findings) {
	f := Findings{}
	out, _ := e.text(s, f, 0)
	return out, f
}

// JSON redacts every string value in a JSON document. Everything that is
// not redacted keeps its exact bytes: key order, number text, whitespace.
func (e *Engine) JSON(doc []byte) ([]byte, Findings, error) {
	if !json.Valid(doc) {
		return nil, nil, errors.New("redact: not valid JSON")
	}
	f := Findings{}
	return e.rewrite(doc, f, 0), f, nil
}

// text redacts one string value. A string that is itself a JSON object or
// array is unpacked, so key rules and detectors see what is inside it.
func (e *Engine) text(s string, f Findings, depth int) (string, bool) {
	if depth < maxDepth && looksLikeJSON(s) && json.Valid(bytesOf(s)) {
		out := e.rewrite(bytesOf(s), f, depth+1)
		if len(out) == len(s) && view(out) == s {
			return s, false
		}
		return string(out), true
	}
	out := s
	// A replacement can expose a match that a boundary hid the first time
	// round, so repeat until nothing changes. That makes redaction
	// idempotent: a second pass over a stored case finds nothing new.
	for range 4 {
		next := e.detect(out, f)
		for _, p := range e.patterns {
			next = e.outsidePlaceholders(next, func(gap string) string {
				if !p.re.MatchString(gap) { // ReplaceAll copies the string even when nothing matches
					return gap
				}
				return p.re.ReplaceAllStringFunc(gap, func(m string) string {
					f[p.rule]++
					return e.keyed(p.typ, m)
				})
			})
		}
		if next == out {
			break
		}
		out = next
	}
	return out, out != s
}

func looksLikeJSON(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
		case '{', '[':
			return len(s)-i >= 2
		default:
			return false
		}
	}
	return false
}

var anyPlaceholder = regexp.MustCompile(`\[REDACTED:[a-z0-9_-]+(?::[0-9a-f]{8})?\]`)

// outsidePlaceholders applies fn to the parts of s that are not already
// placeholders, so no rule can rewrite the output of another.
func (e *Engine) outsidePlaceholders(s string, fn func(string) string) string {
	if !strings.Contains(s, "[REDACTED:") {
		return fn(s)
	}
	var b strings.Builder
	last := 0
	for _, loc := range anyPlaceholder.FindAllStringIndex(s, -1) {
		b.WriteString(fn(s[last:loc[0]]))
		b.WriteString(s[loc[0]:loc[1]])
		last = loc[1]
	}
	b.WriteString(fn(s[last:]))
	return b.String()
}

// frame is one open object or array.
type frame struct {
	object    bool
	expectKey bool   // object: the next string is a key
	rule      string // array: the key rule its elements are under, if any
}

// rewrite copies a valid JSON document, replacing string values (and,
// under a key rule, numbers and booleans) that need redacting. It is a
// scanner, not a decoder: nothing is re-encoded unless it changes.
func (e *Engine) rewrite(src []byte, f Findings, depth int) []byte {
	var (
		dst     []byte // nil until the first replacement
		from    int    // src[from:] is not yet copied to dst
		stack   []frame
		pending string // key rule for the value that follows a key
	)
	replace := func(start, end int, with []byte) {
		if dst == nil {
			dst = make([]byte, 0, len(src)+64)
		}
		dst = append(dst, src[from:start]...)
		dst = append(dst, with...)
		from = end
	}
	// active is the key rule that applies to a scalar value at this point.
	active := func() string {
		if pending != "" {
			return pending
		}
		if n := len(stack); n > 0 && !stack[n-1].object {
			return stack[n-1].rule
		}
		return ""
	}
	i := 0
	for i < len(src) {
		switch c := src[i]; c {
		case ' ', '\t', '\r', '\n', ':':
			i++
		case ',':
			if n := len(stack); n > 0 && stack[n-1].object {
				stack[n-1].expectKey = true
			}
			i++
		case '{':
			// An object under a matching key is walked like any other: a
			// tool schema with a property named like a rule must survive.
			stack, pending = append(stack, frame{object: true, expectKey: true}), ""
			i++
		case '[':
			stack, pending = append(stack, frame{rule: active()}), ""
			i++
		case '}', ']':
			stack, pending = stack[:len(stack)-1], ""
			i++
		case '"':
			end := stringEnd(src, i)
			if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].expectKey {
				stack[n-1].expectKey = false
				pending = e.keys[strings.ToLower(unquote(src[i:end]))]
				i = end
				continue
			}
			value := unquote(src[i:end])
			if typ := active(); typ != "" {
				if value != "" && !wholePlaceholder.MatchString(value) {
					f["key:"+typ]++
					replace(i, end, quote(e.keyed(typ, value)))
				}
			} else if out, changed := e.text(value, f, depth); changed {
				replace(i, end, quote(out))
			}
			pending, i = "", end
		default: // a number, true, false or null
			end := i
			for end < len(src) && !strings.ContainsRune(",]} \t\r\n", rune(src[end])) {
				end++
			}
			if typ := active(); typ != "" && c != 'n' {
				f["key:"+typ]++
				replace(i, end, quote(e.keyed(typ, string(src[i:end]))))
			}
			pending, i = "", end
		}
	}
	if dst == nil {
		return src
	}
	return append(dst, src[from:]...)
}

// stringEnd returns the index just past the string that opens at src[i].
func stringEnd(src []byte, i int) int {
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(src)
}

// unquote decodes a JSON string token.
func unquote(tok []byte) string {
	if len(tok) < 2 {
		return ""
	}
	for _, c := range tok {
		if c == '\\' {
			var s string
			if err := json.Unmarshal(tok, &s); err == nil {
				return s
			}
			break
		}
	}
	return view(tok[1 : len(tok)-1])
}

// view returns b as a string without copying it. The scanner reads a
// megabyte of strings per megabyte of body, almost all of which it then
// leaves alone, and copying each one first was the largest cost in the
// profile. It is safe here because the document is not modified while it
// is being scanned and no view outlives the call: anything kept is built
// fresh by quote, keyed or a strings.Builder.
func view(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}

// bytesOf is the reverse of view, for read-only use.
func bytesOf(s string) []byte {
	if s == "" {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// quote encodes a string as a JSON string token, leaving HTML characters
// as they are.
func quote(s string) []byte {
	b, err := jsonx.Marshal(s)
	if err != nil { // a string always encodes
		return []byte(`""`)
	}
	return b
}
