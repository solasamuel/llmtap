package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solasamuel/llmtap/internal/exit"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func writeFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "llmtap.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaults(t *testing.T) {
	c, err := Load(Options{Env: env(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:7070" || c.Log.Level != "info" || c.Log.Format != "text" {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if c.Capture.MaxBytes != 8<<20 || c.Capture.Queue != 1024 || !c.Capture.Dedup || c.Capture.DrainTimeout != 10*time.Second {
		t.Errorf("unexpected capture defaults: %+v", c.Capture)
	}
	if c.Replay.Concurrency != 4 || c.Replay.Timeout != 120*time.Second {
		t.Errorf("unexpected replay defaults: %+v", c.Replay)
	}
}

// TC-005: flags > LLMTAP_* environment > llmtap.yaml > defaults (AC1.2.1).
func TestPrecedence(t *testing.T) {
	file := writeFile(t, "listen: 127.0.0.1:1111\n")
	fromEnv := env(map[string]string{"LLMTAP_LISTEN": "127.0.0.1:2222"})
	flags := map[string]string{"listen": "127.0.0.1:3333"}

	steps := []struct {
		name string
		opts Options
		want string
	}{
		{"default", Options{Env: env(nil)}, "127.0.0.1:7070"},
		{"file beats default", Options{File: file, Env: env(nil)}, "127.0.0.1:1111"},
		{"env beats file", Options{File: file, Env: fromEnv}, "127.0.0.1:2222"},
		{"flag beats env", Options{File: file, Env: fromEnv, Flags: flags}, "127.0.0.1:3333"},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			c, err := Load(s.opts)
			if err != nil {
				t.Fatal(err)
			}
			if c.Listen != s.want {
				t.Fatalf("listen = %q, want %q", c.Listen, s.want)
			}
		})
	}
}

func TestFileKeepsDefaultsForAbsentKeys(t *testing.T) {
	c, err := Load(Options{File: writeFile(t, "capture:\n  queue: 16\nreplay:\n  timeout: 30s\n"), Env: env(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if c.Capture.Queue != 16 || c.Capture.MaxBytes != 8<<20 || c.Replay.Timeout != 30*time.Second || c.Replay.Concurrency != 4 {
		t.Fatalf("got %+v / %+v", c.Capture, c.Replay)
	}
}

func TestEnvSetsNestedAndTypedKeys(t *testing.T) {
	c, err := Load(Options{Env: env(map[string]string{
		"LLMTAP_CAPTURE_MAX_BYTES":   "1024",
		"LLMTAP_CAPTURE_DEDUP":       "false",
		"LLMTAP_REPLAY_TIMEOUT":      "5s",
		"LLMTAP_REPLAY_MAX_COST_USD": "2.5",
		"LLMTAP_LOG_LEVEL":           "debug",
	})})
	if err != nil {
		t.Fatal(err)
	}
	if c.Capture.MaxBytes != 1024 || c.Capture.Dedup || c.Replay.Timeout != 5*time.Second || c.Replay.MaxCostUSD != 2.5 || c.Log.Level != "debug" {
		t.Fatalf("got %+v", c)
	}
}

func TestConfigFileDiscovery(t *testing.T) {
	file := writeFile(t, "store: from-file.db\n")
	t.Run("LLMTAP_CONFIG names the file", func(t *testing.T) {
		c, err := Load(Options{Env: env(map[string]string{"LLMTAP_CONFIG": file})})
		if err != nil || c.Store != "from-file.db" {
			t.Fatalf("store = %q, err = %v", c.Store, err)
		}
	})
	t.Run("llmtap.yaml in the working directory is picked up", func(t *testing.T) {
		t.Chdir(filepath.Dir(file))
		c, err := Load(Options{Env: env(nil)})
		if err != nil || c.Store != "from-file.db" {
			t.Fatalf("store = %q, err = %v", c.Store, err)
		}
	})
	t.Run("an explicitly named file must exist", func(t *testing.T) {
		_, err := Load(Options{File: filepath.Join(t.TempDir(), "missing.yaml"), Env: env(nil)})
		if exit.Code(err) != exit.Usage {
			t.Fatalf("err = %v, want usage error", err)
		}
	})
}

// TC-006: invalid config fails with a usage error naming the field (AC1.2.2).
func TestInvalidConfigNamesTheField(t *testing.T) {
	tests := []struct {
		name  string
		opts  Options
		field string
	}{
		{"bad upstream scheme", Options{Flags: map[string]string{"upstream": "ftp://example.com"}}, "upstream"},
		{"upstream without host", Options{Flags: map[string]string{"upstream": "https://"}}, "upstream"},
		{"relative upstream", Options{Flags: map[string]string{"upstream": "api.anthropic.com"}}, "upstream"},
		{"bad listen address", Options{Flags: map[string]string{"listen": "nonsense"}}, "listen"},
		{"bad log level", Options{Flags: map[string]string{"log.level": "loud"}}, "log.level"},
		{"bad log format", Options{Flags: map[string]string{"log.format": "xml"}}, "log.format"},
		{"unknown yaml key", Options{File: writeFile(t, "upstrem: https://api.anthropic.com\n")}, "upstrem"},
		{"unknown nested yaml key", Options{File: writeFile(t, "capture:\n  qeue: 3\n")}, "qeue"},
		{"broken regex", Options{File: writeFile(t, "redact:\n  patterns:\n    - name: order\n      regex: 'ORD-(\\d{8}'\n")}, "redact.patterns[0].regex"},
		{"pattern without a name", Options{File: writeFile(t, "redact:\n  patterns:\n    - regex: 'x'\n")}, "redact.patterns[0].name"},
		// TC-052: credential headers cannot be allowlisted (AC4.1.2).
		{"credential header allowlisted", Options{File: writeFile(t, "redact:\n  allow_headers: [x-trace, x-api-key]\n")}, "redact.allow_headers"},
		{"authorization allowlisted", Options{File: writeFile(t, "redact:\n  allow_headers: [Authorization]\n")}, "redact.allow_headers"},
		{"bad header name", Options{File: writeFile(t, "redact:\n  allow_headers: ['x trace']\n")}, "redact.allow_headers"},
		{"non-numeric env value", Options{Env: env(map[string]string{"LLMTAP_CAPTURE_QUEUE": "many"})}, "LLMTAP_CAPTURE_QUEUE"},
		{"zero queue", Options{Flags: map[string]string{"capture.queue": "0"}}, "capture.queue"},
		{"empty state directory", Options{Flags: map[string]string{"state_dir": " "}}, "state_dir"},
		{"redaction pattern matching everything", Options{File: writeFile(t, "redact:\n  patterns:\n    - name: any\n      regex: '\\d*'\n")}, "redact.patterns[0]"},
		{"empty redaction key", Options{File: writeFile(t, "redact:\n  keys: [ssn, '']\n")}, "redact.keys"},
		{"zero concurrency", Options{File: writeFile(t, "replay:\n  concurrency: 0\n")}, "replay.concurrency"},
		{"negative budget", Options{File: writeFile(t, "replay:\n  max_cost_usd: -1\n")}, "replay.max_cost_usd"},
		{"unknown flag key", Options{Flags: map[string]string{"nope": "1"}}, "nope"},
		{"malformed yaml", Options{File: writeFile(t, "listen: [unterminated\n")}, "llmtap.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.opts.Env == nil {
				tt.opts.Env = env(nil)
			}
			c, err := Load(tt.opts)
			if err == nil {
				t.Fatalf("Load succeeded: %+v", c)
			}
			if exit.Code(err) != exit.Usage {
				t.Errorf("exit code = %d, want 2 (%v)", exit.Code(err), err)
			}
			if !strings.Contains(err.Error(), tt.field) {
				t.Errorf("error does not name %q: %v", tt.field, err)
			}
		})
	}
}

// TC-007: API keys come from the environment only (AC1.2.3).
func TestAPIKeyInConfigFileRejected(t *testing.T) {
	for _, body := range []string{
		"anthropic_api_key: sk-ant-canary\n",
		"judge:\n  api_key: sk-canary\n",
		"providers:\n  - name: openai\n    apiKey: sk-canary\n",
	} {
		_, err := Load(Options{File: writeFile(t, body), Env: env(nil)})
		if exit.Code(err) != exit.Usage {
			t.Fatalf("%q: err = %v, want usage error", body, err)
		}
		if !strings.Contains(err.Error(), "environment") {
			t.Errorf("error should say keys come from the environment: %v", err)
		}
		if strings.Contains(err.Error(), "canary") {
			t.Errorf("error must not echo the key: %v", err)
		}
	}
}

func TestAPIKeysReadFromEnvironment(t *testing.T) {
	c, err := Load(Options{Env: env(map[string]string{"ANTHROPIC_API_KEY": "sk-ant-canary"})})
	if err != nil {
		t.Fatal(err)
	}
	if c.Keys.Anthropic != "sk-ant-canary" || c.Keys.OpenAI != "" {
		t.Fatalf("keys = %+v", c.Keys)
	}
}

func TestPrintMasksSecretsAndShowsEffectiveValues(t *testing.T) {
	c, err := Load(Options{
		Env:   env(map[string]string{"ANTHROPIC_API_KEY": "sk-ant-canary"}),
		Flags: map[string]string{"upstream": "https://api.anthropic.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := c.Print(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if strings.Contains(out, "canary") {
		t.Fatalf("printed config leaks the API key:\n%s", out)
	}
	for _, want := range []string{"upstream: https://api.anthropic.com", "listen: 127.0.0.1:7070", "anthropic: set", "openai: unset"} {
		if !strings.Contains(out, want) {
			t.Errorf("printed config lacks %q:\n%s", want, out)
		}
	}
}
