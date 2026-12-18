package openai

import (
	"net/http"
	"strings"
)

// Match reports whether the request is a Chat Completions call: POST to a
// path ending in /chat/completions. Matching the tail of the path covers
// OpenAI itself, Azure-style deployment paths and compatible local servers.
func (Adapter) Match(method, path string) bool {
	return method == http.MethodPost && strings.HasSuffix(strings.TrimSuffix(path, "/"), "/chat/completions")
}
