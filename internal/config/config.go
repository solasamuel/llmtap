// Package config loads llmtap's configuration from four layers, in rising
// precedence: defaults, llmtap.yaml, LLMTAP_* environment variables, flags.
// Provider API keys are the exception: they are read from the environment
// only and are never accepted from a file or a flag.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/solasamuel/llmtap/internal/egress"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
	"github.com/solasamuel/llmtap/internal/route"
	"github.com/solasamuel/llmtap/internal/store"
)

// DefaultFile is read from the working directory when no file is named.
const DefaultFile = "llmtap.yaml"

// Config is the effective configuration.
type Config struct {
	Upstream string `yaml:"upstream"`
	Listen   string `yaml:"listen"`
	Store    string `yaml:"store"`
	// Egress is any, or local-only: llmtap then connects only to local
	// addresses (loopback, private, or inside EgressAllow).
	Egress string `yaml:"egress"`
	// EgressAllow are extra CIDRs counted as local, such as a tailnet's.
	EgressAllow []string `yaml:"egress_allow"`
	egressAllow []netip.Prefix
	// StateDir holds what llmtap keeps beside a project but never in the
	// golden store: the redaction salt and, later, the run store.
	StateDir string           `yaml:"state_dir"`
	Log      Log              `yaml:"log"`
	Capture  Capture          `yaml:"capture"`
	Redact   Redact           `yaml:"redact"`
	Replay   Replay           `yaml:"replay"`
	Judge    Judge            `yaml:"judge"`
	MCP      MCP              `yaml:"mcp"`
	Pricing  map[string]Price `yaml:"pricing"`
	// Models says what a model accepts, over llmtap's own table: for a
	// model the table does not list, or one it has wrong.
	Models map[string]Model `yaml:"models"`
	// Routes replaces Upstream when more than one upstream is needed:
	// each route is a path prefix and where requests under it go.
	// ControlHeaders are llmtap's own request headers.
	ControlHeaders ControlHeaders `yaml:"control_headers"`
	Routes         []Route        `yaml:"routes,omitempty"`

	// routes is the compiled route table; see RouteTable.
	routes *route.Table

	// Keys come from the environment and are never serialised.
	Keys Keys `yaml:"-"`
}

// Route is one entry of the route table.
type Route struct {
	Name     string `yaml:"name"`     // stored with each case; a-z, 0-9 and -
	Prefix   string `yaml:"prefix"`   // a clean absolute path
	Upstream string `yaml:"upstream"` // base URL requests under the prefix go to
	// Auth is where a replay on this route gets its credential: "none",
	// "env:VARIABLE", or empty for the provider's own resolution. It names
	// a variable and never holds a key.
	Auth string `yaml:"auth,omitempty"`
	// StripCredentials removes credential headers from requests forwarded
	// on this route.
	StripCredentials bool `yaml:"strip_credentials,omitempty"`
	// Kind is generic, or llama-server: a server that can be asked which
	// model it is serving.
	Kind string `yaml:"kind,omitempty"`
	// Identity says what more to read about the served model.
	Identity RouteIdentity `yaml:"identity,omitempty"`
	// Price is table, or free: every token kind costs exactly zero.
	Price string `yaml:"price,omitempty"`
	// Timeout bounds each attempt of a replay or judge call on the route.
	Timeout time.Duration `yaml:"timeout,omitempty"`
	// Concurrency is how many replay requests are in flight on the route
	// at once; never more than the server's slots. 0: replay.concurrency.
	Concurrency int `yaml:"concurrency,omitempty"`
	// Private marks the cases captured through the route egress=local:
	// they are never replayed against or judged by a hosted host.
	Private bool `yaml:"private,omitempty"`
	// Agent labels the cases of the route whose requests carry no agent
	// header.
	Agent string `yaml:"agent,omitempty"`
}

// RouteIdentity is the identity block of a route.
type RouteIdentity struct {
	// GGUFSHA256 hashes the model file once and caches the result. It is
	// slow on a rotational disk.
	GGUFSHA256 bool `yaml:"gguf_sha256,omitempty"`
}

// ControlHeaders names the request headers that speak to llmtap, not to
// the model. Each is off until named.
type ControlHeaders struct {
	// Agent names the header that labels the agent sending a request,
	// such as x-llmtap-agent. Empty: off.
	Agent string `yaml:"agent"`
	// Forward sends the control headers on to the upstream. By default
	// they are removed first.
	Forward bool `yaml:"forward"`
}

// EgressPolicy is what the configuration says llmtap may connect to.
func (c *Config) EgressPolicy() egress.Policy {
	return egress.Policy{LocalOnly: c.Egress == "local-only", Allow: c.egressAllow}
}

// RouteTable is the compiled route table: the configured routes, or the
// single default route to Upstream. It is nil when neither is set.
func (c *Config) RouteTable() *route.Table { return c.routes }

// compileRoutes builds the route table from the configuration.
func (c *Config) compileRoutes() error {
	c.routes = nil
	if len(c.Routes) == 0 {
		if c.Upstream != "" {
			u, err := url.Parse(c.Upstream)
			if err != nil {
				return exit.Usagef("upstream: %v", err)
			}
			c.routes = route.Single(u)
		}
		return nil
	}
	if c.Upstream != "" {
		return exit.Usagef("upstream: cannot be set together with routes; give each route its own upstream")
	}
	routes := make([]route.Route, len(c.Routes))
	for i, r := range c.Routes {
		u, err := url.Parse(r.Upstream)
		if r.Upstream == "" || err != nil {
			u = nil
		}
		if err != nil {
			return exit.Usagef("routes[%d].upstream: %v", i, err)
		}
		auth, err := route.ParseAuth(r.Auth)
		if err != nil {
			return exit.Usagef("routes[%d].auth: %v", i, err)
		}
		if r.Price != "" && r.Price != "table" && r.Price != "free" {
			return exit.Usagef("routes[%d].price: %q must be table or free", i, r.Price)
		}
		if r.Agent != "" && !model.ValidAgent(r.Agent) {
			return exit.Usagef("routes[%d].agent: %q must be at most 64 letters, digits, '.', '_' and '-'", i, r.Agent)
		}
		routes[i] = route.Route{Name: r.Name, Prefix: r.Prefix, Upstream: u, Auth: auth, StripCredentials: r.StripCredentials,
			Kind: r.Kind, HashModelFile: r.Identity.GGUFSHA256, Free: r.Price == "free", Timeout: r.Timeout, Concurrency: r.Concurrency, Private: r.Private, Agent: r.Agent}
	}
	table, err := route.New(routes)
	if err != nil {
		return exit.Usagef("%v", err)
	}
	c.routes = table
	return nil
}

type Log struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

type Capture struct {
	MaxBytes int64 `yaml:"max_bytes"`
	Queue    int   `yaml:"queue"`
	Dedup    bool  `yaml:"dedup"`
	// Tags label every case a record session stores.
	Tags         []string      `yaml:"tags"`
	DrainTimeout time.Duration `yaml:"drain_timeout"`
	// Models and Rate limit what is stored: only these models (ids, or
	// patterns with *), and only this share of requests. Everything is
	// proxied either way.
	Models []string `yaml:"models"`
	Rate   float64  `yaml:"rate"`
}

type Redact struct {
	AllowHeaders []string  `yaml:"allow_headers"`
	Keys         []string  `yaml:"keys"`
	Patterns     []Pattern `yaml:"patterns"`
}

type Pattern struct {
	Name  string `yaml:"name"`
	Regex string `yaml:"regex"`
}

type Replay struct {
	Concurrency int           `yaml:"concurrency"`
	Timeout     time.Duration `yaml:"timeout"`
	MaxCostUSD  float64       `yaml:"max_cost_usd"`
	// RPS limits how many requests a replay starts each second. 0: no limit.
	RPS float64 `yaml:"rps"`
	// Upstream sends replayed requests to a gateway or a test server
	// instead of the providers' own APIs. Empty: the providers' APIs.
	Upstream string `yaml:"upstream"`
	// MaxDuration is a wall-clock limit for a run: once it has passed, no
	// new case starts and requests in flight are abandoned. 0: no limit.
	MaxDuration time.Duration `yaml:"max_duration"`
	// Order is the order cases are dispatched in: default (by case id) or
	// prefix (grouped by prompt fingerprint, then by request). Empty:
	// prefix for cases on a llama-server route, default otherwise.
	Order string `yaml:"order"`
}

type Judge struct {
	// Model is "provider:model", or a model id whose provider is plain
	// from its name. Empty: llmtap picks one that is not under test.
	Model string `yaml:"model"`
	// TemperatureZero sends temperature 0 to a judge whose provider takes
	// sampling parameters. Claude judges are never sent one.
	TemperatureZero bool `yaml:"temperature_zero"`
	// Votes is how many verdicts the judge gives on each case; the
	// majority decides.
	Votes int `yaml:"votes"`
	// BudgetTokens scales the judge prompt's section budgets down so that
	// they add up to this many tokens, for a judge with a small context.
	// 0: the budgets of the design.
	BudgetTokens int `yaml:"budget_tokens"`
	// MinAgreement is how many of the labelled judge-check pairs a route
	// judge must have agreed on for --strict-judge to accept it.
	MinAgreement int `yaml:"min_agreement"`
}

type MCP struct {
	MaxCases   int     `yaml:"max_cases"`
	MaxCostUSD float64 `yaml:"max_cost_usd"`
}

// Price is USD per million tokens. The cache rates may be left out: a
// response that used cached tokens then has an unknown cost, not a free one.
type Price struct {
	Input      float64  `yaml:"input"`
	Output     float64  `yaml:"output"`
	CacheRead  *float64 `yaml:"cache_read,omitempty"`
	CacheWrite *float64 `yaml:"cache_write,omitempty"`
	// CacheWrite1h is the rate for cache writes kept an hour.
	CacheWrite1h *float64 `yaml:"cache_write_1h,omitempty"`
}

// Model overrides what llmtap believes a model accepts. A field left
// out keeps the table's value.
type Model struct {
	Sampling         *bool `yaml:"sampling,omitempty"`           // temperature, top_p, top_k
	ThinkingBudget   *bool `yaml:"thinking_budget,omitempty"`    // thinking with budget_tokens
	ThinkingAdaptive *bool `yaml:"thinking_adaptive,omitempty"`  // adaptive thinking
	ThinkingDisabled *bool `yaml:"thinking_disabled,omitempty"`  // thinking turned off
	ForcedToolChoice *bool `yaml:"forced_tool_choice,omitempty"` // tool_choice any or tool
	Prefill          *bool `yaml:"prefill,omitempty"`            // a last assistant turn
}

// Keys holds provider API keys.
type Keys struct {
	Anthropic string
	// AnthropicAuthToken is an OAuth access token for the Claude API,
	// from ANTHROPIC_AUTH_TOKEN. It is used when there is no API key.
	AnthropicAuthToken string
	OpenAI             string
}

// Default returns the built-in defaults.
func Default() *Config {
	return &Config{
		Listen:   "127.0.0.1:7070",
		Egress:   "any",
		StateDir: ".llmtap",
		Log:      Log{Level: "info", Format: "text"},
		Capture:  Capture{MaxBytes: 8 << 20, Queue: 1024, Dedup: true, Tags: []string{}, DrainTimeout: 10 * time.Second, Models: []string{}, Rate: 1},
		Replay:   Replay{Concurrency: 4, Timeout: 120 * time.Second},
		Judge:    Judge{TemperatureZero: true, Votes: 1, MinAgreement: 12},
		MCP:      MCP{MaxCases: 50, MaxCostUSD: 1},
	}
}

// Options says where the layers above the defaults come from.
type Options struct {
	// File is an explicitly named config file; it must exist. When empty,
	// LLMTAP_CONFIG is used, then ./llmtap.yaml if present.
	File string
	// Env looks up an environment variable. Nil means no environment.
	Env func(string) (string, bool)
	// Flags maps config keys (see Keys) to values the user set on the command line.
	Flags map[string]string
}

// setters maps every scalar config key to the code that parses and assigns
// it. Environment variables and flags both go through this table, so the two
// layers cannot drift apart.
var setters = map[string]func(*Config, string) error{
	"upstream":   func(c *Config, v string) error { c.Upstream = v; return nil },
	"listen":     func(c *Config, v string) error { c.Listen = v; return nil },
	"store":      func(c *Config, v string) error { c.Store = v; return nil },
	"egress":     func(c *Config, v string) error { c.Egress = v; return nil },
	"state_dir":  func(c *Config, v string) error { c.StateDir = v; return nil },
	"log.level":  func(c *Config, v string) error { c.Log.Level = v; return nil },
	"log.format": func(c *Config, v string) error { c.Log.Format = v; return nil },
	"capture.max_bytes": func(c *Config, v string) (err error) {
		c.Capture.MaxBytes, err = strconv.ParseInt(v, 10, 64)
		return
	},
	"capture.queue": func(c *Config, v string) (err error) { c.Capture.Queue, err = strconv.Atoi(v); return },
	"capture.dedup": func(c *Config, v string) (err error) { c.Capture.Dedup, err = strconv.ParseBool(v); return },
	// A comma-separated list; an empty value means no tags.
	"capture.tags": func(c *Config, v string) error {
		c.Capture.Tags = []string{}
		for _, tag := range strings.Split(v, ",") {
			if tag = strings.TrimSpace(tag); tag != "" {
				c.Capture.Tags = append(c.Capture.Tags, tag)
			}
		}
		return nil
	},
	"capture.models": func(c *Config, v string) error {
		c.Capture.Models = []string{}
		for _, m := range strings.Split(v, ",") {
			if m = strings.TrimSpace(m); m != "" {
				c.Capture.Models = append(c.Capture.Models, m)
			}
		}
		return nil
	},
	"capture.rate": func(c *Config, v string) (err error) {
		c.Capture.Rate, err = strconv.ParseFloat(v, 64)
		return
	},
	"capture.drain_timeout": func(c *Config, v string) (err error) {
		c.Capture.DrainTimeout, err = time.ParseDuration(v)
		return
	},
	"replay.concurrency": func(c *Config, v string) (err error) { c.Replay.Concurrency, err = strconv.Atoi(v); return },
	"replay.timeout":     func(c *Config, v string) (err error) { c.Replay.Timeout, err = time.ParseDuration(v); return },
	"replay.max_cost_usd": func(c *Config, v string) (err error) {
		c.Replay.MaxCostUSD, err = strconv.ParseFloat(v, 64)
		return
	},
	"replay.rps": func(c *Config, v string) (err error) { c.Replay.RPS, err = strconv.ParseFloat(v, 64); return },
	"replay.max_duration": func(c *Config, v string) (err error) {
		c.Replay.MaxDuration, err = time.ParseDuration(v)
		return
	},
	"replay.order":    func(c *Config, v string) error { c.Replay.Order = v; return nil },
	"replay.upstream": func(c *Config, v string) error { c.Replay.Upstream = v; return nil },
	"judge.temperature_zero": func(c *Config, v string) (err error) {
		c.Judge.TemperatureZero, err = strconv.ParseBool(v)
		return
	},
	"judge.votes":         func(c *Config, v string) (err error) { c.Judge.Votes, err = strconv.Atoi(v); return },
	"judge.model":         func(c *Config, v string) error { c.Judge.Model = v; return nil },
	"judge.budget_tokens": func(c *Config, v string) (err error) { c.Judge.BudgetTokens, err = strconv.Atoi(v); return },
	"judge.min_agreement": func(c *Config, v string) (err error) { c.Judge.MinAgreement, err = strconv.Atoi(v); return },
	"mcp.max_cases":       func(c *Config, v string) (err error) { c.MCP.MaxCases, err = strconv.Atoi(v); return },
	"mcp.max_cost_usd": func(c *Config, v string) (err error) {
		c.MCP.MaxCostUSD, err = strconv.ParseFloat(v, 64)
		return
	},
}

// envAliases are environment variables that set a key under a shorter
// name than EnvName gives it.
var envAliases = map[string]string{"LLMTAP_MAX_DURATION": "replay.max_duration"}

// ScalarKeys lists the keys settable through the environment and flags, sorted.
func ScalarKeys() []string {
	keys := make([]string, 0, len(setters))
	for k := range setters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// EnvName returns the environment variable for a config key:
// "capture.max_bytes" is LLMTAP_CAPTURE_MAX_BYTES.
func EnvName(key string) string {
	return "LLMTAP_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

// Load resolves the configuration and validates it. Every error is a usage
// error (exit 2) that names the offending field.
func Load(o Options) (*Config, error) {
	env := o.Env
	if env == nil {
		env = func(string) (string, bool) { return "", false }
	}
	c := Default()

	if err := loadFile(c, o.File, env); err != nil {
		return nil, err
	}
	for _, key := range ScalarKeys() {
		name := EnvName(key)
		if v, ok := env(name); ok {
			if err := setters[key](c, v); err != nil {
				return nil, exit.Usagef("%s: invalid value %q: %v", name, v, cause(err))
			}
		}
	}
	// Short names for settings that are usually given per invocation.
	for name, key := range envAliases {
		if v, ok := env(name); ok {
			if err := setters[key](c, v); err != nil {
				return nil, exit.Usagef("%s (%s): invalid value %q: %v", name, key, v, cause(err))
			}
		}
	}
	for _, key := range sortedKeys(o.Flags) {
		set, ok := setters[key]
		if !ok {
			return nil, exit.Usagef("%s: not a configuration key", key)
		}
		if err := set(c, o.Flags[key]); err != nil {
			return nil, exit.Usagef("%s: invalid value %q: %v", key, o.Flags[key], cause(err))
		}
	}
	c.Keys.Anthropic, _ = env("ANTHROPIC_API_KEY")
	c.Keys.AnthropicAuthToken, _ = env("ANTHROPIC_AUTH_TOKEN")
	c.Keys.OpenAI, _ = env("OPENAI_API_KEY")

	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func loadFile(c *Config, path string, env func(string) (string, bool)) error {
	explicit := path != ""
	if !explicit {
		if p, ok := env("LLMTAP_CONFIG"); ok && p != "" {
			path, explicit = p, true
		} else {
			path = DefaultFile
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !explicit {
			return nil
		}
		return exit.Usagef("config file %s: %v", path, cause(err))
	}

	// Look for API keys before strict decoding so the user is told why the
	// key is refused instead of just "unknown field".
	var raw yaml.Node
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return exit.Usagef("config file %s: %v", path, err)
	}
	if key := findAPIKey(&raw); key != "" {
		return exit.Usagef("config file %s: %q is not allowed: API keys are read from the environment only (ANTHROPIC_API_KEY, OPENAI_API_KEY)", path, key)
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return exit.Usagef("config file %s: %v", path, err)
	}
	return nil
}

// findAPIKey returns the first mapping key anywhere in the document that
// looks like an API key setting. Only the key name is returned, never the value.
func findAPIKey(n *yaml.Node) string {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			name := n.Content[i].Value
			norm := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(name))
			if strings.Contains(norm, "apikey") {
				return name
			}
		}
	}
	for _, child := range n.Content {
		if k := findAPIKey(child); k != "" {
			return k
		}
	}
	return ""
}

// Validate checks the resolved configuration. Whether upstream and store are
// required depends on the command, so their presence is checked there.
func (c *Config) Validate() error {
	for key, v := range map[string]string{"upstream": c.Upstream, "replay.upstream": c.Replay.Upstream} {
		if v == "" {
			continue
		}
		u, err := url.Parse(v)
		switch {
		case err != nil:
			return exit.Usagef("%s: %v", key, err)
		case u.Scheme != "http" && u.Scheme != "https":
			return exit.Usagef("%s: %q must be an http or https URL", key, v)
		case u.Host == "":
			return exit.Usagef("%s: %q has no host", key, v)
		}
	}
	if err := c.compileRoutes(); err != nil {
		return err
	}
	if name := strings.TrimSpace(c.ControlHeaders.Agent); name != "" {
		// A control header's value is read, validated and kept: a header
		// that carries credentials can never be one.
		if err := redact.ValidateAllowHeaders([]string{name}); err != nil {
			return exit.Usagef("control_headers.agent: %v", strings.Replace(err.Error(), "can never be stored", "cannot be a control header", 1))
		}
		c.ControlHeaders.Agent = http.CanonicalHeaderKey(name)
	}
	if !oneOf(c.Egress, "any", "local-only") {
		return exit.Usagef("egress: %q must be any or local-only", c.Egress)
	}
	allow, err := egress.ParseAllow(c.EgressAllow)
	if err != nil {
		return exit.Usagef("egress_allow: %v", err)
	}
	c.egressAllow = allow
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return exit.Usagef("listen: %q must be host:port", c.Listen)
	}
	if !oneOf(c.Log.Level, "debug", "info", "warn", "error") {
		return exit.Usagef("log.level: %q must be debug, info, warn or error", c.Log.Level)
	}
	if !oneOf(c.Log.Format, "text", "json") {
		return exit.Usagef("log.format: %q must be text or json", c.Log.Format)
	}
	for _, check := range []struct {
		field string
		ok    bool
		want  string
	}{
		{"capture.max_bytes", c.Capture.MaxBytes > 0, "greater than 0"},
		{"capture.queue", c.Capture.Queue > 0, "greater than 0"},
		{"capture.drain_timeout", c.Capture.DrainTimeout >= 0, "0 or more"},
		{"capture.rate", c.Capture.Rate > 0 && c.Capture.Rate <= 1, "above 0 and at most 1"},
		{"replay.concurrency", c.Replay.Concurrency > 0, "greater than 0"},
		{"replay.timeout", c.Replay.Timeout > 0, "greater than 0"},
		{"replay.max_cost_usd", c.Replay.MaxCostUSD >= 0, "0 or more"},
		{"replay.rps", c.Replay.RPS >= 0, "0 or more"},
		{"replay.max_duration", c.Replay.MaxDuration >= 0, "0 or more"},
		{"replay.order", oneOf(c.Replay.Order, "", "default", "prefix"), "default or prefix"},
		{"judge.votes", c.Judge.Votes >= 1 && c.Judge.Votes <= 9, "from 1 to 9"},
		{"judge.budget_tokens", c.Judge.BudgetTokens >= 0, "0 or more"},
		{"judge.min_agreement", c.Judge.MinAgreement >= 0, "0 or more"},
		{"mcp.max_cases", c.MCP.MaxCases > 0, "greater than 0"},
		{"mcp.max_cost_usd", c.MCP.MaxCostUSD >= 0, "0 or more"},
	} {
		if !check.ok {
			return exit.Usagef("%s: must be %s", check.field, check.want)
		}
	}
	for name, p := range c.Pricing {
		rates := map[string]float64{"input": p.Input, "output": p.Output}
		if p.CacheRead != nil {
			rates["cache_read"] = *p.CacheRead
		}
		if p.CacheWrite != nil {
			rates["cache_write"] = *p.CacheWrite
		}
		if p.CacheWrite1h != nil {
			rates["cache_write_1h"] = *p.CacheWrite1h
		}
		for field, v := range rates {
			if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				return exit.Usagef("pricing.%s.%s: must be 0 or more", name, field)
			}
		}
		if strings.TrimSpace(name) == "" {
			return exit.Usagef("pricing: a model name is empty")
		}
	}
	for name := range c.Models {
		if strings.TrimSpace(name) == "" {
			return exit.Usagef("models: a model name is empty")
		}
	}
	if strings.TrimSpace(c.StateDir) == "" {
		return exit.Usagef("state_dir: must not be empty")
	}
	if c.Capture.Tags == nil {
		c.Capture.Tags = []string{}
	}
	if _, err := store.CleanTags(c.Capture.Tags); err != nil {
		return exit.Usagef("capture.tags: %s", strings.TrimPrefix(err.Error(), "store: "))
	}
	if err := redact.ValidateAllowHeaders(c.Redact.AllowHeaders); err != nil {
		return exit.Usagef("redact.allow_headers: %v", err)
	}
	for i, k := range c.Redact.Keys {
		if strings.TrimSpace(k) == "" {
			return exit.Usagef("redact.keys[%d]: must not be empty", i)
		}
	}
	for i, p := range c.Redact.Patterns {
		if strings.TrimSpace(p.Name) == "" {
			return exit.Usagef("redact.patterns[%d].name: must not be empty", i)
		}
		re, err := regexp.Compile(p.Regex)
		if err != nil {
			return exit.Usagef("redact.patterns[%d].regex: %v", i, err)
		}
		if re.MatchString("") {
			return exit.Usagef("redact.patterns[%d].regex: matches the empty string, so it would match everywhere", i)
		}
	}
	return nil
}

// Print writes the effective configuration as YAML. API keys are shown only
// as set or unset.
func (c *Config) Print(w io.Writer) error {
	type view struct {
		*Config `yaml:",inline"`
		APIKeys struct {
			Anthropic string `yaml:"anthropic"`
			OpenAI    string `yaml:"openai"`
		} `yaml:"api_keys"`
	}
	v := view{Config: c}
	v.APIKeys.Anthropic = presence(c.Keys.Anthropic)
	v.APIKeys.OpenAI = presence(c.Keys.OpenAI)
	enc := yaml.NewEncoder(w)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("printing config: %w", err)
	}
	return enc.Close()
}

func presence(s string) string {
	if s == "" {
		return "unset"
	}
	return "set"
}

func oneOf(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// cause strips the wrapper strconv and os add around the underlying reason,
// which would otherwise repeat the value or path already in the message.
func cause(err error) error {
	var ne *strconv.NumError
	if errors.As(err, &ne) {
		return ne.Err
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
