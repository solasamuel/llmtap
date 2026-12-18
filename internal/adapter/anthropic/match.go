package anthropic

import (
	"net/http"
	"strings"
)

// Match reports whether the request is a Messages API generation call:
// POST to a path ending in /v1/messages. Token counting and batches live
// under that path and are not generation calls.
func (Adapter) Match(method, path string) bool {
	return method == http.MethodPost && strings.HasSuffix(strings.TrimSuffix(path, "/"), "/v1/messages")
}
