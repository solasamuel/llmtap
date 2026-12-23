package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// AC14.4.1 to AC14.4.3, AC14.4.5: a route's price, timeout and
// concurrency, and the run's time limit and order, are read and checked.
func TestLocalReplaySettings(t *testing.T) {
	cfg, err := loadYAML(t, `routes:
  - {name: local, prefix: /local, upstream: "http://127.0.0.1:8080", kind: llama-server, price: free, timeout: 30m, concurrency: 1}
  - {name: plain, prefix: /plain, upstream: "http://127.0.0.1:1", price: table}
replay:
  max_duration: 8h
  order: prefix`, nil)
	if err != nil {
		t.Fatal(err)
	}
	local, _ := cfg.RouteTable().ByName("local")
	plain, _ := cfg.RouteTable().ByName("plain")
	if !local.Free || local.Timeout != 30*time.Minute || local.Concurrency != 1 || plain.Free || plain.Timeout != 0 || plain.Concurrency != 0 {
		t.Errorf("local %+v, plain %+v", local, plain)
	}
	if cfg.Replay.MaxDuration != 8*time.Hour || cfg.Replay.Order != "prefix" {
		t.Errorf("replay %+v", cfg.Replay)
	}
	if cfg, err := loadYAML(t, `upstream: "http://127.0.0.1:1"`, map[string]string{"LLMTAP_MAX_DURATION": "90m"}); err != nil || cfg.Replay.MaxDuration != 90*time.Minute || cfg.Replay.Order != "" {
		t.Errorf("LLMTAP_MAX_DURATION: %v, %+v", err, cfg)
	}
	route := func(extra string) string {
		return `routes:
  - {name: a, prefix: /x, upstream: "http://127.0.0.1:1", ` + extra + `}`
	}
	for name, tc := range map[string]struct{ yaml, want string }{
		"price":         {route("price: cheap"), "routes[0].price"},
		"timeout":       {route("timeout: -1s"), "routes[0].timeout"},
		"concurrency":   {route("concurrency: -2"), "routes[0].concurrency"},
		"max duration":  {"upstream: \"http://127.0.0.1:1\"\nreplay:\n  max_duration: -1h", "replay.max_duration"},
		"unknown order": {"upstream: \"http://127.0.0.1:1\"\nreplay:\n  order: random", "replay.order"},
	} {
		_, err := loadYAML(t, tc.yaml, nil)
		if err == nil || exit.Code(err) != exit.Usage || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want exit 2 naming %s", name, err, tc.want)
		}
	}
}

// AC14.6.3, AC14.6.4: the judge's token budget and the agreement that
// --strict-judge requires are read and checked; the default requirement
// is 12 of the 14 labelled pairs.
func TestLocalJudgeSettings(t *testing.T) {
	cfg, err := loadYAML(t, `upstream: "http://127.0.0.1:1"`, nil)
	if err != nil || cfg.Judge.BudgetTokens != 0 || cfg.Judge.MinAgreement != 12 {
		t.Fatalf("defaults: %+v, %v", cfg.Judge, err)
	}
	cfg, err = loadYAML(t, `routes:
  - {name: local, prefix: /local, upstream: "http://127.0.0.1:8080", kind: llama-server}
judge:
  model: route:local
  budget_tokens: 3000
  min_agreement: 11`, nil)
	if err != nil || cfg.Judge.Model != "route:local" || cfg.Judge.BudgetTokens != 3000 || cfg.Judge.MinAgreement != 11 {
		t.Fatalf("set: %+v, %v", cfg.Judge, err)
	}
	for name, tc := range map[string]struct{ yaml, want string }{
		"negative budget":    {"judge:\n  budget_tokens: -1", "judge.budget_tokens"},
		"negative agreement": {"judge:\n  min_agreement: -1", "judge.min_agreement"},
	} {
		_, err := loadYAML(t, "upstream: \"http://127.0.0.1:1\"\n"+tc.yaml, nil)
		if err == nil || exit.Code(err) != exit.Usage || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want exit 2 naming %s", name, err, tc.want)
		}
	}
}

// AC14.7.1, AC14.7.3: the egress mode, the extra CIDRs counted as local
// and a route's privacy are read and checked.
func TestEgressSettings(t *testing.T) {
	cfg, err := loadYAML(t, `upstream: "http://127.0.0.1:1"`, nil)
	if err != nil || cfg.Egress != "any" || len(cfg.EgressAllow) != 0 || cfg.EgressPolicy().LocalOnly {
		t.Fatalf("defaults: %q %v, %v", cfg.Egress, cfg.EgressAllow, err)
	}
	cfg, err = loadYAML(t, `egress: local-only
egress_allow: [100.64.0.0/10, "fd7a:115c:a1e0::/48"]
routes:
  - {name: vault, prefix: /vault, upstream: "http://127.0.0.1:8080", private: true}
  - {name: plain, prefix: /plain, upstream: "http://127.0.0.1:8081"}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	policy := cfg.EgressPolicy()
	if !policy.LocalOnly || len(policy.Allow) != 2 || !policy.Local(netip.MustParseAddr("100.100.1.1")) || policy.Local(netip.MustParseAddr("8.8.8.8")) {
		t.Errorf("policy %+v", policy)
	}
	vault, _ := cfg.RouteTable().ByName("vault")
	plain, _ := cfg.RouteTable().ByName("plain")
	if !vault.Private || plain.Private {
		t.Errorf("private: vault %v, plain %v", vault.Private, plain.Private)
	}
	if cfg, err := loadYAML(t, `upstream: "http://127.0.0.1:1"`, map[string]string{"LLMTAP_EGRESS": "local-only"}); err != nil || !cfg.EgressPolicy().LocalOnly {
		t.Errorf("LLMTAP_EGRESS: %v", err)
	}
	for name, tc := range map[string]struct{ yaml, want string }{
		"mode": {"egress: offline", "egress"},
		"cidr": {"egress_allow: [100.64.0.0]", "egress_allow"},
	} {
		_, err := loadYAML(t, "upstream: \"http://127.0.0.1:1\"\n"+tc.yaml, nil)
		if err == nil || exit.Code(err) != exit.Usage || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want exit 2 naming %s", name, err, tc.want)
		}
	}
}

// TC-266: the agent header is off until named; its name may not be one
// the hard-deny rules refuse; a route can give its cases an agent
// (AC15.1.1).
func TestControlHeaderSettings(t *testing.T) {
	cfg, err := loadYAML(t, `upstream: "http://127.0.0.1:1"`, nil)
	if err != nil || cfg.ControlHeaders.Agent != "" || cfg.ControlHeaders.Forward {
		t.Fatalf("defaults: %+v, %v", cfg.ControlHeaders, err)
	}
	cfg, err = loadYAML(t, `control_headers: {agent: X-LLMTAP-Agent, forward: true}
routes:
  - {name: vault, prefix: /vault, upstream: "http://127.0.0.1:8080", agent: vault}
  - {name: plain, prefix: /plain, upstream: "http://127.0.0.1:8081"}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlHeaders.Agent != "X-Llmtap-Agent" || !cfg.ControlHeaders.Forward {
		t.Errorf("control headers: %+v", cfg.ControlHeaders)
	}
	vault, _ := cfg.RouteTable().ByName("vault")
	plain, _ := cfg.RouteTable().ByName("plain")
	if vault.Agent != "vault" || plain.Agent != "" {
		t.Errorf("route agents: %q, %q", vault.Agent, plain.Agent)
	}
	for name, tc := range map[string]struct{ yaml, want string }{
		"a credential header": {"control_headers: {agent: x-agent-token}", "control_headers.agent"},
		"authorization":       {"control_headers: {agent: Authorization}", "control_headers.agent"},
		"not a header name":   {"control_headers: {agent: \"x agent\"}", "control_headers.agent"},
		"a route's agent":     {"routes:\n  - {name: a, prefix: /a, upstream: \"http://127.0.0.1:1\", agent: \"two words\"}", "routes[0].agent"},
	} {
		yaml := tc.yaml
		if !strings.Contains(yaml, "routes:") {
			yaml = "upstream: \"http://127.0.0.1:1\"\n" + yaml
		}
		_, err := loadYAML(t, yaml, nil)
		if err == nil || exit.Code(err) != exit.Usage || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
