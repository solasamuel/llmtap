package adapter_test

import (
	"testing"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
)

func TestRegistryFindsTheAdapterForGenerationEndpoints(t *testing.T) {
	reg := adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}
	tests := []struct {
		method, path string
		want         string // "" = no adapter
	}{
		{"POST", "/v1/messages", "anthropic"},
		{"POST", "/v1/chat/completions", "openai"},
		// Gateways and compatible servers keep the tail of the path.
		{"POST", "/anthropic/v1/messages", "anthropic"},
		{"POST", "/openai/deployments/gpt/chat/completions", "openai"},
		{"POST", "/chat/completions", "openai"},
		{"POST", "/v1/messages/", "anthropic"},
		// Not generation endpoints.
		{"GET", "/v1/messages", ""},
		{"POST", "/v1/messages/count_tokens", ""},
		{"POST", "/v1/messages/batches", ""},
		{"GET", "/v1/models", ""},
		{"POST", "/v1/embeddings", ""},
		{"POST", "/v1/responses", ""},
		{"POST", "/v1/completions", ""},
		{"POST", "/v1/not_messages", ""},
		{"POST", "/", ""},
	}
	for _, tt := range tests {
		a, ok := reg.Find(tt.method, tt.path)
		got := ""
		if ok {
			got = a.Name()
		}
		if got != tt.want {
			t.Errorf("%s %s: adapter %q, want %q", tt.method, tt.path, got, tt.want)
		}
	}
}

func TestEmptyRegistryFindsNothing(t *testing.T) {
	if _, ok := (adapter.Registry{}).Find("POST", "/v1/messages"); ok {
		t.Fatal("empty registry matched")
	}
}
