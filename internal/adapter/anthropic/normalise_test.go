package anthropic

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/wiretest"
	"github.com/solasamuel/llmtap/internal/model"
)

// view is what a golden file pins: the parts of a case an adapter derives.
// The raw request and response are the fixture's own files.
type view struct {
	Model     string                     `json:"model"`
	Params    map[string]json.RawMessage `json:"params"`
	Stream    bool                       `json:"stream"`
	Canonical model.Conversation         `json:"canonical"`
	Output    model.Output               `json:"output"`
	Usage     model.Usage                `json:"usage"`
}

func viewOf(c model.Case) view {
	return view{c.Model, c.Params, c.Stream, c.Canonical, c.Output, c.Usage}
}

// TC-039: every wire fixture normalises to its golden canonical form
// (AC3.2.1, AC3.2.2). TC-037: the resulting case survives a marshal
// round trip unchanged (AC3.1.2).
func TestWireFixturesNormalise(t *testing.T) {
	for _, f := range wiretest.Load(t, "testdata/wire") {
		t.Run(f.Name, func(t *testing.T) {
			c, err := Adapter{}.Normalise(f.Request, f.Response)
			if err != nil {
				t.Fatal(err)
			}
			f.Golden(t, "canonical.json", wiretest.Indent(t, viewOf(c)))

			if c.Provider != "anthropic" || string(c.Request) != string(f.Request) || string(c.Response) != string(f.Response) {
				t.Errorf("provider %q; the raw request and response must be kept as they were", c.Provider)
			}
			first, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			var back model.Case
			if err := json.Unmarshal(first, &back); err != nil {
				t.Fatal(err)
			}
			if second, _ := json.Marshal(back); string(second) != string(first) {
				t.Errorf("case does not round-trip\n first: %s\nsecond: %s", first, second)
			}
		})
	}
}

func normalise(t *testing.T, req, resp string) model.Case {
	t.Helper()
	c, err := Adapter{}.Normalise([]byte(req), []byte(resp))
	if err != nil {
		t.Fatalf("Normalise: %v", err)
	}
	return c
}

const okResp = `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`

func text(s string) model.Block { return model.Block{Type: model.BlockText, Text: s} }

// AC3.2.1: model, system in both forms, messages, tools, tool_choice, the
// stream flag and params.
func TestNormaliseRequest(t *testing.T) {
	c := normalise(t, `{
		"model":"claude-x","max_tokens":100,"temperature":0.5,"top_p":0.9,"top_k":5,
		"stop_sequences":["a"],"thinking":{"type":"adaptive"},"stream":true,
		"system":"Be brief.",
		"tools":[{"name":"f","description":"d","input_schema":{"type":"object"}},{"type":"bash_20250124","name":"bash"}],
		"tool_choice":{"type":"auto"},
		"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[{"type":"text","text":"hello"},{"type":"tool_use","id":"t1","name":"f","input":{"a":1}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"done"}]}
		]}`, okResp)

	if c.Model != "claude-x" || !c.Stream {
		t.Errorf("model %q, stream %v", c.Model, c.Stream)
	}
	wantParams := map[string]string{"max_tokens": "100", "temperature": "0.5", "top_p": "0.9", "top_k": "5", "stop_sequences": `["a"]`, "thinking": `{"type":"adaptive"}`}
	if len(c.Params) != len(wantParams) {
		t.Errorf("params = %v", c.Params)
	}
	for k, want := range wantParams {
		if string(c.Params[k]) != want {
			t.Errorf("param %s = %s, want %s", k, c.Params[k], want)
		}
	}
	want := model.Conversation{
		System: []model.Block{text("Be brief.")},
		Messages: []model.Message{
			{Role: "user", Content: []model.Block{text("hi")}},
			{Role: "assistant", Content: []model.Block{text("hello"), {Type: model.BlockToolUse, ID: "t1", Name: "f", Input: json.RawMessage(`{"a":1}`)}}},
			{Role: "user", Content: []model.Block{{Type: model.BlockToolResult, ToolUseID: "t1", Content: []model.Block{text("done")}}}},
		},
		Tools: []model.Tool{
			{Name: "f", Description: "d", Schema: json.RawMessage(`{"type":"object"}`)},
			{Type: "bash_20250124", Name: "bash", Raw: json.RawMessage(`{"type":"bash_20250124","name":"bash"}`)},
		},
		ToolChoice: json.RawMessage(`{"type":"auto"}`),
	}
	if !reflect.DeepEqual(c.Canonical, want) {
		t.Errorf("canonical =\n%+v\nwant\n%+v", c.Canonical, want)
	}
}

func TestNormaliseSystemForms(t *testing.T) {
	for name, tt := range map[string]struct {
		system string
		want   []model.Block
	}{
		"absent": {``, nil},
		"null":   {`"system":null,`, nil},
		"string": {`"system":"s",`, []model.Block{text("s")}},
		"empty":  {`"system":"",`, nil},
		"blocks": {`"system":[{"type":"text","text":"a"},{"type":"text","text":"b"}],`, []model.Block{text("a"), text("b")}},
	} {
		c := normalise(t, `{"model":"m",`+tt.system+`"max_tokens":1,"messages":[]}`, okResp)
		if !reflect.DeepEqual(c.Canonical.System, tt.want) {
			t.Errorf("%s: system = %+v, want %+v", name, c.Canonical.System, tt.want)
		}
	}
}

// A custom tool may say so explicitly; it is still a caller-defined tool.
func TestNormaliseCustomToolType(t *testing.T) {
	c := normalise(t, `{"model":"m","max_tokens":1,"messages":[],"tools":[{"type":"custom","name":"f","input_schema":{}}]}`, okResp)
	if got := c.Canonical.Tools; len(got) != 1 || got[0].Type != "" || got[0].Name != "f" || got[0].Raw != nil {
		t.Errorf("tools = %+v", got)
	}
}

// Cache control has no equivalent on other providers and is not part of
// the canonical view, so the case records that the request used it.
func TestNormaliseRecordsCacheControl(t *testing.T) {
	plain := normalise(t, `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"cache_control"}]}`, okResp)
	if len(plain.Canonical.ProviderFeatures) != 0 {
		t.Errorf("features = %v; the words in a message are not a feature", plain.Canonical.ProviderFeatures)
	}
	for name, req := range map[string]string{
		"top level": `{"model":"m","max_tokens":1,"cache_control":{"type":"ephemeral"},"messages":[]}`,
		"system":    `{"model":"m","max_tokens":1,"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],"messages":[]}`,
		"message":   `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}]}]}`,
		"tool":      `{"model":"m","max_tokens":1,"messages":[],"tools":[{"name":"f","input_schema":{},"cache_control":{"type":"ephemeral"}}]}`,
	} {
		c := normalise(t, req, okResp)
		if !reflect.DeepEqual(c.Canonical.ProviderFeatures, []string{"cache_control"}) {
			t.Errorf("%s: features = %v", name, c.Canonical.ProviderFeatures)
		}
	}
}

// AC3.2.2: text, tool_use and thinking blocks, and the stop reason.
func TestParseResponse(t *testing.T) {
	out, _, err := Adapter{}.ParseResponse([]byte(`{"content":[
		{"type":"thinking","thinking":"t","signature":"sig"},
		{"type":"text","text":"a","citations":[{"type":"char_location"}]},
		{"type":"tool_use","id":"t1","name":"f","input":{"x":[1,2]}},
		{"type":"mystery","v":1}
	],"stop_reason":"tool_use"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := model.Output{
		Blocks: []model.Block{
			{Type: model.BlockThinking, Text: "t"},
			text("a"),
			{Type: model.BlockToolUse, ID: "t1", Name: "f", Input: json.RawMessage(`{"x":[1,2]}`)},
			{Type: "mystery", Raw: json.RawMessage(`{"type":"mystery","v":1}`)},
		},
		StopReason:         model.StopToolUse,
		ProviderStopReason: "tool_use",
	}
	if !reflect.DeepEqual(out, want) {
		t.Errorf("output =\n%+v\nwant\n%+v", out, want)
	}
}

func TestStopReasons(t *testing.T) {
	for wire, want := range map[string]string{
		`"end_turn"`: model.StopEndTurn, `"max_tokens"`: model.StopMaxTokens, `"stop_sequence"`: model.StopSequence,
		`"tool_use"`: model.StopToolUse, `"refusal"`: model.StopRefusal, `"pause_turn"`: model.StopPauseTurn,
		`"model_context_window_exceeded"`: model.StopOther, `"something_new"`: model.StopOther, `null`: "",
	} {
		out, _, err := Adapter{}.ParseResponse([]byte(`{"content":[],"stop_reason":` + wire + `}`))
		if err != nil || out.StopReason != want {
			t.Errorf("%s: stop reason %q, err %v; want %q", wire, out.StopReason, err, want)
		}
		if out.Blocks == nil {
			t.Errorf("%s: blocks is nil, want an empty list", wire)
		}
	}
}

// TC-040: all four token counts are populated (AC3.2.2).
func TestUsageIncludesCacheTokens(t *testing.T) {
	_, u, err := Adapter{}.ParseResponse([]byte(`{"content":[],"usage":{"input_tokens":11,"output_tokens":22,"cache_creation_input_tokens":33,"cache_read_input_tokens":44}}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := (model.Usage{InputTokens: 11, OutputTokens: 22, CacheWriteTokens: 33, CacheReadTokens: 44}); u != want {
		t.Errorf("usage = %+v, want %+v", u, want)
	}
	// A response with no usage, or null counts, is zero and not an error.
	for _, resp := range []string{`{"content":[]}`, `{"content":[],"usage":null}`, `{"content":[],"usage":{"input_tokens":null}}`} {
		if _, u, err := (Adapter{}).ParseResponse([]byte(resp)); err != nil || u != (model.Usage{}) {
			t.Errorf("%s: usage %+v, err %v", resp, u, err)
		}
	}
}

// TC-041, first half: a field the adapter does not model is still in the
// raw request, byte for byte, and is visible as a param (AC3.2.3). The
// second half, that BuildRequest carries it, is tested with BuildRequest.
func TestUnknownRequestFieldIsPreserved(t *testing.T) {
	req := `{"model":"m","max_tokens":1,"messages":[],"future":{"n":1.50,"deep":[{"k":null}]}}`
	c := normalise(t, req, okResp)
	if string(c.Request) != req {
		t.Errorf("raw request changed: %s", c.Request)
	}
	if string(c.Params["future"]) != `{"n":1.50,"deep":[{"k":null}]}` {
		t.Errorf("unknown field as a param = %s", c.Params["future"])
	}
	// Identifiers of the caller are not generation parameters.
	c = normalise(t, `{"model":"m","max_tokens":1,"messages":[],"metadata":{"user_id":"u"}}`, okResp)
	if _, ok := c.Params["metadata"]; ok {
		t.Error("metadata was reported as a param")
	}
}

func TestNormaliseRejectsMalformedPairs(t *testing.T) {
	okReq := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`
	for name, pair := range map[string][2]string{
		"request is an array":         {`[]`, okResp},
		"request is not JSON":         {`{`, okResp},
		"no model":                    {`{"messages":[]}`, okResp},
		"model is not a string":       {`{"model":3,"messages":[]}`, okResp},
		"no messages":                 {`{"model":"m"}`, okResp},
		"messages is not a list":      {`{"model":"m","messages":"hi"}`, okResp},
		"message is not an object":    {`{"model":"m","messages":["hi"]}`, okResp},
		"content is a number":         {`{"model":"m","messages":[{"role":"user","content":5}]}`, okResp},
		"block is not an object":      {`{"model":"m","messages":[{"role":"user","content":["hi"]}]}`, okResp},
		"block without a type":        {`{"model":"m","messages":[{"role":"user","content":[{"text":"hi"}]}]}`, okResp},
		"system is a number":          {`{"model":"m","system":5,"messages":[]}`, okResp},
		"tools is not a list":         {`{"model":"m","tools":{},"messages":[]}`, okResp},
		"stream is not a boolean":     {`{"model":"m","stream":"yes","messages":[]}`, okResp},
		"response is not JSON":        {okReq, `<html>`},
		"response is an error":        {okReq, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`},
		"response has no content":     {okReq, `{"type":"message"}`},
		"response content is text":    {okReq, `{"content":"hi"}`},
		"usage count is a string":     {okReq, `{"content":[],"usage":{"input_tokens":"many"}}`},
		"stop reason is not a string": {okReq, `{"content":[],"stop_reason":7}`},
	} {
		_, err := Adapter{}.Normalise([]byte(pair[0]), []byte(pair[1]))
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if errors.Is(err, adapter.ErrUnsupported) {
			t.Errorf("%s: reported as unsupported, want an error: %v", name, err)
		} else if !strings.HasPrefix(err.Error(), "anthropic: ") {
			t.Errorf("%s: error does not name the adapter: %v", name, err)
		}
	}
}

func FuzzNormalise(f *testing.F) {
	for _, fx := range wiretest.Load(f, "testdata/wire") {
		f.Add(fx.Request, fx.Response)
	}
	f.Fuzz(func(t *testing.T, req, resp []byte) {
		c, err := Adapter{}.Normalise(req, resp)
		if err != nil {
			return
		}
		if _, err := json.Marshal(c); err != nil {
			t.Fatalf("a normalised case does not marshal: %v", err)
		}
	})
}
