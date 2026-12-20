package platform

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/sse"
)

// TC-179: each platform's URL shape is recognised, with the model where
// that platform puts it (AC11.8.1).
func TestDetect(t *testing.T) {
	for name, tc := range map[string]struct {
		host, path string
		want       Info
		ok         bool
	}{
		"bedrock invoke":        {"bedrock-runtime.us-east-1.amazonaws.com", "/model/us.anthropic.claude-opus-5-5-v1:0/invoke", Info{Name: Bedrock, Model: "us.anthropic.claude-opus-5-5-v1:0", Rewrite: true}, true},
		"bedrock escaped id":    {"bedrock-runtime.us-east-1.amazonaws.com", "/model/us.anthropic.claude-opus-5-5-v1%3A0/invoke", Info{Name: Bedrock, Model: "us.anthropic.claude-opus-5-5-v1:0", Rewrite: true}, true},
		"bedrock stream":        {"127.0.0.1:8787", "/model/global.anthropic.claude-opus-5-5/invoke-with-response-stream", Info{Name: Bedrock, Model: "global.anthropic.claude-opus-5-5", Rewrite: true, Stream: true, EventStream: true}, true},
		"bedrock messages":      {"bedrock-mantle.us-east-1.api.aws", "/anthropic/v1/messages", Info{Name: Bedrock}, true},
		"vertex":                {"aiplatform.googleapis.com", "/v1/projects/p-1/locations/global/publishers/anthropic/models/claude-opus-5-5:rawPredict", Info{Name: Vertex, Model: "claude-opus-5-5", Rewrite: true}, true},
		"vertex stream":         {"us-east5-aiplatform.googleapis.com", "/v1/projects/p-1/locations/us-east5/publishers/anthropic/models/claude-haiku-4-5@20251001:streamRawPredict", Info{Name: Vertex, Model: "claude-haiku-4-5@20251001", Rewrite: true, Stream: true}, true},
		"foundry":               {"my-res.services.ai.azure.com", "/anthropic/v1/messages", Info{Name: Foundry}, true},
		"claude platform, aws":  {"aws-external-anthropic.us-west-2.api.aws", "/v1/messages", Info{Name: AWS}, true},
		"first party":           {"api.anthropic.com", "/v1/messages", Info{}, false},
		"a gateway":             {"llm.internal.example", "/v1/messages", Info{}, false},
		"bedrock converse":      {"bedrock-runtime.us-east-1.amazonaws.com", "/model/us.anthropic.claude-opus-5-5-v1:0/converse", Info{}, false},
		"another vertex vendor": {"aiplatform.googleapis.com", "/v1/projects/p/locations/global/publishers/google/models/gemini:rawPredict", Info{}, false},
		"vertex other verb":     {"aiplatform.googleapis.com", "/v1/projects/p/locations/global/publishers/anthropic/models/claude-opus-5-5:countTokens", Info{}, false},
	} {
		got, ok := Detect(tc.host, tc.path)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: %+v, %v; want %+v, %v", name, got, ok, tc.want, tc.ok)
		}
	}
	for path, want := range map[string]bool{
		"/model/x/invoke": true, "/model/x/invoke-with-response-stream": true, "/model/x/converse": false,
		"/v1/projects/p/locations/l/publishers/anthropic/models/m:rawPredict": true, "/v1/messages": false, "/model//invoke": false,
	} {
		if got := Matches("POST", path); got != want {
			t.Errorf("Matches(POST, %s) = %v", path, got)
		}
	}
	if Matches("GET", "/model/x/invoke") {
		t.Error("a GET is not a generation call")
	}
}

// AC11.8.1: a platform request becomes the first-party request it stands
// for: the model from the path, the platform's version field gone, betas
// moved to where the Claude API takes them.
func TestFirstPartyRequest(t *testing.T) {
	body := `{"anthropic_version":"bedrock-2023-05-31","anthropic_beta":["beta-one-2026-01-01"],"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	out, betas, err := FirstPartyRequest(Info{Name: Bedrock, Model: "us.anthropic.claude-opus-5-5-v1:0", Rewrite: true, Stream: true}, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	_ = json.Unmarshal(out, &got)
	_ = json.Unmarshal([]byte(`{"model":"us.anthropic.claude-opus-5-5-v1:0","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`), &want)
	if !reflect.DeepEqual(got, want) || len(betas) != 1 || betas[0] != "beta-one-2026-01-01" {
		t.Errorf("%s, betas %v", out, betas)
	}
	// A body-carried model is kept as sent; nothing is rewritten.
	same := `{"model":"anthropic.claude-opus-5-5","max_tokens":8,"messages":[]}`
	if out, _, _ := FirstPartyRequest(Info{Name: Bedrock}, []byte(same)); string(out) != same {
		t.Errorf("rewritten: %s", out)
	}
	if _, _, err := FirstPartyRequest(Info{Name: Vertex, Model: "m", Rewrite: true}, []byte(`[1]`)); err == nil {
		t.Error("a body that is not an object was accepted")
	}
}

// TC-180: the AWS event-stream framing decodes to the events it carries,
// and anything else is refused whole (AC11.8.2).
func TestEventStream(t *testing.T) {
	events := []sse.Event{
		{Event: "message_start", Data: `{"type":"message_start","message":{"id":"msg_1"}}`},
		{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`},
		{Event: "message_stop", Data: `{"type":"message_stop"}`},
	}
	wire := EncodeEventStream(events)
	got, err := DecodeEventStream(wire)
	if err != nil || !reflect.DeepEqual(got, events) {
		t.Fatalf("%+v, %v", got, err)
	}
	for name, bad := range map[string][]byte{
		"truncated":        wire[:len(wire)-7],
		"a flipped byte":   flip(wire, len(wire)/2),
		"a flipped length": flip(wire, 2),
		"not a stream":     []byte(`{"type":"message"}`),
		"sse text":         []byte("event: message_start\ndata: {}\n\n"),
		"trailing junk":    append(append([]byte(nil), wire...), 1, 2, 3),
	} {
		if events, err := DecodeEventStream(bad); err == nil {
			t.Errorf("%s: decoded to %d events", name, len(events))
		}
	}
	// An exception from the service ends the stream: it is not an answer.
	if _, err := DecodeEventStream(append(append([]byte(nil), wire...), encodeException("throttlingException", `{"message":"slow down"}`)...)); err == nil || !strings.Contains(err.Error(), "throttlingException") {
		t.Errorf("exception: %v", err)
	}
	if got, err := DecodeEventStream(nil); err != nil || len(got) != 0 {
		t.Errorf("empty: %v, %v", got, err)
	}
}

func flip(b []byte, i int) []byte {
	out := append([]byte(nil), b...)
	out[i] ^= 0xff
	return out
}
