// Package platform recognises Claude traffic that goes through a cloud
// platform and not through Anthropic's own API, and turns what it can
// into the first-party form the rest of llmtap works on.
//
// The URL shapes were checked against each platform's documentation on
// 2026-12-20.
package platform

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/solasamuel/llmtap/internal/jsonx"
)

// Platform names, as recorded with a case.
const (
	Bedrock = "bedrock" // Amazon Bedrock: sets its own prices
	Vertex  = "vertex"  // Google Cloud Vertex AI, Google managed: sets its own prices
	Foundry = "foundry" // Microsoft Foundry: Anthropic's prices
	AWS     = "aws"     // Claude Platform on AWS, run by Anthropic: Anthropic's prices
)

// Info is what a request's host and path say about it.
type Info struct {
	Name string
	// Model is the model id taken from the path. Empty when the platform
	// carries it in the body, like the Claude API.
	Model string
	// Rewrite: the body is not a Claude API body as it stands. It has no
	// model, and names the API version in a field.
	Rewrite bool
	// Stream: the path itself asks for a streamed response.
	Stream bool
	// EventStream: a streamed response comes in AWS event-stream framing,
	// not as server-sent events.
	EventStream bool
}

const (
	bedrockPrefix = "/model/"
	vertexMarker  = "/publishers/anthropic/models/"
)

// Detect reports the platform a request to host and path belongs to, and
// false for the Claude API itself or anything it does not recognise.
//
// Bedrock's InvokeModel and Vertex are told by their paths, whatever the
// host, so they are recognised behind a gateway too. The platforms that
// serve the Claude API's own path are told by their host.
func Detect(host, path string) (Info, bool) {
	if rest, ok := strings.CutPrefix(path, bedrockPrefix); ok {
		id, verb, ok := strings.Cut(rest, "/")
		if name, err := url.PathUnescape(id); ok && err == nil && name != "" {
			switch verb {
			case "invoke":
				return Info{Name: Bedrock, Model: name, Rewrite: true}, true
			case "invoke-with-response-stream":
				return Info{Name: Bedrock, Model: name, Rewrite: true, Stream: true, EventStream: true}, true
			}
		}
		return Info{}, false
	}
	if i := strings.Index(path, vertexMarker); i >= 0 {
		name, verb, _ := strings.Cut(path[i+len(vertexMarker):], ":")
		if name != "" && !strings.Contains(name, "/") {
			switch verb {
			case "rawPredict":
				return Info{Name: Vertex, Model: name, Rewrite: true}, true
			case "streamRawPredict":
				return Info{Name: Vertex, Model: name, Rewrite: true, Stream: true}, true
			}
		}
		return Info{}, false
	}
	if !strings.HasSuffix(strings.TrimSuffix(path, "/"), "/v1/messages") {
		return Info{}, false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	switch {
	case strings.HasPrefix(host, "bedrock-mantle.") && strings.HasSuffix(host, ".api.aws"):
		return Info{Name: Bedrock}, true
	case strings.HasPrefix(host, "aws-external-anthropic.") && strings.HasSuffix(host, ".api.aws"):
		return Info{Name: AWS}, true
	case strings.HasSuffix(host, ".services.ai.azure.com"):
		return Info{Name: Foundry}, true
	}
	return Info{}, false
}

// Matches reports whether a request is a Claude generation call in a
// platform's own URL shape. The shapes that end in /v1/messages are the
// Anthropic adapter's to match.
func Matches(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	info, ok := Detect("", path)
	return ok && info.Rewrite
}

// FirstPartyRequest turns a platform request body into the Claude API
// body it stands for: the model from the path is put in, "stream" is set
// when the path asked for a stream, and the platform's anthropic_version
// field is taken out, since it names the platform's contract and not a
// Claude API version. Betas a platform takes in the body are returned,
// for the header the Claude API takes them in. A body that needs none of
// this is returned as it was.
func FirstPartyRequest(info Info, body []byte) ([]byte, []string, error) {
	if !info.Rewrite {
		return body, nil, nil
	}
	top, err := jsonx.Object(body)
	if err != nil {
		return nil, nil, errors.New("the request body is not a JSON object")
	}
	var betas []string
	if raw, ok := top["anthropic_beta"]; ok {
		_ = json.Unmarshal(raw, &betas)
		delete(top, "anthropic_beta")
	}
	delete(top, "anthropic_version")
	if top["model"], err = jsonx.Marshal(info.Model); err != nil {
		return nil, nil, err
	}
	if info.Stream {
		top["stream"] = json.RawMessage("true")
	}
	out, err := jsonx.Marshal(top)
	return out, betas, err
}
