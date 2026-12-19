package redact

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

var testSalt = bytes.Repeat([]byte{0x5a}, 32)

func engine(t testing.TB, edit ...func(*Options)) *Engine {
	t.Helper()
	o := Options{Salt: testSalt}
	for _, e := range edit {
		e(&o)
	}
	eng, err := New(o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng
}

// Secret-shaped test values are assembled from pieces so that the source
// file holds nothing a secret scanner would stop a push for.
var (
	anthropicKey = "sk-" + "ant-api03-" + strings.Repeat("Ab3dEf9h", 11) + "-Zz0AA"
	openaiKey    = "sk-" + "proj-" + strings.Repeat("Qw7rTy2u", 6)
	legacyKey    = "sk-" + strings.Repeat("a1B2c3D4", 6)
	googleKey    = "AI" + "za" + "SyD4" + strings.Repeat("x9", 15) + "A"
	githubToken  = "gh" + "p_" + strings.Repeat("a1B2c3", 6)
	githubPAT    = "github_" + "pat_" + strings.Repeat("a1B2c3D4e5", 6)
	slackToken   = "xox" + "b-" + "1234567890-abcdefghij"
	stripeKey    = "sk_" + "live_" + strings.Repeat("a1B2", 6)
	hfToken      = "hf_" + strings.Repeat("aB3dE", 7)
	awsKey       = "AKIA" + "IOSFODNN7EXAMPLE"
	jwt          = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9" + "." + "eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkEifQ" + "." + "SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	pem          = "-----BEGIN RSA " + "PRIVATE KEY-----\nMIIEowIBAAKCAQEAr1dummy\nline2dummy==\n-----END RSA " + "PRIVATE KEY-----"
)

var placeholder = regexp.MustCompile(`\[REDACTED:[a-z0-9_-]+(:[0-9a-f]{8})?\]`)

// TC-053: every built-in detector replaces its positives and leaves near
// misses alone (AC4.2.1).
func TestBuiltInDetectors(t *testing.T) {
	e := engine(t)
	positives := []struct {
		rule, in, secret, want string
	}{
		{"api_key", "key is " + anthropicKey + " ok", anthropicKey, "key is [REDACTED:api_key] ok"},
		{"api_key", openaiKey, openaiKey, "[REDACTED:api_key]"},
		{"api_key", "export OPENAI_API_KEY=" + legacyKey, legacyKey, "export OPENAI_API_KEY=[REDACTED:api_key]"},
		{"api_key", "(" + googleKey + ")", googleKey, "([REDACTED:api_key])"},
		{"api_key", "token: " + githubToken, githubToken, "token: [REDACTED:api_key]"},
		{"api_key", githubPAT, githubPAT, "[REDACTED:api_key]"},
		{"api_key", "SLACK=" + slackToken, slackToken, "SLACK=[REDACTED:api_key]"},
		{"api_key", stripeKey + ".", stripeKey, "[REDACTED:api_key]."},
		{"api_key", hfToken, hfToken, "[REDACTED:api_key]"},
		{"api_key", "Authorization: Bearer " + anthropicKey, anthropicKey, "Authorization: Bearer [REDACTED:api_key]"},
		{"bearer", "Authorization: Bearer abcDEF123456ghiJKL789", "abcDEF123456ghiJKL789", "Authorization: Bearer [REDACTED:bearer]"},
		{"bearer", "curl -H 'authorization: bearer 0123456789abcdef0123'", "0123456789abcdef0123", "curl -H 'authorization: bearer [REDACTED:bearer]'"},
		{"jwt", "cookie " + jwt + ";", jwt, "cookie [REDACTED:jwt];"},
		{"jwt", "Bearer " + jwt, jwt, "Bearer [REDACTED:jwt]"},
		{"aws_key", "aws_access_key_id = " + awsKey, awsKey, "aws_access_key_id = [REDACTED:aws_key]"},
		{"private_key", "here:\n" + pem + "\nthanks", "MIIEowIBAAKCAQEAr1dummy", "here:\n[REDACTED:private_key]\nthanks"},
		// A key cut off before its END line is still a key.
		{"private_key", "-----BEGIN " + "PRIVATE KEY-----\nMIIEvQIBADANBgkq", "MIIEvQIBADANBgkq", "[REDACTED:private_key]"},
	}
	for _, tt := range positives {
		got, f := e.Text(tt.in)
		if got != tt.want {
			t.Errorf("%s: Text(%q) = %q, want %q", tt.rule, tt.in, got, tt.want)
		}
		if strings.Contains(got, tt.secret) {
			t.Errorf("%s: the secret survived: %q", tt.rule, got)
		}
		if f[tt.rule] != 1 || len(f) != 1 {
			t.Errorf("%s: findings = %v", tt.rule, f)
		}
	}

	// Values that identify a person get a placeholder that is stable for the
	// value, so a conversation still reads coherently.
	keyed := []struct{ rule, in, secret, shape string }{
		{"email", "Contact ada.lovelace+work@example.co.uk today", "ada.lovelace", `^Contact \[REDACTED:email:[0-9a-f]{8}\] today$`},
		{"email", "<bob@example.com>", "bob@example.com", `^<\[REDACTED:email:[0-9a-f]{8}\]>$`},
		{"card", "card 4111 1111 1111 1111 exp 12/29", "4111 1111", `^card \[REDACTED:card:[0-9a-f]{8}\] exp 12/29$`},
		{"card", "4111-1111-1111-1111", "4111-1111", `^\[REDACTED:card:[0-9a-f]{8}\]$`},
		{"card", "amex 378282246310005.", "378282246310005", `^amex \[REDACTED:card:[0-9a-f]{8}\]\.$`},
		{"card", "mc:5555555555554444", "5555555555554444", `^mc:\[REDACTED:card:[0-9a-f]{8}\]$`},
	}
	for _, tt := range keyed {
		got, f := e.Text(tt.in)
		if !regexp.MustCompile(tt.shape).MatchString(got) || strings.Contains(got, tt.secret) {
			t.Errorf("%s: Text(%q) = %q, want %s", tt.rule, tt.in, got, tt.shape)
		}
		if f[tt.rule] != 1 || len(f) != 1 {
			t.Errorf("%s: findings = %v", tt.rule, f)
		}
	}

	negatives := []string{
		"",
		"plain text with nothing in it",
		// sk- inside a word, too short, or with nothing key-like after it.
		"the task-force-alpha-bravo-charlie-delta-echo met",
		"risk-" + strings.Repeat("a1B2c3D4", 4),
		"sk-short1",
		"sk-learn-is-a-great-library-for-machine-learning",
		"AIza-too-short",
		"ghp_short",
		// Bearer followed by ordinary words.
		"The bearer of bad news arrived",
		"Bearer authentication is required here",
		"bearer token",
		// Not a JWT: two segments, or segments that do not start like one.
		"eyJhbGciOiJIUzI1NiJ9.payload",
		"abc.def.ghi",
		// AWS-like but wrong length or case.
		"AKIA" + "SHORT",
		"akia" + "iosfodnn7example",
		"XAKIA" + "IOSFODNN7EXAMPLE",
		// A certificate is public.
		"-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----",
		"-----BEGIN PUBLIC KEY-----\nMIIB\n-----END PUBLIC KEY-----",
		// Not emails.
		"user@localhost",
		"@handle and email @ example.com",
		"pkg@1.2.3 and npm@latest",
		"a@b",
		// Sixteen digits that fail the Luhn check, and digit runs that are not cards.
		"4111 1111 1111 1112",
		"1234567890123456",
		"order 20261218123456789012345678 shipped",
		"timestamp 1790000000000",
		"phone +44 20 7946 0958",
		"id 9999999999999995 x",
		"4111111111111111" + "7",
		"v4111111111111111",
		// Already redacted.
		"[REDACTED:email:3fa9c1ab] and [REDACTED:api_key]",
	}
	for _, in := range negatives {
		got, f := e.Text(in)
		if got != in || len(f) != 0 {
			t.Errorf("near miss changed: Text(%q) = %q, findings %v", in, got, f)
		}
	}
}

func TestSeveralSecretsInOneString(t *testing.T) {
	e := engine(t)
	in := "mail a@example.com and b@example.com and a@example.com using " + legacyKey + " and " + awsKey
	got, f := e.Text(in)
	if f["email"] != 3 || f["api_key"] != 1 || f["aws_key"] != 1 {
		t.Errorf("findings = %v", f)
	}
	ph := placeholder.FindAllString(got, -1)
	if len(ph) != 5 || ph[0] != ph[2] || ph[0] == ph[1] {
		t.Errorf("placeholders = %v; the same address must get the same placeholder and a different one a different placeholder", ph)
	}
	for _, s := range []string{"a@example.com", "b@example.com", legacyKey, awsKey} {
		if strings.Contains(got, s) {
			t.Errorf("%q survived in %q", s, got)
		}
	}
}

// TC-055: placeholders are deterministic within a salt and differ across
// salts, and nothing of the salt is in the output (AC4.2.3).
func TestPlaceholdersAreDeterministicPerSalt(t *testing.T) {
	a := engine(t)
	b := engine(t, func(o *Options) { o.Salt = bytes.Repeat([]byte{0x17}, 32) })
	first, _ := a.Text("ada@example.com")
	again, _ := a.Text("ada@example.com")
	upper, _ := a.Text("Ada@Example.COM")
	other, _ := a.Text("bob@example.com")
	salted, _ := b.Text("ada@example.com")
	if first != again {
		t.Errorf("same value, same salt: %q then %q", first, again)
	}
	if first != upper {
		t.Errorf("an address differing only in case got another placeholder: %q vs %q", first, upper)
	}
	if first == other {
		t.Errorf("different values share a placeholder: %q", first)
	}
	if first == salted {
		t.Errorf("the placeholder does not depend on the salt: %q", first)
	}
	// A card number is the same number however it is spaced.
	spaced, _ := a.Text("4111 1111 1111 1111")
	dashed, _ := a.Text("4111-1111-1111-1111")
	if spaced != dashed {
		t.Errorf("one card, two placeholders: %q vs %q", spaced, dashed)
	}
	// The type is part of the keyed value: an email placeholder says nothing
	// about a key-rule placeholder for the same text.
	k := engine(t, func(o *Options) { o.Keys = []string{"contact"} })
	out, _, err := k.JSON([]byte(`{"contact":"ada@example.com","note":"ada@example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	ph := placeholder.FindAllStringSubmatch(string(out), -1)
	if len(ph) != 2 || ph[0][1] == ph[1][1] {
		t.Errorf("placeholders = %v", ph)
	}
	for _, s := range []string{string(testSalt), hex.EncodeToString(testSalt)} {
		if strings.Contains(first+string(out), s) {
			t.Error("the salt is in the output")
		}
	}
}

// TC-054: key rules replace the whole value at any depth, regex rules
// replace matches, and both apply to any document (AC4.2.2).
func TestKeyAndRegexRules(t *testing.T) {
	e := engine(t, func(o *Options) {
		o.Keys = []string{"ssn", "Password"}
		o.Patterns = []Pattern{{Name: "Order ID", Regex: `ORD-\d{8}`}}
	})
	request := `{"messages":[{"role":"user","content":[{"type":"text","text":"order ORD-12345678 and ORD-87654321, not ORD-1"}]}],
		"users":[{"ssn":"078-05-1120","profile":{"SSN":"219-09-9999","PASSWORD":"hunter2","pin":1234}},{"ssn":123456789,"password":true,"note":null}],
		"ssn":["111-11-1111",["222-22-2222"],{"keep":"333-33-3333"}],"password":"","empty":{"ssn":null}}`
	response := `{"content":[{"type":"text","text":"Your order ORD-12345678 is on its way."}],"ssn":"078-05-1120"}`

	out, f, err := e.JSON([]byte(request))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"078-05-1120", "219-09-9999", "hunter2", "123456789", "111-11-1111", "222-22-2222", "ORD-12345678", "ORD-87654321"} {
		if bytes.Contains(out, []byte(secret)) {
			t.Errorf("%q survived:\n%s", secret, out)
		}
	}
	// Objects under a matching key are walked, not wiped: a tool schema with
	// a property called ssn must survive. Null and empty values hide nothing.
	for _, kept := range []string{`"keep":"333-33-3333"`, `"pin":1234`, `not ORD-1"`, `"password":""`, `"empty":{"ssn":null}`, `"note":null`} {
		if !bytes.Contains(out, []byte(kept)) {
			t.Errorf("%s was changed:\n%s", kept, out)
		}
	}
	if f["key:ssn"] != 5 || f["key:password"] != 2 || f["pattern:order_id"] != 2 {
		t.Errorf("findings = %v", f)
	}
	if !json.Valid(out) {
		t.Fatalf("output is not valid JSON:\n%s", out)
	}
	var doc struct {
		Users []map[string]json.RawMessage `json:"users"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^"\[REDACTED:ssn:[0-9a-f]{8}\]"$`).Match(doc.Users[0]["ssn"]) || !regexp.MustCompile(`^"\[REDACTED:ssn:[0-9a-f]{8}\]"$`).Match(doc.Users[1]["ssn"]) {
		t.Errorf("ssn values = %s, %s", doc.Users[0]["ssn"], doc.Users[1]["ssn"])
	}

	out2, f2, err := e.JSON([]byte(response))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out2, []byte("ORD-12345678")) || bytes.Contains(out2, []byte("078-05-1120")) || f2["pattern:order_id"] != 1 || f2["key:ssn"] != 1 {
		t.Errorf("response: %s, findings %v", out2, f2)
	}
	// The same value has the same placeholder in the request and the response.
	if a, b := placeholder.FindAll(out, -1), placeholder.FindAll(out2, -1); !bytes.Contains(out, b[0]) || len(a) == 0 {
		t.Errorf("request and response disagree on the placeholder for one value: %s vs %s", a, b)
	}
}

// TC-057: secrets inside tool payloads are found, including inside strings
// that are themselves JSON (AC4.2.1).
func TestSecretsInsideToolPayloads(t *testing.T) {
	e := engine(t, func(o *Options) { o.Keys = []string{"password"} })
	args, _ := json.Marshal(map[string]any{"api_key": legacyKey, "to": "ada@example.com", "password": "hunter2", "n": json.RawMessage(`1.50`)})
	nested, _ := json.Marshal(map[string]any{"inner": string(args)})
	docs := map[string]string{
		"anthropic tool_use input":     `{"content":[{"type":"tool_use","id":"t1","name":"send","input":{"api_key":"` + legacyKey + `","to":"ada@example.com","password":"hunter2"}}]}`,
		"anthropic tool_result":        `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"sent with ` + legacyKey + ` to ada@example.com"}]}]}]}`,
		"tool_result as a string":      `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"key ` + awsKey + `"}]}]}`,
		"openai arguments string":      `{"choices":[{"message":{"tool_calls":[{"id":"c1","type":"function","function":{"name":"send","arguments":` + strconvQuote(string(args)) + `}}]}}]}`,
		"JSON inside JSON inside JSON": `{"choices":[{"message":{"tool_calls":[{"function":{"arguments":` + strconvQuote(string(nested)) + `}}]}}]}`,
		"openai tool message":          `{"messages":[{"role":"tool","tool_call_id":"c1","content":"{\"token\": \"` + jwt + `\"}"}]}`,
	}
	for name, doc := range docs {
		out, f, err := e.JSON([]byte(doc))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, secret := range []string{legacyKey, "ada@example.com", "hunter2", awsKey, jwt} {
			if bytes.Contains(out, []byte(secret)) {
				t.Errorf("%s: %q survived:\n%s", name, secret, out)
			}
		}
		if len(f) == 0 || !json.Valid(out) {
			t.Errorf("%s: findings %v, valid %v", name, f, json.Valid(out))
		}
	}

	// The arguments string is still a string, and still JSON, with its
	// numbers and structure as they were.
	out, _, _ := e.JSON([]byte(docs["openai arguments string"]))
	var doc struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct{ Arguments string }
				} `json:"tool_calls"`
			}
		}
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	inner := doc.Choices[0].Message.ToolCalls[0].Function.Arguments
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(inner), &got); err != nil {
		t.Fatalf("arguments are no longer JSON: %q", inner)
	}
	if string(got["n"]) != "1.50" || string(got["api_key"]) != `"[REDACTED:api_key]"` || len(got) != 4 {
		t.Errorf("arguments = %s", inner)
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// What is not redacted is not touched: bytes, key order, number text,
// whitespace and escapes all stay as they were.
func TestUnchangedDocumentsAreByteIdentical(t *testing.T) {
	e := engine(t)
	for _, doc := range []string{
		`{}`, `[]`, `"just a string"`, `42`, `null`, ` { "b" : 1.50 , "a" : [ true , null , "x\ny\u00e9 \"q\" \\ / <b>&" ] } `,
		"{\n\t\"model\": \"m\",\n\t\"max_tokens\": 12345678901234567890,\n\t\"messages\": []\n}\n",
	} {
		out, f, err := e.JSON([]byte(doc))
		if err != nil || string(out) != doc || len(f) != 0 {
			t.Errorf("JSON(%q) = %q, %v, %v", doc, out, f, err)
		}
	}
	// A change to one value leaves every other byte alone.
	in := "{ \"b\" : 1.50 ,\n  \"mail\" : \"ada@example.com\" , \"a\" : [ \"x\\ny\" ] }"
	out, _, err := e.JSON([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := regexp.MustCompile(`^\{ "b" : 1\.50 ,\n  "mail" : "\[REDACTED:email:[0-9a-f]{8}\]" , "a" : \[ "x\\ny" \] \}$`)
	if !want.Match(out) {
		t.Errorf("out = %s", out)
	}
}

func TestKeysAreNeverRewritten(t *testing.T) {
	e := engine(t)
	in := `{"ada@example.com":"x","` + awsKey + `":{"ada@example.com":1}}`
	out, f, err := e.JSON([]byte(in))
	if err != nil || string(out) != in || len(f) != 0 {
		t.Errorf("JSON = %s, %v, %v; keys are structure and are left alone", out, f, err)
	}
}

func TestRedactionIsIdempotent(t *testing.T) {
	e := engine(t, func(o *Options) {
		o.Keys = []string{"ssn"}
		o.Patterns = []Pattern{{Name: "order", Regex: `ORD-\d{4}`}}
	})
	in := `{"ssn":"078-05-1120","text":"ada@example.com ORD-1234 ` + legacyKey + ` 4111 1111 1111 1111","args":"{\"ssn\":42}"}`
	once, f1, err := e.JSON([]byte(in))
	if err != nil || len(f1) == 0 {
		t.Fatal(err, f1)
	}
	twice, f2, err := e.JSON(once)
	if err != nil || string(twice) != string(once) || len(f2) != 0 {
		t.Errorf("second pass changed the document or reported findings %v:\n%s\n%s", f2, once, twice)
	}
}

func TestEscapedSecretsAreFound(t *testing.T) {
	e := engine(t)
	// The same address written with JSON escapes.
	out, f, err := e.JSON([]byte(`{"t":"ada\u0040example.com and a\/b"}`))
	if err != nil || f["email"] != 1 || bytes.Contains(out, []byte("example.com")) {
		t.Errorf("out = %s, %v, %v", out, f, err)
	}
}

func TestJSONRejectsInvalidDocuments(t *testing.T) {
	e := engine(t)
	for _, doc := range []string{``, `{`, `{"a":}`, `{"a":1} trailing`, `'single'`} {
		if out, _, err := e.JSON([]byte(doc)); err == nil {
			t.Errorf("JSON(%q) = %q, want an error", doc, out)
		}
	}
}

// Deeply nested JSON-in-a-string stops being unpacked at a fixed depth, but
// what is inside is still scanned as text.
func TestDeepNestingIsBounded(t *testing.T) {
	e := engine(t)
	s := `{"k":"ada@example.com"}`
	for range 12 { // each level doubles the escaping, so this is already large
		b, _ := json.Marshal(map[string]string{"k": s})
		s = string(b)
	}
	out, f, err := e.JSON([]byte(s))
	if err != nil || f["email"] != 1 || bytes.Contains(out, []byte("ada@example.com")) || !json.Valid(out) {
		t.Errorf("findings %v, err %v, valid %v", f, err, json.Valid(out))
	}
	deep := strings.Repeat("[", 5000) + `"ada@example.com"` + strings.Repeat("]", 5000)
	out, f, err = e.JSON([]byte(deep))
	if err != nil || f["email"] != 1 || len(out) == 0 {
		t.Errorf("deep array: findings %v, err %v", f, err)
	}
}

func TestNewValidatesItsOptions(t *testing.T) {
	for name, o := range map[string]Options{
		"no salt":               {},
		"short salt":            {Salt: []byte("short")},
		"broken regex":          {Salt: testSalt, Patterns: []Pattern{{Name: "x", Regex: `(`}}},
		"pattern without name":  {Salt: testSalt, Patterns: []Pattern{{Regex: `x`}}},
		"pattern matches empty": {Salt: testSalt, Patterns: []Pattern{{Name: "any", Regex: `\d*`}}},
		"empty key":             {Salt: testSalt, Keys: []string{"ok", " "}},
		"credential header":     {Salt: testSalt, AllowHeaders: []string{"x-api-key"}},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	e := engine(t, func(o *Options) { o.AllowHeaders = []string{"x-trace"} })
	if got := e.Headers().Filter(header("x-trace", "t", "x-api-key", "k")); !reflect.DeepEqual(got, header("X-Trace", "t")) {
		t.Errorf("engine header filter = %v", got)
	}
}

func TestFindingsMergeAndTotal(t *testing.T) {
	f := Findings{"email": 2}
	f.Add(Findings{"email": 1, "card": 4})
	f.Add(nil)
	if f["email"] != 3 || f["card"] != 4 || f.Total() != 7 {
		t.Errorf("findings = %v, total %d", f, f.Total())
	}
	if got := fmt.Sprint(f); got != "card 4, email 3" {
		t.Errorf("String = %q", got)
	}
	if got := fmt.Sprint(Findings{}); got != "none" {
		t.Errorf("empty String = %q", got)
	}
}

// shape reduces a JSON value to its structure: keys, types and lengths.
func shape(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = shape(e)
		}
		return m
	case []any:
		a := make([]any, len(x))
		for i, e := range x {
			a[i] = shape(e)
		}
		return a
	case string:
		return "string"
	case json.Number:
		return x // numbers are never rewritten by the default rules
	default:
		return v
	}
}

func decode(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode: %v\n%s", err, raw)
	}
	return v
}

// TC-056: whatever the input, the output is valid JSON with the same keys,
// types and array lengths (AC4.2.4).
func FuzzStructurePreserved(f *testing.F) {
	for _, seed := range []string{
		`{"a":"ada@example.com","b":[1,"x",null,true,{"c":"` + awsKey + `"}]}`,
		`{"args":"{\"k\":\"4111 1111 1111 1111\",\"n\":[1,2.50]}"}`,
		`["` + legacyKey + `","\u0041\ud83d\ude00\\\"",{"":""}]`,
		`"Bearer abcDEF123456ghiJKL789"`, `{"a":{"a":{"a":[[[["x@y.zz"]]]]}}}`, `0`, `"[1,2"`, `"{}"`,
	} {
		f.Add([]byte(seed))
	}
	e := engine(f)
	f.Fuzz(func(t *testing.T, doc []byte) {
		if !json.Valid(doc) {
			if _, _, err := e.JSON(doc); err == nil {
				t.Fatal("invalid JSON accepted")
			}
			return
		}
		out, _, err := e.JSON(doc)
		if err != nil {
			t.Fatalf("valid JSON rejected: %v", err)
		}
		if !json.Valid(out) {
			t.Fatalf("output is not valid JSON:\n in %q\nout %q", doc, out)
		}
		if !reflect.DeepEqual(shape(decode(t, doc)), shape(decode(t, out))) {
			t.Fatalf("structure changed:\n in %q\nout %q", doc, out)
		}
		again, f2, err := e.JSON(out)
		if err != nil || !bytes.Equal(again, out) || len(f2) != 0 {
			t.Fatalf("not idempotent (%v, findings %v):\n once %q\ntwice %q", err, f2, out, again)
		}
	})
}
