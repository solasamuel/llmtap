package capture

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/solasamuel/llmtap/internal/model"
)

// Exchange is one request/response pair as it crossed the proxy, before
// normalisation and redaction. It never holds credential headers.
type Exchange struct {
	Provider string // adapter that matched the request, e.g. "anthropic"
	Method   string
	Path     string
	// Header holds only request headers known to be safe (see SafeHeaders).
	Header http.Header

	Status          int
	ContentEncoding string // of ResponseBody, as sent by the upstream
	Stream          bool   // the response was a server-sent event stream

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

// SafeHeaders are the request headers an Exchange may keep. Everything
// else, credentials included, is dropped at the proxy and is never held
// beyond the request. Redaction (epic E4) owns the configurable allowlist
// applied before persistence; this list is the floor beneath it.
var SafeHeaders = []string{"Content-Type", "Anthropic-Version", "Anthropic-Beta"}

// PickSafeHeaders copies the safe headers out of h.
func PickSafeHeaders(h http.Header) http.Header {
	out := http.Header{}
	for _, name := range SafeHeaders {
		if v := h.Values(name); len(v) > 0 {
			out[name] = append([]string(nil), v...)
		}
	}
	return out
}
