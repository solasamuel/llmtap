package anthropic

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/model"
)

func fixture(t *testing.T, name string) model.Case {
	t.Helper()
	req, err := os.ReadFile("testdata/wire/" + name + "/request.json")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := os.ReadFile("testdata/wire/" + name + "/response.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Adapter{}.Normalise(req, resp)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TC-157 runs over testdata/wire/current_features in TestIdentityRebuild.
// This adds what that cannot see: every feature is a parameter of the
// case, by the API's own name, so a report can say what a case used.
func TestCurrentRequestFeaturesAreParameters(t *testing.T) {
	c := fixture(t, "current_features")
	for _, name := range []string{"thinking", "output_config", "speed", "fallbacks", "context_management", "diagnostics", "betas", "cache_control", "max_tokens"} {
		if _, ok := c.Params[name]; !ok {
			t.Errorf("%s is not among the case's parameters", name)
		}
	}
	if len(c.Canonical.Tools) != 3 || c.Canonical.Tools[0].Type != "" || c.Canonical.Tools[1].Type != "web_search_20260318" {
		t.Errorf("tools: %+v", c.Canonical.Tools)
	}
	// A strict tool keeps its flags when rebuilt.
	req := build(t, c, model.Override{Model: ptr("claude-test-2")})
	if !strings.Contains(string(req), `"strict":true`) || !strings.Contains(string(req), `"eager_input_streaming":true`) {
		t.Errorf("tool flags lost:\n%s", req)
	}
}

// TC-158: a system message inside the conversation stays where it is and
// is flagged; a prompt override replaces the top-level prompt alone
// (AC11.2.2).
func TestSystemMessageInTheConversation(t *testing.T) {
	c := fixture(t, "system_in_conversation")
	msgs := c.Canonical.Messages
	if len(msgs) != 4 || msgs[2].Role != model.RoleSystem || msgs[2].Content[0].Text != "The customer is now verified. Order numbers may be read out." {
		t.Fatalf("messages: %+v", msgs)
	}
	if !slices.Contains(c.Canonical.ProviderFeatures, model.FeatureSystemInConversation) {
		t.Errorf("features %v lack %s", c.Canonical.ProviderFeatures, model.FeatureSystemInConversation)
	}
	if c.Canonical.SystemText() != "You are a support agent." {
		t.Errorf("system prompt %q: the in-conversation message is not part of it", c.Canonical.SystemText())
	}
	for name, o := range map[string]model.Override{
		"prompt": {Prompt: ptr("You are a sales agent.")},
		"patch":  {PromptPatch: []model.Patch{{Find: "support", Replace: "sales"}}},
	} {
		var got struct {
			System   string            `json:"system"`
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(build(t, c, o), &got); err != nil {
			t.Fatal(err)
		}
		var want struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(c.Request, &want); err != nil {
			t.Fatal(err)
		}
		var gotMsg, wantMsg any
		if len(got.Messages) == 4 {
			_ = json.Unmarshal(got.Messages[2], &gotMsg)
			_ = json.Unmarshal(want.Messages[2], &wantMsg)
		}
		if got.System != "You are a sales agent." || len(got.Messages) != 4 || !reflect.DeepEqual(gotMsg, wantMsg) {
			t.Errorf("%s: system %q, message 3 %s", name, got.System, got.Messages[2])
		}
	}
	// A patch that matches only the in-conversation message matches nothing.
	if _, err := (Adapter{}).BuildRequest(c, model.Override{PromptPatch: []model.Patch{{Find: "verified", Replace: "unknown"}}}); !errors.Is(err, model.ErrPatchNoMatch) {
		t.Errorf("a patch reached the conversation: %v", err)
	}
	// No flag without one.
	if plain := fixture(t, "text"); slices.Contains(plain.Canonical.ProviderFeatures, model.FeatureSystemInConversation) {
		t.Error("a plain conversation is flagged")
	}
}

// TC-159: a request that continues a server-held thread holds only the
// new messages, so it is not a case (AC11.2.3).
func TestThreadRequestsAreUnsupported(t *testing.T) {
	resp := `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`
	for _, thread := range []string{`"thread_01Abc"`, `{"id":"thread_01Abc"}`, `{}`} {
		req := `{"model":"claude-test-1","max_tokens":8,"thread":` + thread + `,"messages":[{"role":"user","content":"and then?"}]}`
		_, err := Adapter{}.Normalise([]byte(req), []byte(resp))
		if !errors.Is(err, adapter.ErrUnsupported) || adapter.Reason(err) != "thread" {
			t.Errorf("thread %s: %v (reason %q), want unsupported: thread", thread, err, adapter.Reason(err))
		}
	}
	if _, err := (Adapter{}).Normalise([]byte(`{"model":"m","max_tokens":8,"thread":null,"messages":[{"role":"user","content":"hi"}]}`), []byte(resp)); err != nil {
		t.Errorf("a null thread is no thread: %v", err)
	}
}

// AC11.2.4: a case that points at a file or a container held by the
// provider says so.
func TestExternalReferencesAreMarked(t *testing.T) {
	resp := `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`
	msg := func(block string) string {
		return `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":[` + block + `,{"type":"text","text":"go"}]}]}`
	}
	for name, tc := range map[string]struct {
		req  string
		want bool
	}{
		"file document":         {msg(`{"type":"document","source":{"type":"file","file_id":"file_01A"}}`), true},
		"file image":            {msg(`{"type":"image","source":{"type":"file","file_id":"file_01B"}}`), true},
		"container upload":      {msg(`{"type":"container_upload","file_id":"file_01C"}`), true},
		"file in a tool result": {`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"file","file_id":"file_01D"}}]}]}]}`, true},
		"container":             {`{"model":"m","max_tokens":8,"container":"container_01A","messages":[{"role":"user","content":"go"}]}`, true},
		"container object":      {`{"model":"m","max_tokens":8,"container":{"id":"container_01A"},"messages":[{"role":"user","content":"go"}]}`, true},
		"inline document":       {msg(`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}`), false},
		"url image":             {msg(`{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}`), false},
		"text naming a file":    {msg(`{"type":"text","text":"file_id is a field"}`), false},
	} {
		c, err := Adapter{}.Normalise([]byte(tc.req), []byte(resp))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := slices.Contains(c.Canonical.ProviderFeatures, model.FeatureExternalReference); got != tc.want {
			t.Errorf("%s: external reference %v, want %v", name, got, tc.want)
		}
	}
}

// AC11.4.1: the category of a refusal is read from stop_details.
func TestRefusalCategoryIsParsed(t *testing.T) {
	out, _, err := Adapter{}.ParseResponse([]byte(`{"type":"message","role":"assistant","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"x"}}`))
	if err != nil || out.StopReason != model.StopRefusal || out.StopCategory != "cyber" {
		t.Errorf("%+v, %v", out, err)
	}
	for _, details := range []string{`null`, `{}`, `"cyber"`, `{"category":7}`} {
		out, _, err := Adapter{}.ParseResponse([]byte(`{"type":"message","role":"assistant","content":[],"stop_reason":"refusal","stop_details":` + details + `}`))
		if err != nil || out.StopCategory != "" {
			t.Errorf("stop_details %s: %+v, %v", details, out, err)
		}
	}
}

// AC11.6.2: usage says which cache writes were one-hour ones and whether
// the request ran in fast mode, since both are priced differently.
func TestUsageCarriesWhatPricingNeeds(t *testing.T) {
	_, u, err := Adapter{}.ParseResponse([]byte(`{"type":"message","role":"assistant","content":[],"stop_reason":"end_turn",
		"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":300,"cache_read_input_tokens":40,
		"cache_creation":{"ephemeral_5m_input_tokens":100,"ephemeral_1h_input_tokens":200},"speed":"fast"}}`))
	if err != nil || u.CacheWriteTokens != 300 || u.CacheWrite1hTokens != 200 || !u.Fast {
		t.Errorf("%+v, %v", u, err)
	}
	_, u, _ = Adapter{}.ParseResponse([]byte(`{"type":"message","role":"assistant","content":[],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5,"speed":"standard"}}`))
	if u.Fast || u.CacheWrite1hTokens != 0 {
		t.Errorf("%+v", u)
	}
}
