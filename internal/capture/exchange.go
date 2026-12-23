package capture

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

// Exchange is one request/response pair as it crossed the proxy, before
// normalisation and body redaction. It never holds credential headers.
type Exchange struct {
	Provider string // adapter that matched the request, e.g. "anthropic"
	// Route names the route the request matched. Path is the path the
	// upstream was sent: the request path with the route's prefix removed.
	Route string
	// Private: the route is marked private, so the case must stay on
	// local hosts.
	Private bool
	// Agent is the agent label of the request: validated, or empty.
	Agent  string
	Method string
	Path   string
	// Header holds only the request headers the redaction allowlist lets
	// through. Credentials are dropped at the proxy and never held beyond
	// the request.
	Header http.Header

	Status          int
	ContentEncoding string // of ResponseBody, as sent by the upstream
	Stream          bool   // the response was a server-sent event stream
	ContentType     string // of the response, as sent by the upstream
	// Platform is the cloud platform the exchange went through, or "" for
	// the provider's own API.
	Platform string

	RequestBody  []byte // as sent by the client
	ResponseBody []byte // as sent by the upstream, still encoded

	StartedAt time.Time
	TTFB      time.Duration // until the response headers arrived
	Latency   time.Duration // until the response body ended

	// Response is the decoded response in non-streaming shape. The
	// processor fills it in; the proxy leaves it nil.
	Response json.RawMessage
	// Case is the normalised exchange. The processor fills it in.
	Case *model.Case
}
