package redact_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
)

var (
	registry = adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}
	salt     = bytes.Repeat([]byte{0x5a}, 32)
	// Assembled from pieces so the file holds nothing a secret scanner stops.
	apiKey   = "sk-" + "ant-api03-" + strings.Repeat("Ab3dEf9h", 6)
	otherKey = "sk-" + "ant-api03-" + strings.Repeat("Zy8xWv7u", 6)
)

func normalise(provider string, req, resp []byte) (model.Case, error) {
	a, ok := registry.ByName(provider)
	if !ok {
		return model.Case{}, errors.New("no adapter for " + provider)
	}
	return a.Normalise(req, resp)
}

func engine(t *testing.T, edit ...func(*redact.Options)) *redact.Engine {
	t.Helper()
	o := redact.Options{Salt: salt, Normalise: normalise}
	for _, e := range edit {
		e(&o)
	}
	eng, err := redact.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

// captured builds the case the capture path would hand to redaction.
func captured(t *testing.T, provider, req, resp string) model.Case {
	t.Helper()
	c, err := normalise(provider, []byte(req), []byte(resp))
	if err != nil {
		t.Fatal(err)
	}
	c.Provider = provider
	return c
}

const anthropicResp = `{"type":"message","role":"assistant","content":[{"type":"text","text":"Sent to ada@example.com."},{"type":"tool_use","id":"t1","name":"send","input":{"to":"ada@example.com","password":"hunter2"}}],"stop_reason":"tool_use","usage":{"input_tokens":12,"output_tokens":7}}`

func anthropicReq(key string) string {
	return `{"model":"claude-test-1","max_tokens":64,"system":"You help ada@example.com. Key: ` + key + `","metadata":{"user_id":"ada@example.com"},
		"tools":[{"name":"send","input_schema":{"type":"object","properties":{"password":{"type":"string","description":"the password"}}}}],
		"messages":[{"role":"user","content":"My card is 4111 1111 1111 1111 and my password is in the tool call."}]}`
}

func TestApplyRedactsEveryPartOfACase(t *testing.T) {
	e := engine(t, func(o *redact.Options) { o.Keys = []string{"password"}; o.AllowHeaders = []string{"x-trace"} })
	c := captured(t, "anthropic", anthropicReq(apiKey), anthropicResp)
	c.ID, c.Endpoint, c.Stream, c.LatencyMs, c.TTFBMs = 7, "/v1/messages", true, 1500, 250
	c.CapturedAt = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	c.Headers = map[string][]string{"Anthropic-Version": {"2023-06-01"}, "X-Trace": {"for ada@example.com"}, "X-Api-Key": {apiKey}, "X-Other": {"o"}}

	r, err := e.Apply(c)
	if err != nil {
		t.Fatal(err)
	}
	got := r.Case()
	all, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{apiKey, "ada@example.com", "4111 1111 1111 1111", "4111", "hunter2"} {
		if bytes.Contains(all, []byte(secret)) {
			t.Errorf("%q survived in the redacted case:\n%s", secret, all)
		}
	}
	// The views are derived from the redacted bodies, so they agree with them.
	if !strings.Contains(got.Canonical.SystemText(), "[REDACTED:api_key]") || !strings.Contains(got.Canonical.SystemText(), "[REDACTED:email:") {
		t.Errorf("canonical system = %q", got.Canonical.SystemText())
	}
	if !strings.Contains(got.Output.Text(), "[REDACTED:email:") || !bytes.Contains(got.Output.Blocks[1].Input, []byte("[REDACTED:password:")) {
		t.Errorf("output = %+v", got.Output)
	}
	if !bytes.Contains(got.Request, []byte(`"description":"the password"`)) {
		t.Errorf("a tool schema property named like a key rule was damaged:\n%s", got.Request)
	}
	// Headers: allowlist, then the same detectors as bodies.
	if len(got.Headers) != 2 || got.Headers["Anthropic-Version"][0] != "2023-06-01" || !strings.HasPrefix(got.Headers["X-Trace"][0], "for [REDACTED:email:") {
		t.Errorf("headers = %v", got.Headers)
	}
	// What is not sensitive is carried over as it was.
	if got.ID != 7 || got.Provider != "anthropic" || got.Endpoint != "/v1/messages" || !got.Stream || got.LatencyMs != 1500 || got.TTFBMs != 250 ||
		!got.CapturedAt.Equal(c.CapturedAt) || got.Model != "claude-test-1" || got.Usage != (model.Usage{InputTokens: 12, OutputTokens: 7}) ||
		string(got.Params["max_tokens"]) != "64" || got.Output.StopReason != model.StopToolUse {
		t.Errorf("metadata changed: %+v", got)
	}
	f := r.Findings()
	if f["api_key"] == 0 || f["email"] == 0 || f["card"] == 0 || f["key:password"] != 1 {
		t.Errorf("findings = %v", f)
	}
	// The case handed in is not modified.
	if !bytes.Contains(c.Request, []byte(apiKey)) || c.Headers["X-Api-Key"][0] != apiKey {
		t.Error("Apply modified its input")
	}
}

func TestApplyWorksForOpenAICases(t *testing.T) {
	e := engine(t)
	req := `{"model":"gpt-test-1","messages":[{"role":"system","content":"Key ` + apiKey + `"},{"role":"user","content":"mail ada@example.com"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"send","arguments":"{\"to\": \"ada@example.com\"}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}]}`
	resp := `{"choices":[{"index":0,"message":{"role":"assistant","content":"Sent to ada@example.com"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":4}}`
	r, err := e.Apply(captured(t, "openai", req, resp))
	if err != nil {
		t.Fatal(err)
	}
	all, _ := json.Marshal(r.Case())
	if bytes.Contains(all, []byte("ada@example.com")) || bytes.Contains(all, []byte(apiKey)) {
		t.Errorf("a secret survived:\n%s", all)
	}
	in := r.Case().Canonical.Messages[1].Content[0].Input
	if !bytes.Contains(in, []byte(`"to":"[REDACTED:email:`)) {
		t.Errorf("tool input = %s", in)
	}
}

// TC-062: the request hash is computed on the redacted form, so it cannot
// be used to confirm a guess at a secret, and two requests that differ only
// in an embedded API key are the same case (AC4.3.4).
func TestRequestHashIsComputedAfterRedaction(t *testing.T) {
	e := engine(t)
	hash := func(provider, endpoint, req, resp string) string {
		t.Helper()
		c := captured(t, provider, req, resp)
		c.Endpoint = endpoint
		r, err := e.Apply(c)
		if err != nil {
			t.Fatal(err)
		}
		return r.Case().RequestHash
	}
	base := hash("anthropic", "/v1/messages", anthropicReq(apiKey), anthropicResp)
	if len(base) != 64 || strings.Trim(base, "0123456789abcdef") != "" {
		t.Fatalf("hash = %q, want 64 hex characters", base)
	}
	if other := hash("anthropic", "/v1/messages", anthropicReq(otherKey), anthropicResp); other != base {
		t.Error("two requests differing only in an API key have different hashes")
	}
	// Formatting is not content.
	compact := `{"messages":[{"content":"hi","role":"user"}],"max_tokens":8,"model":"m"}`
	spaced := "{ \"model\" : \"m\",\n \"max_tokens\" : 8,\n \"messages\" : [ { \"role\" : \"user\", \"content\" : \"hi\" } ] }"
	h := hash("anthropic", "/v1/messages", compact, anthropicResp)
	if hash("anthropic", "/v1/messages", spaced, anthropicResp) != h {
		t.Error("key order or whitespace changed the hash")
	}
	// The response is not part of it; the conversation, the endpoint and the provider are.
	if hash("anthropic", "/v1/messages", compact, `{"content":[],"stop_reason":"end_turn"}`) != h {
		t.Error("the response changed the request hash")
	}
	different := map[string]string{
		"another message":  hash("anthropic", "/v1/messages", strings.Replace(compact, `"hi"`, `"ho"`, 1), anthropicResp),
		"another number":   hash("anthropic", "/v1/messages", strings.Replace(compact, `8`, `9`, 1), anthropicResp),
		"another endpoint": hash("anthropic", "/gateway/v1/messages", compact, anthropicResp),
	}
	for name, got := range different {
		if got == h {
			t.Errorf("%s: same hash", name)
		}
	}
	// Different people are different cases: identifying values keep a
	// stable placeholder, so the hashes differ without revealing either.
	a := hash("anthropic", "/v1/messages", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"I am ada@example.com"}]}`, anthropicResp)
	b := hash("anthropic", "/v1/messages", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"I am bob@example.com"}]}`, anthropicResp)
	if a == b {
		t.Error("two different users collapsed into one case")
	}
}

// AC4.3.3: any failure inside redaction yields no case at all.
func TestApplyFailsClosed(t *testing.T) {
	ok := captured(t, "anthropic", anthropicReq(apiKey), anthropicResp)
	isZero := func(r redact.Redacted) bool {
		b, _ := json.Marshal(r.Case())
		z, _ := json.Marshal(model.Case{})
		return bytes.Equal(b, z) && r.Findings().Total() == 0
	}

	broken := ok
	broken.Request = []byte(`{"model":`)
	noResp := ok
	noResp.Response = nil
	unknown := ok
	unknown.Provider = "someone-else"
	for name, c := range map[string]model.Case{"request is not JSON": broken, "no response": noResp, "no adapter for the provider": unknown} {
		r, err := engine(t).Apply(c)
		if err == nil || !isZero(r) {
			t.Errorf("%s: err = %v, case returned = %v", name, err, !isZero(r))
		}
		if err != nil && strings.Contains(err.Error(), apiKey) {
			t.Errorf("%s: the error carries a secret: %v", name, err)
		}
	}

	// An engine with no way to derive the canonical view cannot produce a case.
	bare, err := redact.New(redact.Options{Salt: salt})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := bare.Apply(ok); err == nil || !isZero(r) {
		t.Errorf("engine without Normalise: err = %v", err)
	}

	// Redaction that damages a request so that it no longer normalises drops the case.
	wipe := engine(t, func(o *redact.Options) { o.Keys = []string{"input_tokens"} }) // the token count becomes a string
	if r, err := wipe.Apply(ok); err == nil || !isZero(r) {
		t.Errorf("request damaged by a rule: err = %v", err)
	}
}

// Apply checks its own output. If a view derived after redaction still
// matches a rule, something upstream is wrong and the case is dropped
// rather than trusted.
func TestApplyRejectsAnOutputThatStillMatchesARule(t *testing.T) {
	leaky := func(provider string, req, resp []byte) (model.Case, error) {
		c, err := normalise(provider, req, resp)
		c.Canonical.System = append(c.Canonical.System, model.Block{Type: model.BlockText, Text: "leaked " + apiKey})
		return c, err
	}
	e := engine(t, func(o *redact.Options) { o.Normalise = leaky })
	r, err := e.Apply(captured(t, "anthropic", anthropicReq(apiKey), anthropicResp))
	if err == nil {
		t.Fatal("a case that still holds a key was accepted")
	}
	if b, _ := json.Marshal(r.Case()); bytes.Contains(b, []byte(apiKey)) || strings.Contains(err.Error(), apiKey) {
		t.Error("the leaked value escaped through the result or the error")
	}
}

func TestZeroRedactedIsEmpty(t *testing.T) {
	var r redact.Redacted
	if c := r.Case(); c.Request != nil || c.Response != nil || c.Model != "" || r.Findings().Total() != 0 {
		t.Errorf("zero Redacted carries a case: %+v", c)
	}
}

// Case returns a copy: changing it does not change what a store would save.
func TestCaseReturnsACopy(t *testing.T) {
	c := captured(t, "anthropic", anthropicReq(apiKey), anthropicResp)
	c.Headers = map[string][]string{"Anthropic-Version": {"2023-06-01"}}
	r, err := engine(t).Apply(c)
	if err != nil {
		t.Fatal(err)
	}
	first := r.Case()
	first.Request[0] = 'X'
	first.Headers["Anthropic-Version"][0] = "changed"
	first.Params["max_tokens"] = json.RawMessage(`0`)
	second := r.Case()
	if second.Request[0] != '{' || second.Headers["Anthropic-Version"][0] != "2023-06-01" || string(second.Params["max_tokens"]) != "64" {
		t.Error("a change to the returned case reached the Redacted value")
	}
}

// TC-060: a raw case cannot be turned into a Redacted one, or passed where
// one is wanted, by any code outside this package (AC4.3.1).
func TestRawCaseCannotBecomeRedacted(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the compiler")
	}
	for dir, want := range map[string]string{
		"./testdata/rawcase": "unexported field",
		"./testdata/rawsink": "cannot use raw",
	} {
		out, err := exec.Command("go", "build", "-o", t.TempDir()+"/out", dir).CombinedOutput()
		if err == nil {
			t.Errorf("%s compiled; a raw case can be passed off as redacted", dir)
			continue
		}
		if !strings.Contains(string(out), want) {
			t.Errorf("%s failed to compile for another reason than expected (%q):\n%s", dir, want, out)
		}
	}
}

// Tags travel with a case through import, where a person may have edited
// them. They are redacted like any other text.
func TestApplyRedactsTags(t *testing.T) {
	c := captured(t, "anthropic", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, anthropicResp)
	c.Tags = []string{"smoke", apiKey, "owner:ada@example.com"}
	r, err := engine(t).Apply(c)
	if err != nil {
		t.Fatal(err)
	}
	got := r.Case().Tags
	if len(got) != 3 || got[0] != "smoke" || got[1] != "[REDACTED:api_key]" || !strings.HasPrefix(got[2], "owner:[REDACTED:email:") {
		t.Errorf("tags = %q", got)
	}
	if r.Findings()["api_key"] == 0 {
		t.Errorf("the key in a tag is not in the findings: %v", r.Findings())
	}
	// The caller's slice is not written to.
	if c.Tags[1] != apiKey {
		t.Error("Apply changed the tags of the case it was given")
	}
}
