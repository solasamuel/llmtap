package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/capture"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/proxy"
	"github.com/solasamuel/llmtap/internal/redact"
)

func (a *app) recordCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "record",
		Short: "Run the capturing proxy in front of an LLM provider",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if a.cfg.Upstream == "" {
				return errRequired("upstream")
			}
			if a.cfg.Store == "" {
				return errRequired("store")
			}
			return a.record(cmd.Context())
		}),
	}
	bind(cmd.Flags(), "upstream", "upstream", "provider base URL to forward to")
	bind(cmd.Flags(), "store", "store", "golden store to write cases to")
	bind(cmd.Flags(), "listen", "listen", "address to listen on (default 127.0.0.1:7070)")
	return cmd
}

// record owns the proxy's lifecycle: listen, serve until ctx is cancelled,
// shut down gracefully, then print the capture summary.
func (a *app) record(ctx context.Context) error {
	upstream, err := url.Parse(a.cfg.Upstream)
	if err != nil { // config.Validate has already accepted it
		return exit.Usagef("upstream: %v", err)
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", a.cfg.Listen)
	if err != nil {
		return exit.Runtimef("listen on %s: %v", a.cfg.Listen, err)
	}
	headers, err := redact.NewHeaders(a.cfg.Redact.AllowHeaders)
	if err != nil { // config.Validate has already accepted them
		return exit.Usagef("redact.allow_headers: %v", err)
	}
	counters := &capture.Counters{}
	// The summary is the result of the command, so it prints at every log level.
	defer func() { fmt.Fprintf(a.stderr, "llmtap: %s", counters.Snapshot()) }()

	// Each exchange is decoded, reassembled if streamed, and normalised. Persistence
	// arrives with the store (epic E5); until then the result is discarded.
	adapters := adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}
	providers := map[string]capture.Provider{}
	for _, ad := range adapters {
		providers[ad.Name()] = ad
	}
	process := capture.NewProcessor(providers, discard, maxDecodedFactor*a.cfg.Capture.MaxBytes)
	pipeline := capture.NewPipeline(a.cfg.Capture.Queue, captureWorkers, process, counters, a.log)

	unused := &unusedConns{conns: map[net.Conn]struct{}{}}
	srv := &http.Server{
		Handler: proxy.New(proxy.Options{
			Upstream:        upstream,
			Log:             a.log,
			Capture:         func(ex *capture.Exchange) { pipeline.TryEnqueue(ex) },
			MaxCaptureBytes: a.cfg.Capture.MaxBytes,
			Counters:        counters,
			Headers:         headers.Filter,
			Match: func(method, path string) (string, bool) {
				ad, err := adapters.Detect(method, path, upstream.Host)
				if err != nil {
					return "", false
				}
				return ad.Name(), true
			},
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ConnState:         unused.track,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	a.log.Info("listening", "addr", ln.Addr().String(), "upstream", a.cfg.Upstream, "store", a.cfg.Store)
	if !isLoopback(a.cfg.Listen) {
		a.log.Warn("listening on an address that is not a loopback address: anyone who can reach it can send requests through this proxy", "listen", a.cfg.Listen)
	}
	a.log.Warn("the golden store is not implemented yet: exchanges are captured and counted, then discarded")

	select {
	case err := <-serveErr:
		return exit.Runtimef("serve: %v", err)
	case <-ctx.Done():
	}
	a.log.Info("shutting down", "drain_timeout", a.cfg.Capture.DrainTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), a.cfg.Capture.DrainTimeout)
	defer cancel()
	unused.close()
	// In-flight requests finish first, then the capture queue drains; both
	// share the drain timeout.
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		_ = pipeline.Close(shutdownCtx)
		return exit.Runtimef("shutdown: %v", err)
	}
	if err := pipeline.Close(shutdownCtx); err != nil {
		return exit.Runtimef("shutdown: %v", err)
	}
	return nil
}

// captureWorkers is how many goroutines process captured exchanges. SQLite
// has one writer, so more workers would only help the CPU-bound steps.
const captureWorkers = 2

// maxDecodedFactor bounds how far a compressed response may expand, as a
// multiple of the capture cap.
const maxDecodedFactor = 8

func discard(context.Context, *capture.Exchange) error { return nil }

// unusedConns tracks connections that have been accepted but have not yet
// sent a request. HTTP clients pre-dial such connections, and
// http.Server.Shutdown waits five seconds before treating one as idle.
// A connection with no request carries no in-flight work, so record closes
// these itself before shutting down.
type unusedConns struct {
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

// track is an http.Server.ConnState hook.
func (u *unusedConns) track(c net.Conn, state http.ConnState) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if state == http.StateNew {
		u.conns[c] = struct{}{}
	} else {
		delete(u.conns, c)
	}
}

func (u *unusedConns) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for c := range u.conns {
		_ = c.Close()
	}
}

// isLoopback reports whether a host:port listen address is reachable only
// from this machine.
func isLoopback(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
