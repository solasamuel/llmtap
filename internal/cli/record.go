package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/adapter"
	"github.com/solasamuel/llmtap/internal/adapter/anthropic"
	"github.com/solasamuel/llmtap/internal/adapter/openai"
	"github.com/solasamuel/llmtap/internal/capture"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/platform"
	"github.com/solasamuel/llmtap/internal/proxy"
	"github.com/solasamuel/llmtap/internal/redact"
	"github.com/solasamuel/llmtap/internal/route"
	"github.com/solasamuel/llmtap/internal/store"
)

func (a *app) recordCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "record",
		Short: "Run the capturing proxy in front of an LLM provider",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if a.cfg.RouteTable() == nil {
				return exit.Usagef("%v; or declare routes: there", errRequired("upstream"))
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
	bind(cmd.Flags(), "tag", "capture.tags", "label the cases this session stores (comma-separated)")
	bind(cmd.Flags(), "capture-model", "capture.models", "store only cases for these `MODELS`: ids or patterns such as 'claude-opus-*' (comma-separated; default all)")
	bind(cmd.Flags(), "capture-rate", "capture.rate", "store this share of requests, above 0 and up to 1 (default 1); everything is still proxied")
	bindNot(cmd.Flags(), "no-dedup", "capture.dedup", "store every exchange, even when the same request is already stored")
	return cmd
}

// record owns the proxy's lifecycle: listen, serve until ctx is cancelled,
// shut down gracefully, then print the capture summary.
func (a *app) record(ctx context.Context) error {
	routes := a.cfg.RouteTable()
	// Open the store first: a path that is not a golden store is the
	// user's mistake, and they should hear of it before anything listens.
	golden, err := store.OpenGolden(ctx, a.cfg.Store, store.ReadWrite)
	if err != nil {
		return err
	}
	closeStore := func() error {
		if err := golden.Close(); err != nil {
			return exit.Runtimef("closing %s: %v", a.cfg.Store, err)
		}
		return nil
	}
	// In local-only mode a route that leads off the machine's networks
	// is refused before anything listens.
	if err := a.checkRoutesLocal(ctx); err != nil {
		_ = closeStore()
		return err
	}
	counters := &capture.Counters{}
	pipeline, opts, err := a.newRoutedCapture(routes, counters, a.storeSink(golden))
	if err != nil {
		_ = closeStore()
		return err
	}
	if a.cfg.EgressPolicy().LocalOnly {
		// And every connection is checked again where it is dialled.
		t := proxy.NewTransport()
		a.dialer(false).Guard(t)
		opts.Transport = t
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", a.cfg.Listen)
	if err != nil {
		_ = pipeline.Close(ctx)
		_ = closeStore()
		return exit.Runtimef("listen on %s: %v", a.cfg.Listen, err)
	}
	// The summary is the result of the command, so it prints at every log level.
	defer func() { fmt.Fprintf(a.stderr, "llmtap: %s", counters.Snapshot()) }()

	unused := &unusedConns{conns: map[net.Conn]struct{}{}}
	srv := &http.Server{
		Handler:           proxy.New(opts),
		ReadHeaderTimeout: 10 * time.Second,
		ConnState:         unused.track,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	if routes.Implicit() {
		a.log.Info("listening", "addr", ln.Addr().String(), "upstream", a.cfg.Upstream, "store", a.cfg.Store)
	} else {
		a.log.Info("listening", "addr", ln.Addr().String(), "routes", strings.Join(routes.Names(), ","), "store", a.cfg.Store)
	}
	if !isLoopback(a.cfg.Listen) {
		a.log.Warn("listening on an address that is not a loopback address: anyone who can reach it can send requests through this proxy", "listen", a.cfg.Listen)
	}

	select {
	case err := <-serveErr:
		_ = pipeline.Close(ctx)
		_ = closeStore()
		return exit.Runtimef("serve: %v", err)
	case <-ctx.Done():
	}
	a.log.Info("shutting down", "drain_timeout", a.cfg.Capture.DrainTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), a.cfg.Capture.DrainTimeout)
	defer cancel()
	unused.close()
	// In-flight requests finish first, then the capture queue drains; both
	// share the drain timeout.
	// The store closes last, after the queue has drained into it.
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		_ = pipeline.Close(shutdownCtx)
		_ = closeStore()
		return exit.Runtimef("shutdown: %v", err)
	}
	if err := pipeline.Close(shutdownCtx); err != nil {
		_ = closeStore()
		return exit.Runtimef("shutdown: %v", err)
	}
	return closeStore()
}

// storeSink is the capture path's way into the golden store. A request
// that is already stored is reported as a duplicate, which the pipeline
// counts apart from new cases.
func (a *app) storeSink(golden *store.Golden) capture.Sink {
	opts := store.SaveOptions{NoDedup: !a.cfg.Capture.Dedup, Tags: a.cfg.Capture.Tags}
	return func(ctx context.Context, r redact.Redacted) error {
		saved, err := golden.SaveCase(ctx, r, opts)
		switch {
		case err != nil:
			return err
		case saved.Duplicate:
			return capture.ErrDuplicate
		}
		return nil
	}
}

// captureWorkers is how many goroutines process captured exchanges. SQLite
// has one writer, so more workers would only help the CPU-bound steps.
const captureWorkers = 2

// maxDecodedFactor bounds how far a compressed response may expand, as a
// multiple of the capture cap.
const maxDecodedFactor = 8

func discard(context.Context, redact.Redacted) error { return nil }

// newCapture builds everything between the proxy and the sink: the header
// allowlist the proxy applies, and the pipeline that decodes, reassembles,
// normalises and redacts each exchange before the sink sees it. The sink
// takes only redacted cases, so there is no path from here to storage that
// skips redaction.
func (a *app) newCapture(upstream *url.URL, counters *capture.Counters, sink capture.Sink) (*capture.Pipeline, proxy.Options, error) {
	return a.newRoutedCapture(route.Single(upstream), counters, sink)
}

// newRoutedCapture is newCapture for a route table.
func (a *app) newRoutedCapture(routes *route.Table, counters *capture.Counters, sink capture.Sink) (*capture.Pipeline, proxy.Options, error) {
	engine, adapters, err := a.newEngine()
	if err != nil {
		return nil, proxy.Options{}, err
	}
	if sink == nil {
		sink = discard
	}
	providers := map[string]capture.Provider{}
	for _, ad := range adapters {
		providers[ad.Name()] = ad
	}
	filter := capture.Filter{Models: a.cfg.Capture.Models, Rate: a.cfg.Capture.Rate}
	if err := filter.Validate(); err != nil {
		return nil, proxy.Options{}, exit.Usagef("capture filter: %v", err)
	}
	process := capture.NewProcessor(providers, capture.Served(a.identify(routes), capture.Filtered(filter, capture.Redact(engine, sink))), maxDecodedFactor*a.cfg.Capture.MaxBytes)
	hosts := map[string]string{}
	for _, r := range routes.Routes() {
		hosts[r.Name] = r.Upstream.Host
	}
	process = capture.PlatformedBy(func(name string) string { return hosts[name] }, process)
	pipeline := capture.NewPipeline(a.cfg.Capture.Queue, captureWorkers, process, counters, a.log)
	return pipeline, proxy.Options{
		Routes:          routes,
		Log:             a.log,
		Capture:         func(ex *capture.Exchange) { pipeline.TryEnqueue(ex) },
		MaxCaptureBytes: a.cfg.Capture.MaxBytes,
		Counters:        counters,
		Headers:         engine.Headers().Filter,
		Control: proxy.Control{
			AgentHeader: a.cfg.ControlHeaders.Agent,
			Forward:     a.cfg.ControlHeaders.Forward,
			// A label the redaction rules match is a secret in the wrong
			// place: it is refused, not stored.
			Secret: func(v string) bool { _, found := engine.Text(v); return found.Total() > 0 },
		},
		MatchRoute: func(r route.Route, method, path string) (string, bool) {
			if platform.Matches(method, path) {
				return "anthropic", true // Claude, in a cloud platform's URL shape
			}
			ad, err := adapters.Detect(method, path, r.Upstream.Host)
			if err != nil {
				return "", false
			}
			return ad.Name(), true
		},
	}, nil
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

// newEngine builds the redaction engine from the configuration, with the
// salt from the state directory. Every command that puts cases into a
// store goes through it.
func (a *app) newEngine() (*redact.Engine, adapter.Registry, error) {
	adapters := adapter.Registry{anthropic.Adapter{}, openai.Adapter{}}
	salt, err := redact.LoadSalt(a.cfg.StateDir)
	if err != nil {
		return nil, nil, exit.Runtimef("%v", err)
	}
	patterns := make([]redact.Pattern, len(a.cfg.Redact.Patterns))
	for i, p := range a.cfg.Redact.Patterns {
		patterns[i] = redact.Pattern{Name: p.Name, Regex: p.Regex}
	}
	engine, err := redact.New(redact.Options{
		Salt:         salt,
		AllowHeaders: a.cfg.Redact.AllowHeaders,
		Keys:         a.cfg.Redact.Keys,
		Patterns:     patterns,
		Normalise: func(provider string, req, resp []byte) (model.Case, error) {
			ad, ok := adapters.ByName(provider)
			if !ok {
				return model.Case{}, fmt.Errorf("no adapter named %q", provider)
			}
			return ad.Normalise(req, resp)
		},
	})
	if err != nil { // config.Validate has already accepted the rules
		return nil, nil, exit.Usagef("redact: %v", err)
	}
	return engine, adapters, nil
}
