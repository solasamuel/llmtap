package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
	"github.com/solasamuel/llmtap/internal/platform"
	"github.com/solasamuel/llmtap/internal/sse"
)

const (
	bedrockID   = "us.anthropic.claude-opus-5-5-v1:0"
	awsCanary   = "CANARY-AWS-SIGNATURE-5c1e"
	cloudCanary = "CANARY-CLOUD-TOKEN-9d2b"
)

func platformPost(t *testing.T, r *recording, path, body string, headers map[string]string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://"+r.addr+path, strings.NewReader(body))
	req.Header.Set("content-type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := perfClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d, %v", path, resp.StatusCode, err)
	}
}

// platformSession records one Bedrock call, one Bedrock stream, one
// Vertex call, one Vertex stream and one stream in a framing nobody knows.
func platformSession(t *testing.T) (*recording, string) {
	t.Helper()
	r := startRecording(t, nil)
	message := fakellm.AnthropicMessage("Order 7 has shipped.")
	var events []sse.Event
	for _, c := range fakellm.AnthropicStream("Order 7 has shipped.") {
		parsed, err := sse.Parse(strings.NewReader(c.Data))
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, parsed...)
	}
	r.up.Respond(func(req fakellm.Request) *fakellm.Response {
		switch {
		case strings.HasSuffix(req.Path, "/invoke-with-response-stream") && strings.Contains(string(req.Body), "unknown framing"):
			return &fakellm.Response{Header: http.Header{"Content-Type": {"application/x-something-new"}}, Body: []byte("\x00\x01frame\x02")}
		case strings.HasSuffix(req.Path, "/invoke-with-response-stream"):
			return &fakellm.Response{Header: http.Header{"Content-Type": {"application/vnd.amazon.eventstream"}}, Body: platform.EncodeEventStream(events)}
		case strings.HasSuffix(req.Path, ":streamRawPredict"):
			return &fakellm.Response{Chunks: fakellm.AnthropicStream("Order 7 has shipped.")}
		default:
			return &fakellm.Response{Body: message}
		}
	})
	aws := map[string]string{
		"Authorization":        "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/20261220/us-east-1/bedrock/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + awsCanary,
		"X-Amz-Date":           "20261220T120000Z",
		"X-Amz-Security-Token": awsCanary + "-session",
	}
	gcp := map[string]string{"Authorization": "Bearer ya29." + cloudCanary}
	body := func(version, q string) string {
		return `{"anthropic_version":"` + version + `","max_tokens":64,"system":"You track orders.","messages":[{"role":"user","content":"` + q + `"}]}`
	}
	platformPost(t, r, "/model/"+bedrockID+"/invoke", body("bedrock-2023-05-31", "Where is order 7?"), aws)
	r.settle(1)
	platformPost(t, r, "/model/"+bedrockID+"/invoke-with-response-stream", body("bedrock-2023-05-31", "Stream: where is order 7?"), aws)
	r.settle(2)
	platformPost(t, r, "/model/"+bedrockID+"/invoke-with-response-stream", body("bedrock-2023-05-31", "unknown framing"), aws)
	vertex := "/v1/projects/p-1/locations/global/publishers/anthropic/models/claude-opus-5-5"
	platformPost(t, r, vertex+":rawPredict", body("vertex-2023-10-16", "Vertex: where is order 7?"), gcp)
	r.settle(3)
	platformPost(t, r, vertex+":streamRawPredict", body("vertex-2023-10-16", "Vertex stream: where is order 7?"), gcp)
	return r, r.stop()
}

// TC-179, TC-180 and TC-181: platform calls become Anthropic cases with
// the platform recorded; their streams reassemble to what a plain call
// returns, or are skipped whole; and no credential is kept (AC11.8.1-3).
func TestPlatformTrafficIsRecorded(t *testing.T) {
	r, log := platformSession(t)
	store := storeOf(t, r)

	for _, req := range r.up.Requests() {
		if auth := req.Header.Get("Authorization"); !strings.Contains(auth, awsCanary) && !strings.Contains(auth, cloudCanary) {
			t.Fatalf("the upstream did not get the credential as sent: %q", auth)
		}
		if strings.Contains(string(req.Body), `"model"`) || !strings.Contains(string(req.Body), "anthropic_version") {
			t.Fatalf("the upstream did not get the body as sent:\n%s", req.Body)
		}
	}
	_, js := listCases(t, store, "--json")
	var doc struct {
		Cases []struct {
			ID       int64  `json:"id"`
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Platform string `json:"platform"`
		} `json:"cases"`
	}
	if err := json.Unmarshal([]byte(js), &doc); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, c := range doc.Cases {
		got[c.Provider+" "+c.Platform+" "+c.Model]++
	}
	if len(doc.Cases) != 4 || got["anthropic bedrock "+bedrockID] != 2 || got["anthropic vertex claude-opus-5-5"] != 2 {
		t.Fatalf("cases: %v\n%s", got, js)
	}
	if !strings.Contains(log, "undecodable 1") {
		t.Errorf("the stream in an unknown framing was not counted as undecodable:\n%s", lastLines(log, 6))
	}
	// Each stream reassembled to the answer its plain call got.
	for _, id := range []string{"2", "4"} {
		_, stdout, _ := run(t, noEnv, "cases", "show", id, "--store", store, "--json")
		var c struct {
			Endpoint string `json:"endpoint"`
			Stream   bool   `json:"stream"`
			Request  struct {
				Model   string `json:"model"`
				Version string `json:"anthropic_version"`
			} `json:"request"`
			Output struct {
				Blocks []struct{ Text string } `json:"blocks"`
			} `json:"output"`
		}
		if err := json.Unmarshal([]byte(stdout), &c); err != nil {
			t.Fatal(err)
		}
		if !c.Stream || c.Endpoint != "/v1/messages" || c.Request.Model == "" || c.Request.Version != "" || len(c.Output.Blocks) != 1 || c.Output.Blocks[0].Text != "Order 7 has shipped." {
			t.Errorf("case %s: %+v", id, c)
		}
	}
	raw, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"store": string(raw), "log": log} {
		for _, canary := range []string{awsCanary, cloudCanary, "AKIAEXAMPLE"} {
			if strings.Contains(text, canary) {
				t.Errorf("%s is in the %s", canary, name)
			}
		}
	}
	// A partner platform sets its own prices: the cost is unknown.
	_, stdout, _ := run(t, noEnv, "cases", "show", "1", "--store", store)
	if !strings.Contains(stdout, "bedrock") || !strings.Contains(stdout, "unknown") {
		t.Errorf("cases show:\n%s", stdout)
	}
}

// TC-182: a platform case replays against the Claude API under a model
// mapping, and without one is skipped with a reason that names its id
// (AC11.8.3).
func TestPlatformCaseReplaysWithAModelMapping(t *testing.T) {
	r, _ := platformSession(t)
	store := storeOf(t, r)
	up := fakellm.New(t)
	env := envOf(map[string]string{"ANTHROPIC_API_KEY": replayAnthropicKey})
	replay := func(args ...string) (int, string, string) {
		return run(t, env, append([]string{"replay", "--store", store, "--state-dir", filepath.Join(t.TempDir(), "state"), "--replay-upstream", up.URL}, args...)...)
	}

	// No mapping at all: nothing can be sent, and the ids are named.
	code, _, stderr := replay("--baseline")
	if code != exit.Usage || !strings.Contains(stderr, bedrockID) || !strings.Contains(stderr, "--model-map") || len(up.Requests()) != 0 {
		t.Fatalf("unmapped: exit %d, %d requests\n%s", code, len(up.Requests()), stderr)
	}
	// One id mapped: those cases go to the Claude API; the others are skipped by name.
	code, stdout, stderr := replay("--baseline", "--model-map", bedrockID+"=claude-opus-5-5")
	if code != exit.OK || len(up.Requests()) != 2 {
		t.Fatalf("mapped: exit %d, %d requests\n%s\n%s", code, len(up.Requests()), stdout, stderr)
	}
	for _, req := range up.Requests() {
		var body map[string]any
		_ = json.Unmarshal(req.Body, &body)
		if req.Path != "/v1/messages" || body["model"] != "claude-opus-5-5" || body["anthropic_version"] != nil || req.Header.Get("X-Api-Key") != replayAnthropicKey || req.Header.Get("Anthropic-Version") == "" {
			t.Errorf("not a first-party request: %s %v", req.Path, body)
		}
	}
	for _, want := range []string{"captured on bedrock", "Claude API", "claude-opus-5-5", "Skipped", "no model mapping"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the report lacks %q:\n%s", want, stdout)
		}
	}
	// --model names the model for every case, so no mapping is needed.
	before := len(up.Requests())
	if code, _, stderr := replay("--model", "claude-sonnet-5-5"); code != exit.OK || len(up.Requests())-before != 4 {
		t.Errorf("--model: exit %d, %d requests\n%s", code, len(up.Requests())-before, stderr)
	}
	for _, bad := range []string{"no-equals", "=claude-opus-5-5", "a="} {
		if code, _, _ := replay("--baseline", "--model-map", bad); code != exit.Usage {
			t.Errorf("--model-map %q: exit %d, want 2", bad, code)
		}
	}
}
