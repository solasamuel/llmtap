package cli

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/fakellm"
)

// fenced returns the first fenced block of a language in a Markdown file.
func fenced(t *testing.T, doc, lang string) string {
	t.Helper()
	m := regexp.MustCompile("(?s)```" + lang + "\n(.*?)```").FindStringSubmatch(doc)
	if m == nil {
		t.Fatalf("no %s block in the document", lang)
	}
	return m[1]
}

// TC-273: the settings in docs/pi.md work as written. llmtap runs with
// the recipe's configuration, its upstreams pointed at a fake
// llama-server and a fake Claude API, and a scripted client sends what
// Pi would with the recipe's models.json: each provider's base URL and
// headers, the hat taken from the environment variable the file names.
// Both routes capture, and every case has its route and its agent. The
// test reads the document: there is one copy of the settings (AC15.3.1).
func TestPiRecipeSettingsWorkEndToEnd(t *testing.T) {
	raw, err := os.ReadFile(repoFile("docs/pi.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	var models struct {
		Providers map[string]struct {
			BaseURL string            `json:"baseUrl"`
			API     string            `json:"api"`
			APIKey  string            `json:"apiKey"`
			Headers map[string]string `json:"headers"`
			Models  []struct {
				ID string `json:"id"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(fenced(t, doc, "json")), &models); err != nil {
		t.Fatalf("the models.json of the recipe: %v", err)
	}
	config := fenced(t, doc, "yaml")
	for _, want := range []string{"llmtap record --config llmtap.yaml", "~/.pi/agent/models.json"} {
		if !strings.Contains(doc, want) {
			t.Errorf("the recipe lacks %q", want)
		}
	}

	llama, claude := fakellm.New(t), fakellm.New(t)
	llama.ServeLlama(llamaA())
	const localUpstream, claudeUpstream = "http://127.0.0.1:8080", "https://api.anthropic.com"
	if !strings.Contains(config, localUpstream) || !strings.Contains(config, claudeUpstream) {
		t.Fatalf("the recipe's configuration does not name the upstreams the test replaces:\n%s", config)
	}
	config = strings.ReplaceAll(strings.ReplaceAll(config, localUpstream, llama.URL), claudeUpstream, claude.URL)
	s := startRouted(t, config, nil)

	if len(models.Providers) != 2 {
		t.Fatalf("providers in the recipe: %d, want 2", len(models.Providers))
	}
	paths := map[string]string{"openai-completions": "/chat/completions", "anthropic-messages": "/v1/messages"}
	stored := 0
	for _, hat := range []string{"planner", "scribe"} {
		env := map[string]string{} // what the hat's Pi process has in its environment
		for name, p := range models.Providers {
			base, err := url.Parse(p.BaseURL)
			if err != nil || base.Host != "127.0.0.1:7070" || paths[p.API] == "" {
				t.Fatalf("provider %s: base URL %q, api %q", name, p.BaseURL, p.API)
			}
			headers := map[string]string{}
			for h, v := range p.Headers {
				if strings.HasPrefix(v, "$") {
					env[v[1:]] = hat
					v = env[v[1:]]
				}
				headers[h] = v
			}
			if len(headers) == 0 {
				t.Errorf("provider %s sets no header", name)
			}
			var body string
			if p.API == "openai-completions" {
				if len(p.Models) == 0 {
					t.Fatalf("provider %s lists no model", name)
				}
				headers["Authorization"] = "Bearer " + p.APIKey
				body = fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello from the %s"}],"stream":true,"stream_options":{"include_usage":true}}`, p.Models[0].ID, hat)
			} else {
				headers["x-api-key"], headers["anthropic-version"] = replayAnthropicKey, "2023-06-01"
				body = fmt.Sprintf(`{"model":"claude-sonnet-5-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hello from the %s"}]}`, hat)
			}
			if code := s.post(base.Path+paths[p.API], body, headers); code != 200 {
				t.Fatalf("provider %s as the %s: status %d\n%s", name, hat, code, s.stderr.String())
			}
			stored++
			s.settle(stored)
		}
	}
	s.stop()

	got := map[string]int{}
	for _, c := range casesJSON(t, s.store) {
		got[fmt.Sprint(c["route"], " ", c["agent"])]++
	}
	want := map[string]int{"local planner": 1, "local scribe": 1, "anthropic planner": 1, "anthropic scribe": 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("cases by route and agent: %v, want %v", got, want)
	}
	for _, up := range []*fakellm.Server{llama, claude} {
		for _, req := range up.Requests() {
			if req.Header.Get("x-llmtap-agent") != "" {
				t.Errorf("%s %s was sent the agent header", req.Method, req.Path)
			}
		}
	}
}

// TC-274: the wire fixtures of Pi's requests, for both APIs, with and
// without stream_options.include_usage, are captured through routes and
// replayed through them against the fake, and each replayed request
// offers the read, bash, edit and write tools exactly as the fixture
// does (AC15.3.2).
func TestPiFixturesReplayThroughRoutes(t *testing.T) {
	llama, claude := fakellm.New(t), fakellm.New(t)
	config := fmt.Sprintf(`routes:
  - {name: local, prefix: /local, upstream: %q, auth: none}
  - {name: anthropic, prefix: /anthropic, upstream: %q, auth: "env:ANTHROPIC_API_KEY"}
`, llama.URL, claude.URL)
	s := startRouted(t, config, nil)

	type fixture struct {
		name  string
		up    *fakellm.Server
		tools any
		usage bool // stream_options.include_usage
	}
	var fixtures []fixture
	for _, api := range []struct {
		adapter, path string
		up            *fakellm.Server
		headers       map[string]string
	}{
		{"openai", "/local/v1/chat/completions", llama, map[string]string{"Authorization": "Bearer none"}},
		{"anthropic", "/anthropic/v1/messages", claude, map[string]string{"x-api-key": replayAnthropicKey, "anthropic-version": "2023-06-01"}},
	} {
		dirs, err := filepath.Glob(repoFile(filepath.Join("internal", "adapter", api.adapter, "testdata", "wire", "pi_*")))
		if err != nil || len(dirs) < 2 {
			t.Fatalf("Pi fixtures for %s: %v, %v", api.adapter, dirs, err)
		}
		for _, dir := range dirs {
			body, err := os.ReadFile(filepath.Join(dir, "request.json"))
			if err != nil {
				t.Fatal(err)
			}
			var req struct {
				Stream        bool `json:"stream"`
				Tools         any  `json:"tools"`
				StreamOptions struct {
					IncludeUsage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			if err := json.Unmarshal(body, &req); err != nil || !req.Stream || req.Tools == nil {
				t.Fatalf("%s: a Pi request is streamed and offers tools: %v", dir, err)
			}
			if code := s.post(api.path, string(body), api.headers); code != 200 {
				t.Fatalf("%s: status %d\n%s", dir, code, s.stderr.String())
			}
			fixtures = append(fixtures, fixture{filepath.Base(dir), api.up, req.Tools, req.StreamOptions.IncludeUsage})
			s.settle(len(fixtures))
		}
	}
	if summary := s.stop(); !strings.Contains(summary, fmt.Sprintf("captured      %d", len(fixtures))) {
		t.Fatalf("capture summary:\n%s", summary)
	}
	usage := map[bool]int{}
	for _, f := range fixtures {
		if f.up == llama {
			usage[f.usage]++
		}
	}
	if usage[true] == 0 || usage[false] == 0 {
		t.Errorf("the Chat Completions fixtures cover include_usage %v, want both with and without", usage)
	}

	before := map[*fakellm.Server]int{llama: len(llama.Requests()), claude: len(claude.Requests())}
	code, stdout, stderr := run(t, envOf(map[string]string{"ANTHROPIC_API_KEY": replayAnthropicKey}),
		"replay", "--config", s.config, "--store", s.store, "--state-dir", s.state, "--baseline")
	if code != exit.OK {
		t.Fatalf("replay: exit %d\n%s\n%s", code, stdout, stderr)
	}
	for _, f := range fixtures {
		found := false
		for _, req := range f.up.Requests()[before[f.up]:] {
			var sent struct {
				Tools any `json:"tools"`
			}
			if err := json.Unmarshal(req.Body, &sent); err == nil && reflect.DeepEqual(sent.Tools, f.tools) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no replayed request offers the fixture's tools unchanged", f.name)
		}
	}
	if n := len(llama.Requests()) - before[llama] + len(claude.Requests()) - before[claude]; n != len(fixtures) {
		t.Errorf("%d replayed requests, want %d", n, len(fixtures))
	}
}
