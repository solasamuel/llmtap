package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
)

// agentTurn sends one request the way Claude Code does when it is signed
// in: a bearer token, a streamed Messages call with tools.
func agentTurn(t *testing.T, r *recording, token, model string, messages []map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"model": model, "max_tokens": 4096, "stream": true, "system": "You are a coding agent.",
		"tools":    []map[string]any{{"name": "bash", "description": "Run a command.", "input_schema": map[string]any{"type": "object"}}},
		"messages": messages,
	})
	req, err := http.NewRequest(http.MethodPost, "http://"+r.addr+"/v1/messages?beta=true", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("content-type", "application/json")
	resp, err := perfClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	return string(out)
}

// agentSession plays turns of one conversation, each request the one
// before plus the answer and a tool result.
func agentSession(t *testing.T, r *recording, token, model, topic string, turns int) {
	t.Helper()
	msgs := []map[string]any{{"role": "user", "content": topic + ": list the files"}}
	for i := range turns {
		if got := agentTurn(t, r, token, model, msgs); !strings.Contains(got, "message_stop") {
			t.Fatalf("turn %d: the stream did not come through whole:\n%s", i+1, got)
		}
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": fmt.Sprintf("%s step %d", topic, i+1)},
			map[string]any{"role": "user", "content": fmt.Sprintf("%s: go on (%d)", topic, i+1)})
	}
}

func listCases(t *testing.T, store string, args ...string) (int, string) {
	t.Helper()
	code, stdout, stderr := run(t, noEnv, append([]string{"cases", "--store", store, "--limit", "0"}, args...)...)
	if code != exit.OK {
		t.Fatalf("cases: exit %d\n%s", code, stderr)
	}
	var doc struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal([]byte(stdout), &doc)
	return doc.Total, stdout
}

// TC-176: an agent session signed in with a bearer token records through
// llmtap: every turn is proxied, every turn is captured, and the token is
// in neither the store nor the log (AC11.7.1).
func TestAgentSessionRecordsThroughTheProxy(t *testing.T) {
	token := "sk-" + "ant-oat01-" + strings.Repeat("Ag3ntT0k", 6)
	r := startRecording(t, nil)
	agentSession(t, r, token, "claude-opus-5-5", "repo", 4)
	log := r.stop()

	for _, req := range r.up.Requests() {
		if req.Header.Get("Authorization") != "Bearer "+token || req.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" || req.RawQuery != "beta=true" {
			t.Fatalf("the upstream did not get the request as sent: %v ?%s", req.Header, req.RawQuery)
		}
	}
	store := storeOf(t, r)
	if total, _ := listCases(t, store, "--json"); total != 4 || len(r.up.Requests()) != 4 {
		t.Errorf("%d cases from %d requests, want 4 of 4", total, len(r.up.Requests()))
	}
	raw, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"store": string(raw), "log": log} {
		if strings.Contains(text, token) || strings.Contains(text, "ant-oat01") {
			t.Errorf("the token is in the %s", name)
		}
	}
	// The stored case replays: it kept the headers a replay needs.
	_, stdout := listCases(t, store, "--json")
	if !strings.Contains(stdout, "claude-opus-5-5") {
		t.Errorf("cases:\n%s", stdout)
	}
}

// TC-177 at the command line: --capture-model and --capture-rate.
func TestCaptureFilters(t *testing.T) {
	r := startRecording(t, nil, "--capture-model", "claude-a", "--capture-rate", "0.1")
	c := perfClient()
	send := func(model string, i int) {
		body := fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":[{"role":"user","content":"question %d"}]}`, model, i)
		resp, err := c.Post("http://"+r.addr+"/v1/messages", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	for i := range 400 {
		send("claude-a", i)
		if i%8 == 0 {
			send("claude-b", i)
		}
	}
	log := r.stop()
	store := storeOf(t, r)
	total, _ := listCases(t, store, "--json")
	other, _ := listCases(t, store, "--json", "--model", "claude-b")
	if other != 0 || total < 15 || total > 75 {
		t.Errorf("%d cases stored (%d of the other model); want about 40 of 400, all claude-a", total, other)
	}
	if !strings.Contains(log, "filter") || len(r.up.Requests()) != 450 {
		t.Errorf("%d requests proxied; the summary does not count the filtered ones:\n%s", len(r.up.Requests()), lastLines(log, 4))
	}
	for _, bad := range [][]string{{"--capture-rate", "0"}, {"--capture-rate", "1.5"}, {"--capture-rate", "x"}, {"--capture-model", "[bad"}} {
		args := append([]string{"record", "--upstream", "http://127.0.0.1:9", "--store", filepath.Join(t.TempDir(), "c.db"), "--state-dir", t.TempDir()}, bad...)
		if code, _, _ := run(t, noEnv, args...); code != exit.Usage {
			t.Errorf("%v: exit %d, want 2", bad, code)
		}
	}
}

// TC-178 at the command line: cases groups the turns of a conversation,
// and replay --last-turn sends only the last of each.
func TestConversationsAndLastTurn(t *testing.T) {
	rec := startRecording(t, nil)
	agentSession(t, rec, "tok", "claude-opus-5-5", "alpha", 4)
	agentSession(t, rec, "tok", "claude-opus-5-5", "beta", 4)
	rec.stop()
	store := storeOf(t, rec)

	code, stdout, stderr := run(t, noEnv, "cases", "--store", store, "--conversations")
	if code != exit.OK || strings.Count(stdout, "conversation ") != 2 || strings.Count(stdout, "4 turns") != 2 {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	_, js := listCases(t, store, "--conversations", "--json")
	var doc struct {
		Conversations []struct {
			Turns int     `json:"turns"`
			Cases []int64 `json:"cases"`
		} `json:"conversations"`
	}
	if err := json.Unmarshal([]byte(js), &doc); err != nil || len(doc.Conversations) != 2 || doc.Conversations[0].Turns != 4 || len(doc.Conversations[1].Cases) != 4 {
		t.Errorf("%v\n%s", err, js)
	}

	up := fakellm.New(t)
	args := []string{"replay", "--store", store, "--state-dir", filepath.Join(t.TempDir(), "state"), "--replay-upstream", up.URL, "--model", "claude-sonnet-5-5", "--last-turn"}
	env := envOf(map[string]string{"ANTHROPIC_API_KEY": replayAnthropicKey})
	if code, stdout, stderr := run(t, env, args...); code != exit.OK || len(up.Requests()) != 2 {
		t.Fatalf("exit %d, %d requests, want the 2 last turns\n%s\n%s", code, len(up.Requests()), stdout, stderr)
	}
	for _, req := range up.Requests() {
		if !strings.Contains(string(req.Body), "go on (3)") {
			t.Errorf("not a last turn:\n%s", req.Body)
		}
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
