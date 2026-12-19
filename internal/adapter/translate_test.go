package adapter_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/model"
)

const (
	anthropicResp = `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	openaiResp    = `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
)

var responses = map[string]string{"anthropic": anthropicResp, "openai": openaiResp}

func ptr(s string) *string { return &s }

func capture(t *testing.T, provider, req string) model.Case {
	t.Helper()
	a, _ := registry.ByName(provider)
	c, err := a.Normalise([]byte(req), []byte(responses[provider]))
	if err != nil {
		t.Fatalf("Normalise: %v", err)
	}
	return c
}

// on builds the case for the target provider and normalises the result
// with the target's own adapter, which is the check that it is well formed.
func on(t *testing.T, target string, c model.Case, o model.Override) model.Case {
	t.Helper()
	req, err := registry.Build(target, c, o)
	if err != nil {
		t.Fatalf("Build for %s: %v", target, err)
	}
	a, _ := registry.ByName(target)
	out, err := a.Normalise(req, []byte(responses[target]))
	if err != nil {
		t.Fatalf("the %s request does not normalise: %v\n%s", target, err, req)
	}
	return out
}

func text(s string) model.Block { return model.Block{Type: model.BlockText, Text: s} }

var conversation = []model.Message{
	{Role: "user", Content: []model.Block{text("Is 221 prime?")}},
	{Role: "assistant", Content: []model.Block{text("No."), text("It is 13 x 17.")}},
	{Role: "user", Content: []model.Block{text("Thanks <b>&")}},
}

const (
	anthropicCase = `{"model":"claude-test-1","max_tokens":512,"temperature":0.20,"top_p":0.9,"stop_sequences":["END","STOP"],"stream":true,
		"system":[{"type":"text","text":"You are terse."},{"type":"text","text":"Answer in English."}],
		"messages":[{"role":"user","content":"Is 221 prime?"},{"role":"assistant","content":[{"type":"text","text":"No."},{"type":"text","text":"It is 13 x 17."}]},{"role":"user","content":"Thanks <b>&"}]}`
	openaiCase = `{"model":"gpt-test-1","max_completion_tokens":512,"temperature":0.20,"top_p":0.9,"stop":["END","STOP"],"stream":true,"stream_options":{"include_usage":true},"user":"u1",
		"messages":[{"role":"developer","content":"You are terse."},{"role":"system","content":"Answer in English."},
		{"role":"user","content":"Is 221 prime?"},{"role":"assistant","content":[{"type":"text","text":"No."},{"type":"text","text":"It is 13 x 17."}]},{"role":"user","content":"Thanks <b>&"}]}`
)

// TC-049: a text-only case captured from either provider can be built for
// the other, keeping the system prompt, the messages and the parameters
// both providers have (AC3.5.1).
func TestTextOnlyTranslationBothWays(t *testing.T) {
	for name, tt := range map[string]struct {
		from, req, to string
		wantParams    map[string]string
	}{
		"anthropic to openai": {"anthropic", anthropicCase, "openai", map[string]string{"max_completion_tokens": "512", "temperature": "0.20", "top_p": "0.9", "stop": `["END","STOP"]`}},
		"openai to anthropic": {"openai", openaiCase, "anthropic", map[string]string{"max_tokens": "512", "temperature": "0.20", "top_p": "0.9", "stop_sequences": `["END","STOP"]`}},
	} {
		t.Run(name, func(t *testing.T) {
			c := capture(t, tt.from, tt.req)
			got := on(t, tt.to, c, model.Override{Model: ptr("target-model-1")})
			if got.Model != "target-model-1" || got.Stream {
				t.Errorf("model %q, stream %v", got.Model, got.Stream)
			}
			if got.Canonical.SystemText() != "You are terse.\nAnswer in English." {
				t.Errorf("system = %q", got.Canonical.SystemText())
			}
			if !reflect.DeepEqual(got.Canonical.Messages, conversation) {
				t.Errorf("messages =\n%+v\nwant\n%+v", got.Canonical.Messages, conversation)
			}
			if len(got.Params) != len(tt.wantParams) {
				t.Errorf("params = %v", got.Params)
			}
			for k, want := range tt.wantParams {
				if string(got.Params[k]) != want {
					t.Errorf("param %s = %s, want %s", k, got.Params[k], want)
				}
			}
		})
	}
}

// The same provider is not a translation: Build is BuildRequest, raw
// request and all.
func TestBuildForTheSameProviderKeepsTheRawRequest(t *testing.T) {
	c := capture(t, "anthropic", `{"model":"m","max_tokens":1,"future":{"n":1.50},"thinking":{"type":"adaptive"},"messages":[]}`)
	req, err := registry.Build("anthropic", c, model.Override{})
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(req, &top); err != nil || string(top["future"]) != `{"n":1.50}` || string(top["model"]) != `"m"` {
		t.Errorf("request = %s, %v", req, err)
	}
}

func TestTranslationAppliesOverrides(t *testing.T) {
	c := capture(t, "anthropic", anthropicCase)

	got := on(t, "openai", c, model.Override{Model: ptr("gpt-x"), Prompt: ptr("You are a pirate.")})
	if got.Canonical.SystemText() != "You are a pirate." {
		t.Errorf("prompt override: system = %q", got.Canonical.SystemText())
	}
	got = on(t, "openai", c, model.Override{Model: ptr("gpt-x"), Prompt: ptr("")})
	if len(got.Canonical.System) != 0 {
		t.Errorf("empty prompt: system = %+v", got.Canonical.System)
	}
	got = on(t, "openai", c, model.Override{Model: ptr("gpt-x"), PromptPatch: []model.Patch{{Find: "terse", Replace: "chatty"}}})
	if got.Canonical.SystemText() != "You are chatty.\nAnswer in English." {
		t.Errorf("patch: system = %q", got.Canonical.SystemText())
	}
	if _, err := registry.Build("openai", c, model.Override{Model: ptr("gpt-x"), PromptPatch: []model.Patch{{Find: "nowhere", Replace: "x"}}}); !errors.Is(err, model.ErrPatchNoMatch) {
		t.Errorf("patch with no match: err = %v", err)
	}

	// Parameter overrides are in the target's own names and win.
	got = on(t, "openai", c, model.Override{Model: ptr("gpt-x"), Params: map[string]any{"temperature": 1, "seed": 7, "top_p": nil, "max_completion_tokens": nil, "max_tokens": 64}})
	want := map[string]string{"temperature": "1", "seed": "7", "max_tokens": "64", "stop": `["END","STOP"]`}
	if len(got.Params) != len(want) {
		t.Errorf("params = %v", got.Params)
	}
	for k, v := range want {
		if string(got.Params[k]) != v {
			t.Errorf("param %s = %s, want %s", k, got.Params[k], v)
		}
	}
}

// A single stop string and a single-block message are the simple forms on
// both sides.
func TestTranslationOfSimpleForms(t *testing.T) {
	c := capture(t, "openai", `{"model":"gpt","max_tokens":9,"stop":"END","messages":[{"role":"user","content":"hi"}]}`)
	req, err := registry.Build("anthropic", c, model.Override{Model: ptr("claude-x")})
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(req, &top); err != nil {
		t.Fatal(err)
	}
	if string(top["stop_sequences"]) != `["END"]` || string(top["max_tokens"]) != "9" || string(top["messages"]) != `[{"content":"hi","role":"user"}]` {
		t.Errorf("request = %s", req)
	}
	if _, ok := top["system"]; ok {
		t.Errorf("a case with no system prompt got one: %s", top["system"])
	}
}

// TC-050: a case that uses something the other provider has no equivalent
// for is refused, and the error names the feature (AC3.5.2).
func TestUntranslatableCasesNameTheFeature(t *testing.T) {
	a := func(body string) model.Case {
		return capture(t, "anthropic", `{"model":"m","max_tokens":1,`+body+`}`)
	}
	o := func(body string) model.Case { return capture(t, "openai", `{"model":"m","max_tokens":1,`+body+`}`) }
	msgs := `"messages":[{"role":"user","content":"hi"}]`
	for name, tt := range map[string]struct {
		c       model.Case
		to      string
		feature string
	}{
		"thinking block in the history":   {a(`"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"s"},{"type":"text","text":"x"}]},{"role":"user","content":"more"}]`), "openai", "thinking block"},
		"thinking parameter":              {a(`"thinking":{"type":"adaptive"},` + msgs), "openai", "parameter thinking"},
		"cache control":                   {a(`"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],` + msgs), "openai", "cache_control"},
		"provider-run tool":               {a(`"tools":[{"type":"web_search_20260318","name":"web_search"}],` + msgs), "openai", "tools"},
		"caller-defined tool":             {a(`"tools":[{"name":"f","input_schema":{}}],` + msgs), "openai", "tools"},
		"tool choice":                     {a(`"tool_choice":{"type":"auto"},` + msgs), "openai", "tool_choice"},
		"image":                           {a(`"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"u"}}]}]`), "openai", "image block"},
		"tool call in the history":        {o(`"messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"r"}]`), "anthropic", "tool_use block"},
		"system message mid-conversation": {o(`"messages":[{"role":"user","content":"hi"},{"role":"system","content":"s"}]`), "anthropic", "system message inside the conversation"},
		"non-text system prompt":          {o(`"messages":[{"role":"system","content":[{"type":"future","v":1}]},{"role":"user","content":"hi"}]`), "anthropic", "future block"},
		"response format":                 {o(`"response_format":{"type":"json_object"},` + msgs), "anthropic", "parameter response_format"},
		"several parameters":              {o(`"seed":1,"logit_bias":{},` + msgs), "anthropic", "parameters logit_bias, seed"},
	} {
		_, err := registry.Build(tt.to, tt.c, model.Override{Model: ptr("target")})
		if !errors.Is(err, adapter.ErrUntranslatable) {
			t.Errorf("%s: err = %v, want ErrUntranslatable", name, err)
			continue
		}
		if got := adapter.Feature(err); got != tt.feature || !strings.Contains(err.Error(), tt.feature) {
			t.Errorf("%s: feature = %q (%v), want %q", name, got, err, tt.feature)
		}
	}
	if adapter.Feature(errors.New("x")) != "" {
		t.Error("Feature of an unrelated error is not empty")
	}
}

// A parameter with no equivalent stops a translation unless the override
// removes it, which is the user saying it may be dropped.
func TestDeletingAParameterMakesACaseTranslatable(t *testing.T) {
	c := capture(t, "anthropic", `{"model":"m","max_tokens":10,"thinking":{"type":"adaptive"},"top_k":5,"messages":[{"role":"user","content":"hi"}]}`)
	got := on(t, "openai", c, model.Override{Model: ptr("gpt-x"), Params: map[string]any{"thinking": nil, "top_k": nil}})
	if len(got.Params) != 1 || string(got.Params["max_completion_tokens"]) != "10" {
		t.Errorf("params = %v", got.Params)
	}
}

// A system prompt that is replaced need not be translatable itself.
func TestPromptOverrideReplacesAnUntranslatableSystemPrompt(t *testing.T) {
	c := capture(t, "openai", `{"model":"m","max_tokens":1,"messages":[{"role":"system","content":[{"type":"future","v":1}]},{"role":"user","content":"hi"}]}`)
	got := on(t, "anthropic", c, model.Override{Model: ptr("claude-x"), Prompt: ptr("new")})
	if got.Canonical.SystemText() != "new" {
		t.Errorf("system = %q", got.Canonical.SystemText())
	}
}

// The Messages API requires max_tokens; Chat Completions does not. A case
// without one is translatable only when the override supplies it.
func TestAnthropicTargetNeedsMaxTokens(t *testing.T) {
	c := capture(t, "openai", `{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`)
	_, err := registry.Build("anthropic", c, model.Override{Model: ptr("claude-x")})
	if !errors.Is(err, adapter.ErrUntranslatable) || !strings.Contains(adapter.Feature(err), "max_tokens") {
		t.Errorf("err = %v, want untranslatable naming max_tokens", err)
	}
	got := on(t, "anthropic", c, model.Override{Model: ptr("claude-x"), Params: map[string]any{"max_tokens": 256}})
	if string(got.Params["max_tokens"]) != "256" {
		t.Errorf("params = %v", got.Params)
	}
}

func TestBuildRejects(t *testing.T) {
	c := capture(t, "anthropic", anthropicCase)
	unknown := c
	unknown.Provider = "someone-else"
	for name, tt := range map[string]struct {
		target string
		c      model.Case
		o      model.Override
	}{
		"unknown target":                {"nope", c, model.Override{Model: ptr("m")}},
		"no model for the target":       {"openai", c, model.Override{}},
		"invalid override":              {"openai", c, model.Override{Model: ptr("m"), Prompt: ptr("p"), PromptPatch: []model.Patch{{Find: "a"}}}},
		"case from an unknown provider": {"openai", unknown, model.Override{Model: ptr("m")}},
	} {
		_, err := registry.Build(tt.target, tt.c, tt.o)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if errors.Is(err, adapter.ErrUntranslatable) {
			t.Errorf("%s: reported as untranslatable, which would be counted as a skipped case: %v", name, err)
		}
	}
}
