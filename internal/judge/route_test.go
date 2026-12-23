package judge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/model"
)

// TC-256, the parsing: `route:NAME[/MODEL]` names a judge on a configured
// route. It speaks Chat Completions; the model is optional, since a
// single-model server serves whatever it has loaded (AC14.6.1).
func TestParseRouteJudge(t *testing.T) {
	for in, want := range map[string]Model{
		"route:local":            {Provider: "openai", Route: "local"},
		"route:local/qwen3.5-4b": {Provider: "openai", Route: "local", Name: "qwen3.5-4b"},
		"route:box-2/org/model":  {Provider: "openai", Route: "box-2", Name: "org/model"},
	} {
		got, err := ParseModel(in)
		if err != nil || got != want {
			t.Errorf("ParseModel(%q) = %+v, %v; want %+v", in, got, err, want)
		}
		if got.String() != in {
			t.Errorf("%q is written back as %q", in, got.String())
		}
		if again, err := ParseModel(got.String()); err != nil || again != got {
			t.Errorf("%q does not read back: %+v, %v", got.String(), again, err)
		}
	}
	for _, bad := range []string{"route:", "route:/model", "route:Not A Route", "route:local/"} {
		if m, err := ParseModel(bad); err == nil {
			t.Errorf("ParseModel(%q) = %+v, want an error", bad, m)
		}
	}
	// A provider judge is what it was.
	if m, err := ParseModel("anthropic:claude-haiku-5-5"); err != nil || m.Route != "" || m.String() != "anthropic:claude-haiku-5-5" {
		t.Errorf("provider judge: %+v, %v", m, err)
	}
}

// TC-256, the request: a route judge is asked for the verdict through
// response_format with the verdict JSON schema, as any Chat Completions
// judge is; no model is named unless one was given (AC14.6.1).
func TestRouteJudgeRequest(t *testing.T) {
	for _, m := range []Model{{Provider: "openai", Route: "local"}, {Provider: "openai", Route: "local", Name: "qwen"}} {
		req, err := BuildRequest(m, "the prompt", true)
		if err != nil {
			t.Fatal(err)
		}
		if req.Endpoint != "/v1/chat/completions" {
			t.Errorf("endpoint %q", req.Endpoint)
		}
		var body struct {
			Model          *string `json:"model"`
			ResponseFormat struct {
				Type       string `json:"type"`
				JSONSchema struct {
					Schema json.RawMessage `json:"schema"`
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body.ResponseFormat.Type != "json_schema" || string(body.ResponseFormat.JSONSchema.Schema) != verdictSchema {
			t.Errorf("response_format: %s", req.Body)
		}
		if (body.Model != nil) != (m.Name != "") || (body.Model != nil && *body.Model != m.Name) {
			t.Errorf("model for %+v: %s", m, req.Body)
		}
	}
}

// TC-258: the largest judge prompt of a run is estimated and compared
// with the judge's context size, leaving room for the verdict. A prompt
// of 9,000 tokens does not fit a 4,096-token context, and the error
// names both numbers; with a budget of 3,000 tokens the section budgets
// are scaled down in proportion and the same pair fits (AC14.6.3).
func TestJudgeContextPreflight(t *testing.T) {
	pair := func(request, answer int) Input {
		return Input{
			Request:  model.Conversation{Messages: []model.Message{{Role: "user", Content: text(strings.Repeat("r", request))}}},
			Original: out(strings.Repeat("o", answer)), New: out("short"),
		}
	}
	small := pair(4, 4)
	base := LargestPrompt([]Input{small}, Limits{})
	// Under the default budgets (6,000 for the request, 4,000 an answer)
	// nothing is cut: 5,000 tokens of request and the rest as an answer.
	big := pair(4+4*5000, 4+4*(9000-base-5000))
	if got := LargestPrompt([]Input{small, big, small}, Limits{}); got != 9000 {
		t.Fatalf("the largest prompt is estimated at %d tokens, want 9000 (the small one is %d)", got, base)
	}
	err := CheckContext(9000, 4096)
	if err == nil || !strings.Contains(err.Error(), "9000") || !strings.Contains(err.Error(), "4096") {
		t.Fatalf("a 9000-token prompt against a 4096-token context: %v", err)
	}

	scaled := ScaleLimits(3000)
	if scaled.ContextTokens+2*scaled.OutputTokens > 3000 || scaled.ContextTokens < 1200 || scaled.OutputTokens < 800 ||
		scaled.ContextTokens*DefaultLimits.OutputTokens/DefaultLimits.ContextTokens != scaled.OutputTokens {
		t.Errorf("3000 tokens scaled to %+v, want the default proportions", scaled)
	}
	fits := LargestPrompt([]Input{small, big}, scaled)
	if fits > 3000+base {
		t.Errorf("the scaled prompt is %d tokens", fits)
	}
	if err := CheckContext(fits, 4096); err != nil {
		t.Errorf("the scaled prompt (%d tokens) does not fit: %v", fits, err)
	}
	// Room is kept for the verdict: a prompt that fills the context
	// leaves none.
	if CheckContext(4096-VerdictRoom, 4096) != nil || CheckContext(4096-VerdictRoom+1, 4096) == nil {
		t.Error("the room for the verdict is not kept")
	}
	// No budget: the budgets of the design. An unknown context size
	// cannot refuse anything.
	if ScaleLimits(0) != DefaultLimits || CheckContext(9000, 0) != nil {
		t.Error("no budget or no context size changed something")
	}
	// A budget above the design's is not a way to grow the prompt.
	if ScaleLimits(50000) != DefaultLimits {
		t.Errorf("a larger budget: %+v", ScaleLimits(50000))
	}
}

// The labelled pairs have a fingerprint, so that a record of a
// judge-check says which pairs it was measured on (AC14.6.4).
func TestCalibrationFingerprint(t *testing.T) {
	sum := CalibrationSHA256()
	if len(sum) != 64 || sum != CalibrationSHA256() {
		t.Errorf("fingerprint %q", sum)
	}
}
