package adapter_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/sse"
)

var registry = adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}

// The real adapters must satisfy the whole interface.
var _ = []adapter.Adapter{anthropic.Adapter{}, openai.Adapter{}}

// TC-036 and TC-044: detection is by method and path, so the same paths on
// any host select the same adapter, and anything else is unsupported
// (AC3.1.1, AC3.3.3).
func TestDetect(t *testing.T) {
	tests := []struct {
		method, path, host string
		want               string // "" = ErrUnsupported
	}{
		{"POST", "/v1/messages", "api.anthropic.com", "anthropic"},
		{"POST", "/v1/chat/completions", "api.openai.com", "openai"},
		{"POST", "/v1/messages", "gateway.internal:8443", "anthropic"},
		{"POST", "/v1/chat/completions", "localhost:11434", "openai"},
		{"POST", "/v1/chat/completions", "", "openai"},
		// Gateways and compatible servers keep the tail of the path.
		{"POST", "/anthropic/v1/messages", "gw", "anthropic"},
		{"POST", "/openai/deployments/gpt/chat/completions", "x.openai.azure.com", "openai"},
		{"POST", "/chat/completions", "gw", "openai"},
		{"POST", "/v1/messages/", "gw", "anthropic"},
		// Not generation endpoints.
		{"GET", "/v1/messages", "api.anthropic.com", ""},
		{"POST", "/v1/messages/count_tokens", "api.anthropic.com", ""},
		{"POST", "/v1/messages/batches", "api.anthropic.com", ""},
		{"GET", "/v1/models", "api.openai.com", ""},
		{"POST", "/v1/embeddings", "api.openai.com", ""},
		{"POST", "/v1/responses", "api.openai.com", ""},
		{"POST", "/v1/completions", "api.openai.com", ""},
		{"POST", "/v1/not_messages", "gw", ""},
		{"POST", "/", "gw", ""},
	}
	for _, tt := range tests {
		a, err := registry.Detect(tt.method, tt.path, tt.host)
		switch {
		case tt.want == "":
			if !errors.Is(err, adapter.ErrUnsupported) {
				t.Errorf("%s %s on %s: err = %v, want ErrUnsupported", tt.method, tt.path, tt.host, err)
			}
		case err != nil:
			t.Errorf("%s %s on %s: %v", tt.method, tt.path, tt.host, err)
		case a.Name() != tt.want:
			t.Errorf("%s %s on %s: adapter %q, want %q", tt.method, tt.path, tt.host, a.Name(), tt.want)
		}
	}
}

func TestEmptyRegistryDetectsNothing(t *testing.T) {
	if _, err := (adapter.Registry{}).Detect("POST", "/v1/messages", "api.anthropic.com"); !errors.Is(err, adapter.ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
}

// fake matches one path and claims some hosts.
type fake struct {
	name  string
	hosts []string
}

func (f fake) Name() string            { return f.name }
func (f fake) Hosts() []string         { return f.hosts }
func (fake) Match(_, path string) bool { return path == "/v1/generate" }
func (fake) ReassembleStream([]sse.Event) (json.RawMessage, error) {
	return nil, nil
}
func (fake) Normalise(_, _ []byte) (model.Case, error) { return model.Case{}, nil }
func (fake) BuildRequest(model.Case, model.Override) ([]byte, error) {
	return nil, nil
}
func (fake) ParseResponse([]byte) (model.Output, model.Usage, error) {
	return model.Output{}, model.Usage{}, nil
}
func (fake) Portable(map[string]json.RawMessage) (adapter.Portable, []string) {
	return adapter.Portable{}, nil
}
func (fake) Translate(adapter.Portable) ([]byte, error) { return nil, nil }

// When two adapters understand the same path, the upstream host decides;
// with no host match the first registered adapter wins (AC3.1.1).
func TestDetectUsesHostAsTiebreak(t *testing.T) {
	reg := adapter.Registry{fake{"first", []string{"api.first.example"}}, fake{"second", []string{"api.second.example"}}}
	for host, want := range map[string]string{
		"api.second.example":     "second",
		"API.Second.Example:443": "second",
		"api.first.example":      "first",
		"elsewhere.example":      "first",
		"":                       "first",
		"[::1]:8080":             "first",
	} {
		a, err := reg.Detect("POST", "/v1/generate", host)
		if err != nil || a.Name() != want {
			t.Errorf("host %q: got %v, %v; want %s", host, a, err, want)
		}
	}
}

func TestByName(t *testing.T) {
	if a, ok := registry.ByName("openai"); !ok || a.Name() != "openai" {
		t.Errorf("ByName(openai) = %v, %v", a, ok)
	}
	if _, ok := registry.ByName("nope"); ok {
		t.Error("ByName found an adapter that is not registered")
	}
}

func TestUnsupportedCarriesItsReason(t *testing.T) {
	err := adapter.Unsupported("multi-choice")
	if !errors.Is(err, adapter.ErrUnsupported) {
		t.Fatalf("Unsupported() is not ErrUnsupported: %v", err)
	}
	if adapter.Reason(err) != "multi-choice" || !strings.Contains(err.Error(), "multi-choice") {
		t.Errorf("reason = %q, message = %q", adapter.Reason(err), err)
	}
	if adapter.Reason(errors.New("other")) != "" {
		t.Error("Reason of an unrelated error is not empty")
	}
	if adapter.Reason(adapter.ErrUnsupported) != "" {
		t.Error("bare ErrUnsupported has a reason")
	}
}
