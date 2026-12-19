package model

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func sample() Case {
	cost := 0.0125
	return Case{
		ID:         7,
		CapturedAt: time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC),
		Provider:   "anthropic",
		Endpoint:   "/v1/messages",
		Model:      "claude-test-1",
		Params: map[string]json.RawMessage{
			"max_tokens":  json.RawMessage(`1024`),
			"temperature": json.RawMessage(`0.10`),
			"big":         json.RawMessage(`12345678901234567890`),
		},
		Request: json.RawMessage(`{ "model": "claude-test-1",  "x": "<b>&" }`),
		Canonical: Conversation{
			System: []Block{{Type: BlockText, Text: "You are terse."}},
			Messages: []Message{
				{Role: RoleUser, Content: []Block{{Type: BlockText, Text: "Weather?"}, {Type: BlockImage}}},
				{Role: RoleAssistant, Content: []Block{{Type: BlockToolUse, ID: "t1", Name: "get_weather", Input: json.RawMessage(`{"city":"Paris","days":3}`)}}},
				{Role: RoleUser, Content: []Block{{Type: BlockToolResult, ToolUseID: "t1", IsError: true, Content: []Block{{Type: BlockText, Text: "timeout"}}}}},
			},
			Tools:      []Tool{{Name: "get_weather", Description: "Look up weather", Schema: json.RawMessage(`{"type":"object"}`)}, {Type: "web_search_20260318", Name: "web_search", Raw: json.RawMessage(`{"type":"web_search_20260318","name":"web_search"}`)}},
			ToolChoice: json.RawMessage(`{"type":"auto"}`),
		},
		Response: json.RawMessage(`{"id":"msg_1"}`),
		Output: Output{
			Blocks:             []Block{{Type: BlockThinking, Text: "hmm"}, {Type: BlockText, Text: "Sunny."}, {Type: "server_tool_use", Raw: json.RawMessage(`{"type":"server_tool_use"}`)}},
			StopReason:         StopEndTurn,
			ProviderStopReason: "end_turn",
		},
		Stream:      true,
		PromptFP:    "0123456789ab",
		RequestHash: "ff",
		LatencyMs:   1200,
		TTFBMs:      300,
		Usage:       Usage{InputTokens: 10, OutputTokens: 20, CacheReadTokens: 30, CacheWriteTokens: 40},
		CostUSD:     &cost,
		HitCount:    2,
	}
}

// TC-037: marshal, unmarshal and marshal again gives the same bytes, so a
// case can be stored and read back without drift (AC3.1.2).
func TestCaseRoundTripsByteIdentical(t *testing.T) {
	for name, c := range map[string]Case{"full": sample(), "zero": {}} {
		first, err := json.Marshal(c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var back Case
		if err := json.Unmarshal(first, &back); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		second, err := json.Marshal(back)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(first) != string(second) {
			t.Errorf("%s: second marshal differs\n first: %s\nsecond: %s", name, first, second)
		}
	}
}

// Numbers in params keep their exact text: 0.10 must not become 0.1 and a
// 20-digit integer must not become a float.
func TestParamsKeepExactNumbers(t *testing.T) {
	b, err := json.Marshal(sample())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"temperature":0.10`, `"big":12345678901234567890`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("marshalled case lacks %s", want)
		}
	}
}

func TestSystemTextAndOutputText(t *testing.T) {
	conv := Conversation{System: []Block{{Type: BlockText, Text: "a"}, {Type: BlockImage}, {Type: BlockText, Text: "b"}}}
	if got := conv.SystemText(); got != "a\nb" {
		t.Errorf("SystemText = %q", got)
	}
	out := Output{Blocks: []Block{{Type: BlockThinking, Text: "secret"}, {Type: BlockText, Text: "x"}, {Type: BlockToolUse, Name: "f"}, {Type: BlockText, Text: "y"}}}
	if got := out.Text(); got != "x\ny" {
		t.Errorf("Output.Text = %q; thinking must not be included", got)
	}
}

func TestOverrideIsZero(t *testing.T) {
	if !(Override{}).IsZero() {
		t.Error("empty override is not zero")
	}
	s := "x"
	for name, o := range map[string]Override{
		"prompt": {Prompt: &s},
		"patch":  {PromptPatch: []Patch{{Find: "a", Replace: "b"}}},
		"model":  {Model: &s},
		"params": {Params: map[string]any{"temperature": nil}},
	} {
		if o.IsZero() {
			t.Errorf("%s override reported as zero", name)
		}
	}
}

func TestOverrideValidate(t *testing.T) {
	s, empty := "x", ""
	valid := []Override{
		{},
		{Prompt: &s, Model: &s, Params: map[string]any{"temperature": 0, "top_k": nil}},
		{Prompt: &empty}, // an empty system prompt is a legitimate thing to test
		{PromptPatch: []Patch{{Find: "a"}}},
	}
	for i, o := range valid {
		if err := o.Validate(); err != nil {
			t.Errorf("valid[%d]: %v", i, err)
		}
	}
	invalid := map[string]Override{
		"prompt and patch":  {Prompt: &s, PromptPatch: []Patch{{Find: "a", Replace: "b"}}},
		"empty model":       {Model: &empty},
		"empty find":        {PromptPatch: []Patch{{Find: "", Replace: "b"}}},
		"empty param name":  {Params: map[string]any{"": 1}},
		"model as a param":  {Params: map[string]any{"model": "m"}},
		"messages as param": {Params: map[string]any{"messages": []any{}}},
		"system as a param": {Params: map[string]any{"system": "s"}},
		"tools as a param":  {Params: map[string]any{"tools": nil}},
		"stream as a param": {Params: map[string]any{"stream": true}},
		"unencodable param": {Params: map[string]any{"f": func() {}}},
	}
	for name, o := range invalid {
		if err := o.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPatchNoMatchError(t *testing.T) {
	err := PatchNoMatch("old phrase")
	if !errors.Is(err, ErrPatchNoMatch) || !strings.Contains(err.Error(), "old phrase") {
		t.Fatalf("err = %v", err)
	}
}

// Patches apply in order across every text of the system prompt, each to
// the result of the one before; a patch that finds nothing anywhere is an
// error that names it.
func TestApplyPatches(t *testing.T) {
	texts := []string{"You help Ada. Be formal.", "Ada is on the Pro plan. Be formal."}
	got, err := ApplyPatches(texts, []Patch{{Find: "Be formal.", Replace: "Be friendly."}, {Find: "friendly", Replace: "warm"}, {Find: " Pro", Replace: ""}})
	want := []string{"You help Ada. Be warm.", "Ada is on the plan. Be warm."}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, %v", got, err)
	}
	if texts[0] != "You help Ada. Be formal." {
		t.Error("the input was modified")
	}

	// Found in one text only: still a match.
	if got, err := ApplyPatches(texts, []Patch{{Find: "Pro plan", Replace: "Team plan"}}); err != nil || got[0] != texts[0] || got[1] != "Ada is on the Team plan. Be formal." {
		t.Errorf("got %q, %v", got, err)
	}
	for name, tt := range map[string]struct {
		texts   []string
		patches []Patch
	}{
		"no occurrence":            {texts, []Patch{{Find: "Be rude.", Replace: "x"}}},
		"second patch has nothing": {texts, []Patch{{Find: "Ada", Replace: "Bob"}, {Find: "Ada", Replace: "Eve"}}},
		"no system prompt":         {nil, []Patch{{Find: "a", Replace: "b"}}},
		"case differs":             {texts, []Patch{{Find: "be formal.", Replace: "x"}}},
	} {
		if _, err := ApplyPatches(tt.texts, tt.patches); !errors.Is(err, ErrPatchNoMatch) {
			t.Errorf("%s: err = %v, want ErrPatchNoMatch", name, err)
		}
	}
	if got, err := ApplyPatches(texts, nil); err != nil || !reflect.DeepEqual(got, texts) {
		t.Errorf("no patches: %q, %v", got, err)
	}
}

// TC-071: the prompt fingerprint ignores whitespace, changes with a word,
// and is "none" for an empty prompt (AC5.2.3).
func TestPromptFingerprint(t *testing.T) {
	base := PromptFingerprint("You are a careful assistant.\nAnswer briefly.")
	if len(base) != 12 || strings.Trim(base, "0123456789abcdef") != "" {
		t.Fatalf("fingerprint %q is not 12 lower-case hex characters", base)
	}
	for _, same := range []string{
		"You are a careful assistant. Answer briefly.",
		"  You are a   careful assistant.\r\n\r\n\tAnswer briefly.  ",
		"You are a careful assistant. Answer briefly.",
	} {
		if got := PromptFingerprint(same); got != base {
			t.Errorf("%q: fingerprint %s, want %s (whitespace only differs)", same, got, base)
		}
	}
	for _, other := range []string{
		"You are a careless assistant. Answer briefly.",
		"you are a careful assistant. Answer briefly.",
		"You are a careful assistant.Answer briefly.",
	} {
		if got := PromptFingerprint(other); got == base {
			t.Errorf("%q: same fingerprint as a different prompt", other)
		}
	}
	for _, empty := range []string{"", " ", "\n\t \r\n"} {
		if got := PromptFingerprint(empty); got != NoPrompt {
			t.Errorf("fingerprint of %q = %q, want %q", empty, got, NoPrompt)
		}
	}
	if NoPrompt != "none" {
		t.Errorf("NoPrompt = %q", NoPrompt)
	}
	// Pinned, so a change to the algorithm cannot slip through: it would
	// orphan every fingerprint already in a store.
	if got, want := PromptFingerprint("hello world"), "b94d27b9934d"; got != want {
		t.Errorf("fingerprint of \"hello world\" = %s, want %s", got, want)
	}
}
