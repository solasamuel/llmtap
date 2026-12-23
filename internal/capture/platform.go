package capture

import (
	"bytes"
	"context"
	"strings"

	"github.com/solasamuel/llmtap/internal/platform"
)

// firstPartyPath is the endpoint a platform case is stored under: the one
// a replay sends it to.
const firstPartyPath = "/v1/messages"

// Platformed prepares an exchange that went through a cloud platform for
// the processor, which reads the Claude API's own shapes. The request is
// put in first-party form, and a stream in AWS event-stream framing is
// rewritten as the server-sent events it carries. A stream in a framing
// llmtap does not know is skipped as undecodable: it is stored whole or
// not at all. host is the upstream the session records.
func Platformed(host string, next Handler) Handler {
	return PlatformedBy(func(string) string { return host }, next)
}

// PlatformedBy is Platformed for a session with several upstreams: host
// gives the upstream host of a route, by the route's name.
func PlatformedBy(host func(route string) string, next Handler) Handler {
	return func(ctx context.Context, ex *Exchange) error {
		info, ok := platform.Detect(host(ex.Route), ex.Path)
		if !ok {
			return next(ctx, ex)
		}
		ex.Platform = info.Name
		if info.Rewrite {
			body, betas, err := platform.FirstPartyRequest(info, ex.RequestBody)
			if err != nil {
				return StageErr(StageDecode, err)
			}
			ex.RequestBody, ex.Path = body, firstPartyPath
			if len(betas) > 0 && ex.Header.Get("Anthropic-Beta") == "" {
				ex.Header = ex.Header.Clone()
				ex.Header["Anthropic-Beta"] = betas
			}
		}
		if info.Stream && !ex.Stream {
			eventStream := strings.HasPrefix(strings.ToLower(ex.ContentType), "application/vnd.amazon.eventstream")
			if !info.EventStream || !eventStream || ex.ContentEncoding != "" {
				return Skip(SkipUndecodable)
			}
			events, err := platform.DecodeEventStream(ex.ResponseBody)
			if err != nil {
				return Skip(SkipUndecodable)
			}
			var text bytes.Buffer
			for _, e := range events {
				text.WriteString("event: " + e.Type + "\ndata: " + e.Data + "\n\n")
			}
			ex.ResponseBody, ex.Stream = text.Bytes(), true
		}
		return next(ctx, ex)
	}
}
