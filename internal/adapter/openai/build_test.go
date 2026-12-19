package openai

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
		"param delete": {model.Override{Params: map[string]any{"temperature": nil, "top_p": nil, "seed": nil}}, []string{"temperature", "top_p", "seed"}},
		"combined": {model.Override{Prompt: ptr("You are a pirate."), Model: ptr("new-model-2"), Params: map[string]any{"temperature": 1, "seed": nil}},
			append([]string{"model", "temperature", "seed"}, promptKeys...)},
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
	c := normalise(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"future":{"n":1.50,"deep":[{"k":null}],"html":"<b>&"}}`, okResp)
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
	c := normalise(t, `{"model":"m","messages":[]}`, okResp)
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
var streamKeys = []string{"stream", "stream_options"}

// promptKeys are the request fields a prompt override may change: the
// system prompt is the run of system messages that opens the conversation.
var promptKeys = []string{"messages"}

// A rebuilt request is never streamed, and stream_options is only valid on
// a streaming request, so it goes too.
func TestRebuildDropsStreamOptions(t *testing.T) {
	c := normalise(t, `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[]}`, okResp)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(build(t, c, model.Override{}), &top); err != nil {
		t.Fatal(err)
	}
	if _, ok := top["stream_options"]; ok || string(top["stream"]) != "false" {
		t.Errorf("stream = %s, stream_options = %s", top["stream"], top["stream_options"])
	}
}

// TC-047: a patch edits the system prompt in place, so text that was
// interpolated per request survives; a patch that matches nothing is
// reported (AC3.4.3).
func TestPromptPatch(t *testing.T) {
	c := normalise(t, `{"model":"m","messages":[
		{"role":"developer","content":"You are helping Ada Lovelace (plan: Pro). Always answer formally."},
		{"role":"system","content":[{"type":"text","text":"Always answer formally. Cite sources."},{"type":"future","v":1}],"name":"policy"},
		{"role":"user","content":"Always answer formally."},
		{"role":"system","content":"Always answer formally."}
	]}`, okResp)
	req := build(t, c, patchOf("Always answer formally.", "Keep it casual."))
	got := rebuilt(t, c, req)
	want := []model.Block{text("You are helping Ada Lovelace (plan: Pro). Keep it casual."), text("Keep it casual. Cite sources."), {Type: "future", Raw: json.RawMessage(`{"type":"future","v":1}`)}}
	if !reflect.DeepEqual(got.Canonical.System, want) {
		t.Errorf("system = %+v", got.Canonical.System)
	}
	if !reflect.DeepEqual(got.Canonical.Messages, c.Canonical.Messages) {
		t.Errorf("a patch reached into the conversation: %+v", got.Canonical.Messages)
	}
	// Roles and other fields of the system messages are kept.
	var top struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(req, &top); err != nil || len(top.Messages) != 4 {
		t.Fatalf("messages = %s, %v", req, err)
	}
	if string(top.Messages[0]["role"]) != `"developer"` || string(top.Messages[1]["role"]) != `"system"` || string(top.Messages[1]["name"]) != `"policy"` {
		t.Errorf("system messages lost a field: %v", top.Messages[:2])
	}

	if _, err := (Adapter{}).BuildRequest(c, patchOf("Always answer in French.", "x")); !errors.Is(err, model.ErrPatchNoMatch) {
		t.Errorf("err = %v, want ErrPatchNoMatch", err)
	} else {
		mustContain(t, err.Error(), "Always answer in French.")
	}
}

func TestPromptPatchWithoutASystemPrompt(t *testing.T) {
	c := normalise(t, `{"model":"m","messages":[{"role":"user","content":"formal"},{"role":"system","content":"formal"}]}`, okResp)
	if _, err := (Adapter{}).BuildRequest(c, patchOf("formal", "casual")); !errors.Is(err, model.ErrPatchNoMatch) {
		t.Errorf("err = %v, want ErrPatchNoMatch", err)
	}
}

// A prompt override replaces the run of system messages that opens the
// conversation with one message, in the role the first of them had. With
// none, a system message is added. An empty prompt removes them. System
// messages later in the conversation stay.
func TestPromptOverrideForms(t *testing.T) {
	roles := func(req []byte) string {
		var top struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(req, &top); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range top.Messages {
			out = append(out, m.Role+"="+string(m.Content))
		}
		return strings.Join(out, " ")
	}
	two := normalise(t, `{"model":"m","messages":[{"role":"developer","content":"a"},{"role":"system","content":"b"},{"role":"user","content":"hi"},{"role":"system","content":"mid"}]}`, okResp)
	none := normalise(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, okResp)
	for name, tt := range map[string]struct {
		c      model.Case
		prompt string
		want   string
	}{
		"replaces the run":        {two, "new <p>", `developer="new <p>" user="hi" system="mid"`},
		"adds when there is none": {none, "new", `system="new" user="hi"`},
		"empty removes":           {two, "", `user="hi" system="mid"`},
		"empty with none":         {none, "", `user="hi"`},
	} {
		if got := roles(build(t, tt.c, model.Override{Prompt: ptr(tt.prompt)})); got != tt.want {
			t.Errorf("%s: messages = %s, want %s", name, got, tt.want)
		}
	}
}
