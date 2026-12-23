package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/exit"
)

func loadYAML(t *testing.T, text string, env map[string]string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "llmtap.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(Options{File: path, Env: func(k string) (string, bool) { v, ok := env[k]; return v, ok }})
}

// TC-233: a route table that cannot be right is refused with exit 2 and a
// message naming the field (AC14.1.2).
func TestRouteConfigurationIsValidated(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"duplicate prefix", `routes:
  - {name: a, prefix: /x, upstream: "http://127.0.0.1:1"}
  - {name: b, prefix: /x, upstream: "http://127.0.0.1:2"}`, "routes[1].prefix"},
		{"duplicate name", `routes:
  - {name: a, prefix: /x, upstream: "http://127.0.0.1:1"}
  - {name: a, prefix: /y, upstream: "http://127.0.0.1:2"}`, "routes[1].name"},
		{"dot-dot", `routes:
  - {name: a, prefix: /x/../y, upstream: "http://127.0.0.1:1"}`, "routes[0].prefix"},
		{"query", `routes:
  - {name: a, prefix: "/x?y=1", upstream: "http://127.0.0.1:1"}`, "routes[0].prefix"},
		{"relative", `routes:
  - {name: a, prefix: x, upstream: "http://127.0.0.1:1"}`, "routes[0].prefix"},
		{"upstream and routes", `upstream: "http://127.0.0.1:9"
routes:
  - {name: a, prefix: /x, upstream: "http://127.0.0.1:1"}`, "upstream"},
		{"bad auth", `routes:
  - {name: a, prefix: /x, upstream: "http://127.0.0.1:1", auth: token}`, "routes[0].auth"},
		{"bad upstream", `routes:
  - {name: a, prefix: /x, upstream: "127.0.0.1:1"}`, "routes[0].upstream"},
	} {
		_, err := loadYAML(t, tc.yaml, nil)
		if err == nil || exit.Code(err) != exit.Usage || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v (exit %d), want exit 2 naming %s", tc.name, err, exit.Code(err), tc.want)
		}
	}
	// The same conflict when the upstream comes from the environment.
	_, err := loadYAML(t, `routes:
  - {name: a, prefix: /x, upstream: "http://127.0.0.1:1"}`, map[string]string{"LLMTAP_UPSTREAM": "http://127.0.0.1:9"})
	if err == nil || exit.Code(err) != exit.Usage || !strings.Contains(err.Error(), "routes") {
		t.Errorf("upstream from the environment with routes: %v", err)
	}
}

// AC14.1.1, AC14.1.3: routes compile into a table; without them the table
// is the single default route to upstream.
func TestRouteTableFromConfiguration(t *testing.T) {
	c, err := loadYAML(t, `routes:
  - name: local
    prefix: /local
    upstream: http://127.0.0.1:8080
    auth: none
    strip_credentials: true
  - name: anthropic
    prefix: /anthropic
    upstream: https://api.anthropic.com
    auth: env:ANTHROPIC_API_KEY`, nil)
	if err != nil {
		t.Fatal(err)
	}
	tb := c.RouteTable()
	if tb == nil || tb.Implicit() {
		t.Fatalf("table %v", tb)
	}
	r, rest, ok := tb.Match("/local/v1/chat/completions")
	if !ok || r.Name != "local" || rest != "/v1/chat/completions" || !r.StripCredentials || r.Auth.Mode != "none" || r.Upstream.Host != "127.0.0.1:8080" {
		t.Errorf("local: %+v %q %v", r, rest, ok)
	}
	if r, _ := tb.ByName("anthropic"); r.Auth.Env != "ANTHROPIC_API_KEY" {
		t.Errorf("anthropic auth %+v", r.Auth)
	}

	c, err = loadYAML(t, `upstream: http://127.0.0.1:9`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tb := c.RouteTable(); tb == nil || !tb.Implicit() {
		t.Errorf("no routes: table %v", tb)
	}
	c, err = loadYAML(t, `store: x.db`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tb := c.RouteTable(); tb != nil {
		t.Errorf("neither upstream nor routes: table %v, want none", tb)
	}
}

// AC14.3.1, AC14.3.2: a route says what kind of server it leads to, and
// whether the model file is hashed. An unknown kind is refused naming the
// field.
func TestRouteKindAndIdentitySettings(t *testing.T) {
	cfg, err := loadYAML(t, `routes:
  - name: local
    prefix: /local
    upstream: "http://127.0.0.1:8080"
    kind: llama-server
    identity:
      gguf_sha256: true
  - {name: plain, prefix: /plain, upstream: "http://127.0.0.1:1"}
  - {name: named, prefix: /named, upstream: "http://127.0.0.1:2", kind: generic}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	local, _ := cfg.RouteTable().ByName("local")
	plain, _ := cfg.RouteTable().ByName("plain")
	named, _ := cfg.RouteTable().ByName("named")
	if !local.LlamaServer() || !local.HashModelFile || plain.LlamaServer() || plain.HashModelFile || named.LlamaServer() {
		t.Errorf("local %+v, plain %+v, named %+v", local, plain, named)
	}
	_, err = loadYAML(t, `routes:
  - {name: a, prefix: /x, upstream: "http://127.0.0.1:1", kind: ollama}`, nil)
	if err == nil || exit.Code(err) != exit.Usage || !strings.Contains(err.Error(), "routes[0].kind") {
		t.Errorf("unknown kind: %v", err)
	}
}
