// Package gateway assembles the parts into a running gateway: the balancer,
// health checks, the proxy and its middleware, and the HTTP servers.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"api-gateway/internal/balancer"
	"api-gateway/internal/clock"
	"api-gateway/internal/config"
	"api-gateway/internal/health"
	"api-gateway/internal/proxy"
)

// Client-facing server limits. The write timeout must outlast the backend
// response timeout, or slow backends would be cut off as a broken connection
// instead of getting a clear 504.
const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = time.Minute // a whole request, body included
	idleTimeout       = 2 * time.Minute
	maxHeaderBytes    = 1 << 20
	writeTimeoutExtra = time.Minute // added to the backend response timeout
)

// Gateway is one gateway process.
type Gateway struct {
	cfg     config.Config
	log     *slog.Logger
	pool    *balancer.Pool
	checker *health.Checker
	handler http.Handler
}

// New builds a gateway from cfg. Nothing runs until Serve.
func New(cfg config.Config, log *slog.Logger, clk clock.Clock) *Gateway {
	pool := balancer.New(cfg.Backends)
	checker := health.New(pool, clk, health.Options{
		Interval:  cfg.HealthInterval,
		Timeout:   cfg.HealthTimeout,
		Failures:  cfg.HealthFailures,
		Successes: cfg.HealthSuccesses,
	}, log)
	p := proxy.New(pool, proxy.Options{
		DialTimeout:     cfg.BackendDialTimeout,
		ResponseTimeout: cfg.BackendResponseTimeout,
	}, log)

	// Request ID first, so every log line and error body has one; the log
	// before the body limit, so refused bodies are logged too.
	h := proxy.RequestID(proxy.AccessLog(log, clk)(proxy.BodyLimit(cfg.MaxBodyBytes)(p)))

	return &Gateway{cfg: cfg, log: log, pool: pool, checker: checker, handler: h}
}

// Handler is the client-facing handler.
func (g *Gateway) Handler() http.Handler { return g.handler }

// Serve runs health checks and serves client traffic on public until ctx ends,
// then shuts the server down.
func (g *Gateway) Serve(ctx context.Context, public net.Listener) error {
	// Health checks outlive ctx: they keep running while requests drain.
	checkCtx, stopChecks := context.WithCancel(context.WithoutCancel(ctx))
	defer stopChecks()
	go g.checker.Run(checkCtx)

	srv := &http.Server{
		Handler:           g.handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      g.cfg.BackendResponseTimeout + writeTimeoutExtra,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(g.log.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(public) }()
	g.log.Info("serving client traffic", "addr", public.Addr().String())

	select {
	case err := <-errc:
		return fmt.Errorf("serve client traffic: %w", err)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), g.cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down client server: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve client traffic: %w", err)
	}
	return nil
}
