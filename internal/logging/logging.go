// Package logging builds llmtap's logger and defines what may be logged
// about an HTTP exchange. Logs go to stderr; stdout belongs to reports and
// MCP frames.
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// New returns a logger writing to w. Level is debug, info, warn or error;
// format is text or json.
func New(w io.Writer, level, format string) (*slog.Logger, error) {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "info":
		lvl = slog.LevelInfo
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		return nil, fmt.Errorf("unknown log level %q", level)
	}
	opts := &slog.HandlerOptions{Level: lvl}
	switch format {
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	default:
		return nil, fmt.Errorf("unknown log format %q", format)
	}
}

// Exchange is everything llmtap is allowed to log about a request and its
// response: method, path, status, sizes and timings. It has no field for a
// header, a query string or a body, so those cannot be logged through it.
// Log requests with this type, never with *http.Request.
type Exchange struct {
	Method        string
	Path          string
	Status        int
	RequestBytes  int64
	ResponseBytes int64
	Duration      time.Duration
	TTFB          time.Duration
}

// FromRequest copies the loggable parts of r: the method and the URL path.
// The query string, userinfo, headers and body are left behind.
func FromRequest(r *http.Request) Exchange {
	return Exchange{Method: r.Method, Path: r.URL.Path}
}

// LogValue implements slog.LogValuer.
func (e Exchange) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("method", e.Method),
		slog.String("path", e.Path),
		slog.Int("status", e.Status),
		slog.Int64("request_bytes", e.RequestBytes),
		slog.Int64("response_bytes", e.ResponseBytes),
		slog.Int64("duration_ms", e.Duration.Milliseconds()),
		slog.Int64("ttfb_ms", e.TTFB.Milliseconds()),
	)
}
