package judge

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/provider"
)

var ctx = context.Background()

const (
	okVerdict  = `{"outcome":"equivalent","score":0.9,"reason":"Same answer in other words."}`
	badVerdict = `I think they are about the same.`
)

// newJudge is a judge that talks to a fake provider.
func newJudge(t *testing.T, m Model) (*Judge, *fakellm.Server) {
	t.Helper()
	up := fakellm.New(t)
	base, _ := url.Parse(up.URL)
	return &Judge{
		Client: &provider.Client{
			BaseURL: map[string]*url.URL{"anthropic": base, "openai": base},
			Keys:    map[string]string{"anthropic": "test-anthropic-key", "openai": "test-openai-key"},
			Timeout: 5 * time.Second, Retries: -1,
		},
		Adapters: adapter.Registry{anthropic.Adapter{}, openai.Adapter{}},
		Model:    m,
		Price:    func(string, model.Usage) (float64, bool) { return 0.001, true },
	}, up
}

var haiku = Model{Provider: "anthropic", Name: "claude-haiku-5-5"}

// replies scripts the fake's answers to judge calls, in order; the last
// one repeats.
func replies(up *fakellm.Server, texts ...string) {
	n := 0
	up.Respond(func(fakellm.Request) *fakellm.Response {
		text := texts[min(n, len(texts)-1)]
		n++
		return &fakellm.Response{Body: fakellm.AnthropicMessage(text)}
	})
}

// TC-103: one judge call, as the provider sees it (AC7.1.2).
func TestJudgeCallsTheConfiguredModel(t *testing.T) {
	j, up := newJudge(t, haiku)
	replies(up, okVerdict)
	res, err := j.Judge(ctx, fixture())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusOK || res.Outcome != Equivalent || res.Score != 0.9 || res.Reason != "Same answer in other words." || res.Source != SourceJudge ||
		res.Calls != 1 || !res.CostKnown || res.CostUSD != 0.001 || res.Raw != okVerdict || res.Error != "" {
		t.Errorf("result: %+v", res)
	}
	reqs := up.Requests()
	if len(reqs) != 1 || reqs[0].Path != "/v1/messages" || reqs[0].Header.Get("X-Api-Key") != "test-anthropic-key" || reqs[0].Header.Get("Anthropic-Version") == "" {
		t.Fatalf("requests: %+v", reqs)
	}
	var body struct {
		Model    string
		Messages []struct{ Content string }
		Config   struct{ Format struct{ Type string } } `json:"output_config"`
	}
	if err := json.Unmarshal(reqs[0].Body, &body); err != nil || body.Model != "claude-haiku-5-5" || body.Config.Format.Type != "json_schema" {
		t.Errorf("request: %s", reqs[0].Body)
	}
	if got := body.Messages[0].Content; got != Render(fixture(), Limits{}) {
		t.Errorf("the judge was sent something other than the rendered prompt:\n%s", got)
	}

	// An OpenAI judge goes to its own endpoint with its own credential.
	j, up = newJudge(t, Model{Provider: "openai", Name: "gpt-4o-mini"})
	j.PinTemperature = true
	up.Respond(func(fakellm.Request) *fakellm.Response { return &fakellm.Response{Body: fakellm.OpenAIChat(okVerdict)} })
	if res, err := j.Judge(ctx, fixture()); err != nil || res.Outcome != Equivalent {
		t.Fatalf("%+v, %v", res, err)
	}
	req := up.Requests()[0]
	if req.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer test-openai-key" || !strings.Contains(string(req.Body), `"temperature":0`) || !strings.Contains(string(req.Body), `"response_format"`) {
		t.Errorf("openai judge request: %s %s", req.Path, req.Body)
	}
}

// A judge that thinks first: only the visible text is read.
func TestThinkingInTheJudgeReplyIsIgnored(t *testing.T) {
	j, up := newJudge(t, haiku)
	up.Respond(func(fakellm.Request) *fakellm.Response {
		return &fakellm.Response{Body: []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5","stop_reason":"end_turn",
"content":[{"type":"thinking","thinking":"{\"outcome\":\"regressed\",\"score\":0,\"reason\":\"draft\"}","signature":"sig"},
{"type":"text","text":"{\"outcome\":\"improved\",\"score\":1,\"reason\":\"Adds the date.\"}"}],
"usage":{"input_tokens":900,"output_tokens":40}}`)}
	})
	res, err := j.Judge(ctx, fixture())
	if err != nil || res.Outcome != Improved || res.Reason != "Adds the date." || strings.Contains(res.Raw, "draft") {
		t.Errorf("%+v, %v", res, err)
	}
}

// TC-108: a reply that is not a verdict is asked for again, twice at
// most; after that the case is a judge error, which is not a verdict
// (AC7.2.2).
func TestInvalidVerdictsRetryThenError(t *testing.T) {
	j, up := newJudge(t, haiku)
	replies(up, badVerdict, `{"outcome":"better","score":2,"reason":""}`, okVerdict)
	res, err := j.Judge(ctx, fixture())
	if err != nil || res.Status != StatusOK || res.Outcome != Equivalent || res.Calls != 3 || len(up.Requests()) != 3 {
		t.Fatalf("garbage twice then valid: %+v, %v, %d requests", res, err, len(up.Requests()))
	}
	// Every call is paid for, valid or not.
	if !res.CostKnown || res.CostUSD < 0.003-1e-12 || res.CostUSD > 0.003+1e-12 {
		t.Errorf("cost %v, want 3 calls' worth", res.CostUSD)
	}

	j, up = newJudge(t, haiku)
	replies(up, badVerdict)
	res, err = j.Judge(ctx, fixture())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusError || res.Outcome != "" || res.Score != 0 || res.Source != "" || res.Calls != 3 || len(up.Requests()) != 3 {
		t.Errorf("garbage three times: %+v, %d requests", res, len(up.Requests()))
	}
	if !strings.Contains(res.Error, "3 replies") || !strings.Contains(res.Error, "no verdict") || res.Raw != badVerdict {
		t.Errorf("error %q, raw %q", res.Error, res.Raw)
	}
}

// A reply that was refused or cut short is not searched for a verdict,
// and asking again would only cost more.
func TestRefusedOrTruncatedRepliesAreJudgeErrors(t *testing.T) {
	for stop, want := range map[string]string{"refusal": "refused", "max_tokens": "cut short"} {
		j, up := newJudge(t, haiku)
		up.Respond(func(fakellm.Request) *fakellm.Response {
			return &fakellm.Response{Body: []byte(`{"id":"m","type":"message","role":"assistant","model":"m","stop_reason":"` + stop + `",
"content":[{"type":"text","text":"{\"outcome\":\"equivalent\",\"score\":1,\"reason\":\"ok\"}"}],"usage":{"input_tokens":10,"output_tokens":5}}`)}
		})
		res, err := j.Judge(ctx, fixture())
		if err != nil || res.Status != StatusError || res.Outcome != "" || res.Calls != 1 || !strings.Contains(res.Error, want) {
			t.Errorf("%s: %+v, %v", stop, res, err)
		}
	}
}

func TestJudgeProviderFailures(t *testing.T) {
	// The provider says no: a judge error with the provider's reason, and
	// no second call (the client has its own retries for what passes).
	j, up := newJudge(t, haiku)
	up.Respond(func(fakellm.Request) *fakellm.Response {
		return &fakellm.Response{Status: 400, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"output_config: unknown model"}}`)}
	})
	res, err := j.Judge(ctx, fixture())
	if err != nil || res.Status != StatusError || res.Calls != 1 || len(up.Requests()) != 1 || !strings.Contains(res.Error, "unknown model") || !strings.Contains(res.Error, "rejected") {
		t.Errorf("400: %+v, %v", res, err)
	}
	// Nothing was billed that llmtap knows of: the cost is known and zero.
	if !res.CostKnown || res.CostUSD != 0 {
		t.Errorf("cost of a call that failed: %v, %v", res.CostUSD, res.CostKnown)
	}

	// A reply that is not a provider response at all.
	j, up = newJudge(t, haiku)
	up.Respond(func(fakellm.Request) *fakellm.Response {
		return &fakellm.Response{Body: []byte(`<html>gateway</html>`)}
	})
	if res, err := j.Judge(ctx, fixture()); err != nil || res.Status != StatusError || res.Calls != 3 {
		t.Errorf("not a response: %+v, %v", res, err)
	}

	// Cancelled: no verdict and no judge error; the case stays unjudged.
	j, up = newJudge(t, haiku)
	cctx, cancel := context.WithCancel(ctx)
	up.Respond(func(fakellm.Request) *fakellm.Response {
		cancel()
		return &fakellm.Response{Delay: 2 * time.Second, Body: fakellm.AnthropicMessage(okVerdict)}
	})
	if res, err := j.Judge(cctx, fixture()); err == nil {
		t.Errorf("cancelled: %+v", res)
	}

	// No price for the judge: the cost is unknown, not zero.
	j, up = newJudge(t, haiku)
	j.Price = nil
	replies(up, okVerdict)
	if res, _ := j.Judge(ctx, fixture()); res.CostKnown || res.CostUSD != 0 || res.Status != StatusOK {
		t.Errorf("no price: %+v", res)
	}
	j.Model = Model{Provider: "acme", Name: "m"}
	if _, err := j.Judge(ctx, fixture()); err == nil {
		t.Error("a judge with no request shape did not fail")
	}
}
