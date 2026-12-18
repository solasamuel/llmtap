package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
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
			return a.record(cmd.Context(), a.cfg.Listen, a.cfg.Capture.DrainTimeout)
		}),
	}
	bind(cmd.Flags(), "upstream", "upstream", "provider base URL to forward to")
	bind(cmd.Flags(), "store", "store", "golden store to write cases to")
	bind(cmd.Flags(), "listen", "listen", "address to listen on (default 127.0.0.1:7070)")
	return cmd
}

// record owns the proxy's lifecycle: listen, serve until ctx is cancelled,
// then shut down gracefully. The proxy handler itself arrives with epic E2;
// until then every request is answered 501.
func (a *app) record(ctx context.Context, listen string, drain time.Duration) error {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return exit.Runtimef("listen on %s: %v", listen, err)
	}
	srv := &http.Server{Handler: notImplementedHandler(), ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	fmt.Fprintf(a.stderr, "llmtap: listening on %s (proxying is not implemented yet)\n", ln.Addr())

	select {
	case err := <-serveErr:
		return exit.Runtimef("serve: %v", err)
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return exit.Runtimef("shutdown: %v", err)
	}
	return nil
}

func notImplementedHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(`{"error":{"type":"llmtap_not_implemented","message":"the capturing proxy is not implemented yet"}}` + "\n"))
	})
}
