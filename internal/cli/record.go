package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/capture"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/logging"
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
// shut down gracefully, then print the capture summary. The proxy handler
// itself arrives with epic E2; until then every request is answered 501 and
// nothing is captured.
func (a *app) record(ctx context.Context) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", a.cfg.Listen)
	if err != nil {
		return exit.Runtimef("listen on %s: %v", a.cfg.Listen, err)
	}
	counters := &capture.Counters{}
	// The summary is the result of the command, so it prints at every log level.
	defer func() { fmt.Fprintf(a.stderr, "llmtap: %s", counters.Snapshot()) }()

	unused := &unusedConns{conns: map[net.Conn]struct{}{}}
	srv := &http.Server{
		Handler:           a.notImplementedHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		ConnState:         unused.track,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	a.log.Info("listening", "addr", ln.Addr().String(), "upstream", a.cfg.Upstream, "store", a.cfg.Store)
	a.log.Warn("the capturing proxy is not implemented yet: requests are answered 501 and nothing is captured")

	select {
	case err := <-serveErr:
		return exit.Runtimef("serve: %v", err)
	case <-ctx.Done():
	}
	a.log.Info("shutting down", "drain_timeout", a.cfg.Capture.DrainTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), a.cfg.Capture.DrainTimeout)
	defer cancel()
	unused.close()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return exit.Runtimef("shutdown: %v", err)
	}
	return nil
}

func (a *app) notImplementedHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		body := []byte(`{"error":{"type":"llmtap_not_implemented","message":"the capturing proxy is not implemented yet"}}` + "\n")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		n, _ := w.Write(body)

		ex := logging.FromRequest(r)
		ex.Status = http.StatusNotImplemented
		ex.RequestBytes = max(r.ContentLength, 0)
		ex.ResponseBytes = int64(n)
		ex.Duration = time.Since(start)
		a.log.Debug("request", "http", ex)
	})
}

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
