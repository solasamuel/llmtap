package openai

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

// TC-042: every wire fixture normalises to its golden canonical form
// (AC3.3.1, AC3.3.2). TC-037: the resulting case survives a marshal round
// trip unchanged (AC3.1.2).
func TestWireFixturesNormalise(t *testing.T) {
	for _, f := range wiretest.Load(t, "testdata/wire") {
		t.Run(f.Name, func(t *testing.T) {
			c, err := Adapter{}.Normalise(f.Request, f.Response)
			if err != nil {
				t.Fatal(err)
			}
			f.Golden(t, "canonical.json", wiretest.Indent(t, wiretest.ViewOf(c)))
			if c.Provider != "openai" || string(c.Request) != string(f.Request) || string(c.Response) != string(f.Response) {
				t.Errorf("provider %q; the raw request and response must be kept as they were", c.Provider)
			}
			wiretest.RoundTrips(t, c)
		})
	}
}

// normalise pairs a request with a plain successful response.
func normalise(t *testing.T, req string) model.Case {
	t.Helper()
	c, err := Adapter{}.Normalise([]byte(req), []byte(okResp))
	if err != nil {
		t.Fatalf("Normalise: %v", err)
	}
	return c
}

const okResp = `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`

func text(s string) model.Block { return model.Block{Type: model.BlockText, Text: s} }

// AC3.3.1: model, leading system and developer messages as the system
// prompt, messages, tools and params.
func TestNormaliseRequest(t *testing.T) {
	c := normalise(t, `{
		"model":"gpt-x","temperature":0.5,"max_completion_tokens":100,"top_p":0.9,"stop":"END","seed":7,
		"response_format":{"type":"json_object"},"stream":true,"stream_options":{"include_usage":true},"n":1,
		"tools":[{"type":"function","function":{"name":"f","description":"d","parameters":{"type":"object"}}}],
		"tool_choice":{"type":"function","function":{"name":"f"}},
		"messages":[
			{"role":"developer","content":"Be brief."},
			{"role":"system","content":[{"type":"text","text":"Be kind."}]},
			{"role":"user","content":"hi"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"a\": 1}"}}]},
			{"role":"tool","tool_call_id":"c1","content":"done"},
			{"role":"system","content":"Later instruction."},
			{"role":"user","content":"thanks"}
		]}`)

	if c.Model != "gpt-x" || !c.Stream {
		t.Errorf("model %q, stream %v", c.Model, c.Stream)
	}
	wantParams := map[string]string{"temperature": "0.5", "max_completion_tokens": "100", "top_p": "0.9", "stop": `"END"`, "seed": "7", "response_format": `{"type":"json_object"}`}
	if len(c.Params) != len(wantParams) {
		t.Errorf("params = %v", c.Params)
	}
	for k, want := range wantParams {
		if string(c.Params[k]) != want {
			t.Errorf("param %s = %s, want %s", k, c.Params[k], want)
		}
	}
	want := model.Conversation{
		System: []model.Block{text("Be brief."), text("Be kind.")},
		Messages: []model.Message{
			{Role: "user", Content: []model.Block{text("hi")}},
			{Role: "assistant", Content: []model.Block{{Type: model.BlockToolUse, ID: "c1", Name: "f", Input: json.RawMessage(`{"a":1}`)}}},
			{Role: "user", Content: []model.Block{{Type: model.BlockToolResult, ToolUseID: "c1", Content: []model.Block{text("done")}}}},
			{Role: "system", Content: []model.Block{text("Later instruction.")}},
			{Role: "user", Content: []model.Block{text("thanks")}},
		},
		Tools:      []model.Tool{{Name: "f", Description: "d", Schema: json.RawMessage(`{"type":"object"}`)}},
		ToolChoice: json.RawMessage(`{"type":"function","function":{"name":"f"}}`),
	}
	if !reflect.DeepEqual(c.Canonical, want) {
		t.Errorf("canonical =\n%+v\nwant\n%+v", c.Canonical, want)
	}
}

// Consecutive tool messages are one user turn of tool results, the shape
// every provider-neutral consumer expects; a user message ends the turn.
func TestToolMessagesMergeIntoOneTurn(t *testing.T) {
	c := normalise(t, `{"model":"m","messages":[
		{"role":"tool","tool_call_id":"a","content":"1"},
		{"role":"tool","tool_call_id":"b","content":"2"},
		{"role":"user","content":"go on"},
		{"role":"tool","tool_call_id":"c","content":""}
	]}`)
	want := []model.Message{
		{Role: "user", Content: []model.Block{
			{Type: model.BlockToolResult, ToolUseID: "a", Content: []model.Block{text("1")}},
			{Type: model.BlockToolResult, ToolUseID: "b", Content: []model.Block{text("2")}},
		}},
		{Role: "user", Content: []model.Block{text("go on")}},
		{Role: "user", Content: []model.Block{{Type: model.BlockToolResult, ToolUseID: "c"}}},
	}
	if !reflect.DeepEqual(c.Canonical.Messages, want) {
		t.Errorf("messages =\n%+v\nwant\n%+v", c.Canonical.Messages, want)
	}
}

// Tool arguments arrive as a string. Valid JSON becomes the input; anything
// else, which models do produce, is kept as a JSON string and not dropped.
func TestToolCallArguments(t *testing.T) {
	for args, want := range map[string]string{
		`"{\"a\": [1, 2]}"`: `{"a":[1,2]}`,
		`""`:                ``,
		`"{broken"`:         `"{broken"`,
		`"  "`:              ``,
	} {
		out, _, err := Adapter{}.ParseResponse([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":` + args + `}}]},"finish_reason":"tool_calls"}]}`))
		if err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		if got := string(out.Blocks[0].Input); got != want {
			t.Errorf("arguments %s: input = %q, want %q", args, got, want)
		}
	}
}

// AC3.3.2: content, tool calls, refusal and the finish reason.
func TestParseResponse(t *testing.T) {
	out, _, err := Adapter{}.ParseResponse([]byte(`{"choices":[{"message":{"role":"assistant","content":"Checking.","tool_calls":[
		{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}},
		{"id":"c2","type":"mystery","mystery":{"v":1}}
	]},"finish_reason":"tool_calls"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := model.Output{
		Blocks: []model.Block{
			text("Checking."),
			{Type: model.BlockToolUse, ID: "c1", Name: "f", Input: json.RawMessage(`{}`)},
			{Type: "mystery", Raw: json.RawMessage(`{"id":"c2","type":"mystery","mystery":{"v":1}}`)},
		},
		StopReason:         model.StopToolUse,
		ProviderStopReason: "tool_calls",
	}
	if !reflect.DeepEqual(out, want) {
		t.Errorf("output =\n%+v\nwant\n%+v", out, want)
	}

	// A legacy function_call is a tool call without an id.
	out, _, err = Adapter{}.ParseResponse([]byte(`{"choices":[{"message":{"content":null,"function_call":{"name":"f","arguments":"{\"a\":1}"}},"finish_reason":"function_call"}]}`))
	if err != nil || len(out.Blocks) != 1 || out.Blocks[0].Name != "f" || string(out.Blocks[0].Input) != `{"a":1}` || out.StopReason != model.StopToolUse {
		t.Errorf("legacy function_call: %+v, %v", out, err)
	}
}

func TestStopReasons(t *testing.T) {
	for wire, want := range map[string]string{
		`"stop"`: model.StopEndTurn, `"length"`: model.StopMaxTokens, `"tool_calls"`: model.StopToolUse,
		`"function_call"`: model.StopToolUse, `"content_filter"`: model.StopContentFilter,
		`"something_new"`: model.StopOther, `null`: "",
	} {
		out, _, err := Adapter{}.ParseResponse([]byte(`{"choices":[{"message":{"content":null},"finish_reason":` + wire + `}]}`))
		if err != nil || out.StopReason != want {
			t.Errorf("%s: stop reason %q, err %v; want %q", wire, out.StopReason, err, want)
		}
		if out.Blocks == nil {
			t.Errorf("%s: blocks is nil, want an empty list", wire)
		}
	}
	// A refusal ends with "stop" on the wire; the canonical reason says what happened.
	out, _, err := Adapter{}.ParseResponse([]byte(`{"choices":[{"message":{"content":null,"refusal":"No."},"finish_reason":"stop"}]}`))
	if err != nil || out.StopReason != model.StopRefusal || out.ProviderStopReason != "stop" {
		t.Errorf("refusal: %+v, %v", out, err)
	}
	if !reflect.DeepEqual(out.Blocks, []model.Block{{Type: model.BlockRefusal, Text: "No."}}) {
		t.Errorf("refusal blocks = %+v", out.Blocks)
	}
}

// Cached prompt tokens are part of prompt_tokens on the wire. The canonical
// counts never overlap, so they are taken out of the input count.
func TestUsage(t *testing.T) {
	for resp, want := range map[string]model.Usage{
		`{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":60}}`: {InputTokens: 40, OutputTokens: 20, CacheReadTokens: 60},
		`{"prompt_tokens":100,"completion_tokens":20}`:                                              {InputTokens: 100, OutputTokens: 20},
		`{"prompt_tokens":10,"completion_tokens":0,"prompt_tokens_details":null}`:                   {InputTokens: 10},
		// A server that reports more cached tokens than prompt tokens is wrong; never go negative.
		`{"prompt_tokens":5,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":9}}`: {InputTokens: 0, OutputTokens: 1, CacheReadTokens: 9},
		`null`: {Unknown: true}, // no usage: unknown, not zero (F3.7)
	} {
		_, u, err := Adapter{}.ParseResponse([]byte(`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":` + resp + `}`))
		if err != nil || u != want {
			t.Errorf("%s: usage %+v, err %v; want %+v", resp, u, err, want)
		}
	}
}

// TC-043: a request for several choices has no single response to compare
// a replay with, so it is skipped as unsupported (AC3.3.2).
func TestMultipleChoicesAreUnsupported(t *testing.T) {
	two := `{"choices":[{"message":{"content":"a"},"finish_reason":"stop"},{"message":{"content":"b"},"finish_reason":"stop"}]}`
	for name, pair := range map[string][2]string{
		"n=3":                   {`{"model":"m","n":3,"messages":[]}`, okResp},
		"two choices came back": {`{"model":"m","messages":[]}`, two},
	} {
		_, err := Adapter{}.Normalise([]byte(pair[0]), []byte(pair[1]))
		if !errors.Is(err, adapter.ErrUnsupported) || adapter.Reason(err) != "multi-choice" {
			t.Errorf("%s: err = %v, want unsupported with reason multi-choice", name, err)
		}
	}
	for _, n := range []string{`1`, `null`} {
		if _, err := (Adapter{}).Normalise([]byte(`{"model":"m","n":`+n+`,"messages":[]}`), []byte(okResp)); err != nil {
			t.Errorf("n=%s: %v", n, err)
		}
	}
}

func TestUnknownRequestFieldIsPreserved(t *testing.T) {
	req := `{"model":"m","messages":[],"future":{"n":1.50}}`
	c := normalise(t, req)
	if string(c.Request) != req || string(c.Params["future"]) != `{"n":1.50}` {
		t.Errorf("raw request %s, param %s", c.Request, c.Params["future"])
	}
	// Identifiers of the caller and transport options are not generation parameters.
	c = normalise(t, `{"model":"m","messages":[],"user":"u","metadata":{},"stream_options":{},"n":1,"store":true}`)
	for _, k := range []string{"user", "metadata", "stream_options", "n", "store"} {
		if _, ok := c.Params[k]; ok {
			t.Errorf("%s was reported as a param", k)
		}
	}
}

func TestNormaliseRejectsMalformedPairs(t *testing.T) {
	okReq := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	for name, pair := range map[string][2]string{
		"request is an array":         {`[]`, okResp},
		"request is not JSON":         {`{`, okResp},
		"no model":                    {`{"messages":[]}`, okResp},
		"model is not a string":       {`{"model":3,"messages":[]}`, okResp},
		"no messages":                 {`{"model":"m"}`, okResp},
		"messages is not a list":      {`{"model":"m","messages":"hi"}`, okResp},
		"message is not an object":    {`{"model":"m","messages":["hi"]}`, okResp},
		"role is not a string":        {`{"model":"m","messages":[{"role":1,"content":"x"}]}`, okResp},
		"content is a number":         {`{"model":"m","messages":[{"role":"user","content":5}]}`, okResp},
		"part is not an object":       {`{"model":"m","messages":[{"role":"user","content":["hi"]}]}`, okResp},
		"part without a type":         {`{"model":"m","messages":[{"role":"user","content":[{"text":"hi"}]}]}`, okResp},
		"tool_calls is not a list":    {`{"model":"m","messages":[{"role":"assistant","tool_calls":{}}]}`, okResp},
		"tool call is not an object":  {`{"model":"m","messages":[{"role":"assistant","tool_calls":[1]}]}`, okResp},
		"tools is not a list":         {`{"model":"m","tools":{},"messages":[]}`, okResp},
		"tool is not an object":       {`{"model":"m","tools":[1],"messages":[]}`, okResp},
		"stream is not a boolean":     {`{"model":"m","stream":"yes","messages":[]}`, okResp},
		"n is not a number":           {`{"model":"m","n":"two","messages":[]}`, okResp},
		"response is not JSON":        {okReq, `<html>`},
		"response is an error":        {okReq, `{"error":{"message":"Rate limit","type":"rate_limit_error"}}`},
		"response has no choices":     {okReq, `{"object":"chat.completion"}`},
		"choices is empty":            {okReq, `{"choices":[]}`},
		"choice is not an object":     {okReq, `{"choices":[1]}`},
		"choice has no message":       {okReq, `{"choices":[{"finish_reason":"stop"}]}`},
		"message content is a number": {okReq, `{"choices":[{"message":{"content":5}}]}`},
		"usage count is a string":     {okReq, `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":"many"}}`},
		"finish reason is a number":   {okReq, `{"choices":[{"message":{"content":"x"},"finish_reason":7}]}`},
	} {
		_, err := Adapter{}.Normalise([]byte(pair[0]), []byte(pair[1]))
		switch {
		case err == nil:
			t.Errorf("%s: accepted", name)
		case errors.Is(err, adapter.ErrUnsupported):
			t.Errorf("%s: reported as unsupported, want an error: %v", name, err)
		case !strings.HasPrefix(err.Error(), "openai: "):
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
