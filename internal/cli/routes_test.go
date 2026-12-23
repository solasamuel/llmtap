package cli

import (
	"context"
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

// routedSession is a record session started from a configuration file
// with a route table.
type routedSession struct {
	*recording
	config, state string
}

// startRouted runs `llmtap record` with the given configuration, which
// must declare routes.
func startRouted(t *testing.T, config string, env map[string]string, args ...string) *routedSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &recording{t: t, cancel: cancel, done: make(chan int, 1), stderr: &syncBuffer{}}
	dir := t.TempDir()
	r.store = dir + "/cases.db"
	s := &routedSession{recording: r, config: writeConfig(t, config), state: dir + "/state"}
	args = append([]string{"record", "--config", s.config, "--store", r.store, "--state-dir", s.state,
		"--listen", "127.0.0.1:0", "--log-format", "json"}, args...)
	go func() { r.done <- Run(ctx, args, io.Discard, r.stderr, envOf(env)) }()
	waitListening(t, r.stderr)
	r.addr = listeningAddr(t, r.stderr.String())
	t.Cleanup(func() { cancel() })
	return s
}

// post sends one JSON request through the session and returns the status.
func (s *routedSession) post(path, body string, headers map[string]string) int {
	s.t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+s.addr+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// casesJSON lists the stored cases as `cases --json` gives them.
func casesJSON(t *testing.T, store string, args ...string) []map[string]any {
	t.Helper()
	code, stdout, stderr := run(t, noEnv, append([]string{"cases", "--store", store, "--json", "--limit", "0"}, args...)...)
	if code != exit.OK {
		t.Fatalf("cases: exit %d\n%s", code, stderr)
	}
	var doc struct {
		Cases []map[string]any `json:"cases"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	return doc.Cases
}

const (
	openAIAsk    = `{"model":"qwen-local","messages":[{"role":"user","content":"local question"}]}`
	anthropicAsk = `{"model":"claude-a","max_tokens":16,"messages":[{"role":"user","content":"%s"}]}`
)

// TC-234: with an upstream and no routes nothing changes, and every case
// records the route "default" (AC14.1.3).
func TestNoRoutesKeepsTheSingleUpstream(t *testing.T) {
	r := startRecording(t, nil)
	platformPost(t, r, "/v1/messages", fmt.Sprintf(anthropicAsk, "hello"), nil)
	r.stop()
	if reqs := r.up.Requests(); len(reqs) != 1 || reqs[0].Path != "/v1/messages" {
		t.Fatalf("upstream saw %+v", reqs)
	}
	cases := casesJSON(t, r.store)
	if len(cases) != 1 || cases[0]["route"] != "default" {
		t.Fatalf("cases: %v", cases)
	}
	_, shown, _ := run(t, noEnv, "cases", "show", "1", "--store", r.store)
	if !strings.Contains(shown, "route") || !strings.Contains(shown, "default") {
		t.Errorf("cases show does not give the route:\n%s", shown)
	}
}

func threeRoutes(local, hosted, plain *fakellm.Server) string {
	return fmt.Sprintf(`routes:
  - name: local
    prefix: /local
    upstream: %s
    auth: none
    strip_credentials: true
  - name: anthropic
    prefix: /anthropic
    upstream: %s
    auth: env:TEAM_CLAUDE_KEY
  - name: plain
    prefix: /plain
    upstream: %s
`, local.URL, hosted.URL, plain.URL)
}

// TC-235: record through three routes, then replay: each case goes back to
// its own route's upstream with that route's credential source. A case
// whose route is gone needs --route (AC14.1.4).
func TestReplayFollowsEachCasesRouteAndCredentialSource(t *testing.T) {
	local, hosted, plain := fakellm.New(t), fakellm.New(t), fakellm.New(t)
	s := startRouted(t, threeRoutes(local, hosted, plain), nil)
	clientKey := "client-" + strings.Repeat("k", 24)
	if code := s.post("/local/v1/chat/completions", openAIAsk, map[string]string{"Authorization": "Bearer " + clientKey}); code != 200 {
		t.Fatalf("local: %d", code)
	}
	if code := s.post("/anthropic/v1/messages", fmt.Sprintf(anthropicAsk, "hosted question"), map[string]string{"X-Api-Key": clientKey}); code != 200 {
		t.Fatalf("anthropic: %d", code)
	}
	if code := s.post("/plain/v1/messages", fmt.Sprintf(anthropicAsk, "plain question"), map[string]string{"X-Api-Key": clientKey}); code != 200 {
		t.Fatalf("plain: %d", code)
	}
	if code := s.post("/elsewhere/v1/messages", fmt.Sprintf(anthropicAsk, "lost"), nil); code != 404 {
		t.Fatalf("unmatched path: %d, want 404", code)
	}
	summary := s.stop()
	if !strings.Contains(summary, "captured      3") || !strings.Contains(summary, "no_route 1") {
		t.Fatalf("capture summary:\n%s", summary)
	}
	// The stripping route kept the client's key from the local server.
	if h := local.Requests()[0].Header; h.Get("Authorization") != "" {
		t.Error("the local server received the client's credential")
	}
	if h := hosted.Requests()[0].Header; h.Get("X-Api-Key") != clientKey {
		t.Error("the hosted route did not pass the client's credential on")
	}
	routes := map[string]string{}
	for _, c := range casesJSON(t, s.store) {
		routes[c["route"].(string)] = c["endpoint"].(string)
	}
	want := map[string]string{"local": "/v1/chat/completions", "anthropic": "/v1/messages", "plain": "/v1/messages"}
	if fmt.Sprint(routes) != fmt.Sprint(want) {
		t.Fatalf("stored routes and endpoints %v, want %v", routes, want)
	}

	teamKey, ownKey := "team-"+strings.Repeat("t", 24), "own-"+strings.Repeat("o", 24)
	env := envOf(map[string]string{"TEAM_CLAUDE_KEY": teamKey, "ANTHROPIC_API_KEY": ownKey})
	base := []string{"replay", "--store", s.store, "--state-dir", s.state, "--baseline"}
	seen := func() [3]int {
		return [3]int{len(local.Requests()), len(hosted.Requests()), len(plain.Requests())}
	}
	before := seen()

	// No OpenAI key is set: the local route has auth none and needs none.
	code, stdout, stderr := run(t, env, append(base, "--config", s.config)...)
	if code != exit.OK {
		t.Fatalf("replay: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if got := seen(); got != [3]int{before[0] + 1, before[1] + 1, before[2] + 1} {
		t.Fatalf("requests per upstream %v, before %v: want one more each", got, before)
	}
	last := func(f *fakellm.Server) fakellm.Request { r := f.Requests(); return r[len(r)-1] }
	if r := last(local); r.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
		t.Errorf("local replay: path %q, credentials sent: %v", r.Path, r.Header)
	}
	if r := last(hosted); r.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != teamKey {
		t.Errorf("anthropic route replay: path %q key %q, want the route's own", r.Path, r.Header.Get("X-Api-Key"))
	}
	if r := last(plain); r.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != ownKey {
		t.Errorf("route without auth: key %q, want the provider's own resolution", r.Header.Get("X-Api-Key"))
	}
	for _, key := range []string{teamKey, ownKey} {
		if strings.Contains(stdout+stderr, key) {
			t.Error("a key was printed")
		}
	}

	// The route's variable is missing: refused before anything is sent.
	before = seen()
	code, _, stderr = run(t, envOf(map[string]string{"ANTHROPIC_API_KEY": ownKey}), append(base, "--config", s.config)...)
	if code != exit.Usage || !strings.Contains(firstLine(stderr), "TEAM_CLAUDE_KEY") || seen() != before {
		t.Errorf("missing route credential: exit %d, sent %v\n%s", code, seen(), stderr)
	}

	// The local route is no longer configured.
	without := writeConfig(t, fmt.Sprintf(`routes:
  - {name: anthropic, prefix: /anthropic, upstream: "%s", auth: "env:TEAM_CLAUDE_KEY"}
  - {name: plain, prefix: /plain, upstream: "%s"}
`, hosted.URL, plain.URL))
	code, _, stderr = run(t, env, append(base, "--config", without)...)
	if code != exit.Usage || !strings.Contains(firstLine(stderr), "local") || !strings.Contains(firstLine(stderr), "--route") || seen() != before {
		t.Errorf("route gone: exit %d, sent %v\n%s", code, seen(), stderr)
	}
	code, stdout, stderr = run(t, env, append(base, "--config", without, "--route", "anthropic")...)
	if code != exit.OK {
		t.Fatalf("--route: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if got := seen(); got != [3]int{before[0], before[1] + 3, before[2]} {
		t.Errorf("--route anthropic: requests per upstream %v, before %v: want all three on the anthropic route", got, before)
	}
	for _, r := range hosted.Requests()[before[1]:] {
		if r.Header.Get("X-Api-Key") != teamKey && r.Header.Get("Authorization") != "Bearer "+teamKey {
			t.Errorf("--route: %s was sent without the route's credential", r.Path)
		}
	}

	// A route that does not exist, and --route with --replay-upstream.
	before = seen()
	code, _, stderr = run(t, env, append(base, "--config", without, "--route", "nowhere")...)
	if code != exit.Usage || !strings.Contains(firstLine(stderr), "nowhere") || seen() != before {
		t.Errorf("unknown route: exit %d\n%s", code, stderr)
	}
	code, _, stderr = run(t, env, append(base, "--config", without, "--route", "plain", "--replay-upstream", plain.URL)...)
	if code != exit.Usage || !strings.Contains(firstLine(stderr), "--replay-upstream") || seen() != before {
		t.Errorf("--route with --replay-upstream: exit %d\n%s", code, stderr)
	}
}

// record needs somewhere to send requests: an upstream or routes.
func TestRecordNeedsAnUpstreamOrRoutes(t *testing.T) {
	code, _, stderr := run(t, noEnv, "record", "--store", filepath.Join(t.TempDir(), "c.db"))
	if code != exit.Usage || !strings.Contains(firstLine(stderr), "upstream") || !strings.Contains(firstLine(stderr), "routes") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
}

// firstLine is the error line of a failed command, without the usage text.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
