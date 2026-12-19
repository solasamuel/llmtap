package anthropic

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/adapter/wiretest"
	"github.com/solasamuel/llmtap/internal/model"
)

func ptr(s string) *string { return &s }

func build(t *testing.T, c model.Case, o model.Override) []byte {
	t.Helper()
	req, err := Adapter{}.BuildRequest(c, o)
	if err != nil {
		t.Fatalf("BuildRequest: %v", err)
	}
	return req
}

// rebuilt normalises a rebuilt request against the case's own response.
func rebuilt(t *testing.T, c model.Case, req []byte) model.Case {
	t.Helper()
	out, err := Adapter{}.Normalise(req, c.Response)
	if err != nil {
		t.Fatalf("the rebuilt request does not normalise: %v\n%s", err, req)
	}
	return out
}

// TC-045: with no override the rebuilt request is the captured one, apart
// from never being a streaming request (AC3.4.1).
func TestIdentityRebuild(t *testing.T) {
	for _, f := range wiretest.Load(t, "testdata/wire") {
		t.Run(f.Name, func(t *testing.T) {
			c, err := Adapter{}.Normalise(f.Request, f.Response)
			if err != nil {
				t.Fatal(err)
			}
			req := build(t, c, model.Override{})
			for _, k := range wiretest.ChangedKeys(t, f.Request, req) {
				if !slices.Contains(streamKeys, k) {
					t.Errorf("top-level field %q changed in an identity rebuild", k)
				}
			}
			var top map[string]json.RawMessage
			if err := json.Unmarshal(req, &top); err != nil || string(top["stream"]) != "false" {
				t.Errorf("stream = %s, want false", top["stream"])
			}
			again := rebuilt(t, c, req)
			want := wiretest.ViewOf(c)
			want.Stream = false
			if got := wiretest.ViewOf(again); !reflect.DeepEqual(got, want) {
				t.Errorf("canonical form changed\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

// TC-046 and TC-048: each override changes its own field and nothing else;
// messages, tools and tool choice are never touched (AC3.4.2, AC3.4.4).
func TestOverrideTable(t *testing.T) {
	tests := map[string]struct {
		o       model.Override
		changes []string // top-level request fields allowed to differ
	}{
		"prompt":       {model.Override{Prompt: ptr("You are a pirate.")}, promptKeys},
		"model":        {model.Override{Model: ptr("new-model-2")}, []string{"model"}},
		"param set":    {model.Override{Params: map[string]any{"temperature": 0, "brand_new": map[string]any{"k": "v"}}}, []string{"temperature", "brand_new"}},
		"param delete": {model.Override{Params: map[string]any{"temperature": nil, "top_p": nil, "top_k": nil}}, []string{"temperature", "top_p", "top_k"}},
		"combined": {model.Override{Prompt: ptr("You are a pirate."), Model: ptr("new-model-2"), Params: map[string]any{"temperature": 1, "top_k": nil}},
			append([]string{"model", "temperature", "top_k"}, promptKeys...)},
	}
	for _, f := range wiretest.Load(t, "testdata/wire") {
		c, err := Adapter{}.Normalise(f.Request, f.Response)
		if err != nil {
			t.Fatal(err)
		}
		for name, tt := range tests {
			t.Run(f.Name+"/"+name, func(t *testing.T) {
				req := build(t, c, tt.o)
				for _, k := range wiretest.ChangedKeys(t, f.Request, req) {
					if !slices.Contains(tt.changes, k) && !slices.Contains(streamKeys, k) {
						t.Errorf("top-level field %q changed; the override names only %v", k, tt.changes)
					}
				}
				got := rebuilt(t, c, req)

				// What the override asked for is there.
				if tt.o.Model != nil && got.Model != *tt.o.Model {
					t.Errorf("model = %q", got.Model)
				}
				if tt.o.Model == nil && got.Model != c.Model {
					t.Errorf("model changed to %q", got.Model)
				}
				if tt.o.Prompt != nil && got.Canonical.SystemText() != *tt.o.Prompt {
					t.Errorf("system prompt = %q", got.Canonical.SystemText())
				}
				if tt.o.Prompt == nil && !reflect.DeepEqual(got.Canonical.System, c.Canonical.System) {
					t.Errorf("system prompt changed to %+v", got.Canonical.System)
				}
				wantParams := map[string]json.RawMessage{}
				for k, v := range c.Params {
					wantParams[k] = v
				}
				for k, v := range tt.o.Params {
					if v == nil {
						delete(wantParams, k)
					} else {
						wantParams[k], _ = json.Marshal(v)
					}
				}
				if len(got.Params) != len(wantParams) {
					t.Errorf("params = %v, want %v", got.Params, wantParams)
				}
				for k, v := range wantParams {
					if string(got.Params[k]) != string(v) {
						t.Errorf("param %s = %s, want %s", k, got.Params[k], v)
					}
				}

				// The conversation is never touched.
				if !reflect.DeepEqual(got.Canonical.Messages, c.Canonical.Messages) {
					t.Errorf("messages changed\n got %+v\nwant %+v", got.Canonical.Messages, c.Canonical.Messages)
				}
				if !reflect.DeepEqual(got.Canonical.Tools, c.Canonical.Tools) || string(got.Canonical.ToolChoice) != string(c.Canonical.ToolChoice) {
					t.Errorf("tools or tool choice changed")
				}
			})
		}
	}
}

// TC-041, second half: a field the adapter does not model is in the rebuilt
// request, unchanged (AC3.2.3).
func TestUnknownFieldSurvivesARebuild(t *testing.T) {
	c := normalise(t, `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}],"future":{"n":1.50,"deep":[{"k":null}],"html":"<b>&"}}`, okResp)
	for name, o := range map[string]model.Override{"identity": {}, "with overrides": {Prompt: ptr("p"), Model: ptr("m2"), Params: map[string]any{"temperature": 0}}} {
		var top map[string]json.RawMessage
		if err := json.Unmarshal(build(t, c, o), &top); err != nil {
			t.Fatal(err)
		}
		if got := string(top["future"]); got != `{"n":1.50,"deep":[{"k":null}],"html":"<b>&"}` {
			t.Errorf("%s: future = %s", name, got)
		}
	}
}

func TestBuildRequestRejects(t *testing.T) {
	c := normalise(t, `{"model":"m","max_tokens":1,"messages":[]}`, okResp)
	other := c
	other.Provider = "someone-else"
	broken := c
	broken.Request = []byte(`[1,2]`)
	for name, tt := range map[string]struct {
		c model.Case
		o model.Override
	}{
		"invalid override":             {c, model.Override{Prompt: ptr("p"), PromptPatch: []model.Patch{{Find: "a", Replace: "b"}}}},
		"reserved param":               {c, model.Override{Params: map[string]any{"messages": []any{}}}},
		"case from another provider":   {other, model.Override{}},
		"raw request is not an object": {broken, model.Override{}},
	} {
		if _, err := (Adapter{}).BuildRequest(tt.c, tt.o); err == nil {
			t.Errorf("%s: accepted", name)
		} else if errors.Is(err, model.ErrPatchNoMatch) {
			t.Errorf("%s: reported as a patch that matched nothing: %v", name, err)
		}
	}
	// A case with no provider recorded is taken to be this adapter's.
	c.Provider = ""
	if _, err := (Adapter{}).BuildRequest(c, model.Override{}); err != nil {
		t.Errorf("case without a provider: %v", err)
	}
}

func patchOf(find, replace string) model.Override {
	return model.Override{PromptPatch: []model.Patch{{Find: find, Replace: replace}}}
}

func mustContain(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("%q does not contain %q", s, p)
		}
	}
}

// streamKeys are the request fields a rebuild always may change.
var streamKeys = []string{"stream"}

// promptKeys are the request fields a prompt override may change.
var promptKeys = []string{"system"}

// TC-047: a patch edits the system prompt in place, so text that was
// interpolated per request survives; a patch that matches nothing is
// reported (AC3.4.3).
func TestPromptPatch(t *testing.T) {
	c := normalise(t, `{"model":"m","max_tokens":1,"system":"You are helping Ada Lovelace (plan: Pro). Always answer formally.","messages":[{"role":"user","content":"Always answer formally."}]}`, okResp)
	got := rebuilt(t, c, build(t, c, patchOf("Always answer formally.", "Keep it casual.")))
	if want := "You are helping Ada Lovelace (plan: Pro). Keep it casual."; got.Canonical.SystemText() != want {
		t.Errorf("system = %q, want %q", got.Canonical.SystemText(), want)
	}
	if !reflect.DeepEqual(got.Canonical.Messages, c.Canonical.Messages) {
		t.Errorf("a patch reached into the messages: %+v", got.Canonical.Messages)
	}
	if _, err := (Adapter{}).BuildRequest(c, patchOf("Always answer in French.", "x")); !errors.Is(err, model.ErrPatchNoMatch) {
		t.Errorf("err = %v, want ErrPatchNoMatch", err)
	} else {
		mustContain(t, err.Error(), "Always answer in French.")
	}
}

// A system prompt in block form keeps its blocks and everything on them;
// only the text is edited.
func TestPromptPatchKeepsSystemBlocks(t *testing.T) {
	c := normalise(t, `{"model":"m","max_tokens":1,"system":[
		{"type":"text","text":"You are helping Ada."},
		{"type":"text","text":"Policy: refunds within 30 days.","cache_control":{"type":"ephemeral","ttl":"1h"},"citations":[]}
	],"messages":[]}`, okResp)
	req := build(t, c, patchOf("30 days", "14 days"))
	var top struct {
		System []map[string]json.RawMessage `json:"system"`
	}
	if err := json.Unmarshal(req, &top); err != nil || len(top.System) != 2 {
		t.Fatalf("system = %s, %v", req, err)
	}
	if string(top.System[0]["text"]) != `"You are helping Ada."` || string(top.System[1]["text"]) != `"Policy: refunds within 14 days."` {
		t.Errorf("texts = %s, %s", top.System[0]["text"], top.System[1]["text"])
	}
	if string(top.System[1]["cache_control"]) != `{"type":"ephemeral","ttl":"1h"}` || string(top.System[1]["citations"]) != `[]` {
		t.Errorf("fields on the block were lost: %v", top.System[1])
	}
}

func TestPromptPatchWithoutASystemPrompt(t *testing.T) {
	c := normalise(t, `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"formal"}]}`, okResp)
	if _, err := (Adapter{}).BuildRequest(c, patchOf("formal", "casual")); !errors.Is(err, model.ErrPatchNoMatch) {
		t.Errorf("err = %v, want ErrPatchNoMatch", err)
	}
}

// A prompt override replaces the whole system prompt, whatever form it
// had; an empty prompt removes it. System messages inside the conversation
// are not the system prompt and stay.
func TestPromptOverrideForms(t *testing.T) {
	c := normalise(t, `{"model":"m","max_tokens":1,"system":[{"type":"text","text":"a"},{"type":"text","text":"b"}],"messages":[{"role":"user","content":"hi"},{"role":"system","content":"mid"}]}`, okResp)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(build(t, c, model.Override{Prompt: ptr("new <prompt>")}), &top); err != nil || string(top["system"]) != `"new <prompt>"` {
		t.Errorf("system = %s", top["system"])
	}
	mustContain(t, string(top["messages"]), `"mid"`)

	top = nil
	if err := json.Unmarshal(build(t, c, model.Override{Prompt: ptr("")}), &top); err != nil {
		t.Fatal(err)
	}
	if _, ok := top["system"]; ok {
		t.Errorf("an empty prompt left a system field: %s", top["system"])
	}
}
