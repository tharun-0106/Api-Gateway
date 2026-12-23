// Package gateway assembles the parts into a running gateway: the balancer,
// health checks, API key checks, the proxy and its middleware, and the HTTP
// servers.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"api-gateway/internal/auth"
	"api-gateway/internal/balancer"
	"api-gateway/internal/clock"
	"api-gateway/internal/config"
	"api-gateway/internal/health"
	"api-gateway/internal/metrics"
	"api-gateway/internal/proxy"
	"api-gateway/internal/quota"
	"api-gateway/internal/store"
	"api-gateway/internal/usage"
)

// The admin port only serves small local endpoints.
const adminTimeout = 5 * time.Second

// drainTimeout is how long a stopping gateway keeps trying to write its last
// usage totals.
const drainTimeout = 10 * time.Second

// releaseTimeout is how long it keeps trying to give back its leases after that.
// Any that are left expire on their own.
const releaseTimeout = 3 * time.Second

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
	clk     clock.Clock
	store   *store.Store
	pool    *balancer.Pool
	checker *health.Checker
	keys    *auth.Cache
	limiter *quota.Limiter // nil only in tests that do without quotas
	usage   *usage.Recorder
	metrics *metrics.Metrics
	handler http.Handler

	draining atomic.Bool // set once shutdown starts; /readyz then fails
}

// New builds a gateway from cfg that finds customers in st and shares their
// quota through rdb. Nothing runs until Serve. The caller closes st and rdb
// after Serve returns.
func New(cfg config.Config, log *slog.Logger, clk clock.Clock, st *store.Store, rdb *redis.Client) *Gateway {
	return build(cfg, log, clk, st, rdb, st.LookupKey)
}

// build is New with the key lookup passed separately, and without quotas if rdb
// is nil, so tests of the proxy layer can run without Postgres or Redis.
func build(cfg config.Config, log *slog.Logger, clk clock.Clock, st *store.Store, rdb *redis.Client, lookup auth.Lookup) *Gateway {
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

	keys := auth.NewCache(lookup, clk, cfg.AuthCacheTTL, cfg.AuthCacheSize, log)

	g := &Gateway{cfg: cfg, log: log, clk: clk, store: st, pool: pool, checker: checker, keys: keys}
	g.usage = usage.New(func(ctx context.Context, source string, totals []store.UsageTotal) error {
		err := st.RecordUsage(ctx, source, totals)
		g.metrics.UsageWrite(err)
		return err
	}, clk, log)
	g.metrics = metrics.New(pool.Snapshot, g.usage.Unwritten)
	var limited http.Handler = p
	if rdb != nil {
		opts := quota.Options{
			Timeout: cfg.RedisTimeout,
			Open:    cfg.QuotaOnRedisDown == config.RedisDownOpen,

			OnCall:     g.metrics.RedisCall,
			OnDecision: g.metrics.Decision,
			OnLease:    g.metrics.Lease,
		}
		if cfg.QuotaMode == config.QuotaBatch {
			opts.Batch = &quota.BatchOptions{
				Gateway:        g.usage.Source(),
				Size:           cfg.BatchSize,
				LeaseTime:      cfg.LeaseTime,
				Margin:         cfg.LeaseSafetyMargin,
				ReportInterval: cfg.ReportInterval,
				IdleRelease:    cfg.IdleRelease,
			}
		}
		g.limiter = quota.NewLimiter(rdb, opts, g.recordedUsage, clk, log)
		if opts.Batch != nil {
			g.metrics.WatchGateways(g.limiter.Gateways)
		}
		limited = quota.Middleware(g.limiter, g.usage.Add)(p)
	}

	// Request ID first, so every log line and error body has one. The log
	// next, so refused requests are logged too. Then the key check, so a
	// client without a valid key learns nothing more, not even the body limit.
	// Quota last, so a request refused for another reason does not use any.
	g.handler = proxy.RequestID(proxy.AccessLog(log, clk, g.metrics.Request)(auth.Middleware(keys)(proxy.BodyLimit(cfg.MaxBodyBytes)(limited))))
	return g
}

// recordedUsage returns a customer's total from Postgres. It writes this
// gateway's own count first, so only other gateways' last moments are missing.
func (g *Gateway) recordedUsage(ctx context.Context, customerID, period string) (int64, error) {
	if err := g.usage.FlushCustomer(ctx, customerID, period); err != nil {
		return 0, err
	}
	return g.store.Usage(ctx, customerID, period)
}

// Handler is the client-facing handler.
func (g *Gateway) Handler() http.Handler { return g.handler }

// Serve runs health checks, serves client traffic on public and the admin
// endpoints on admin until ctx ends, then shuts both servers down.
func (g *Gateway) Serve(ctx context.Context, public, admin net.Listener) error {
	// Health checks and other periodic work outlive ctx: they keep running
	// while requests drain.
	bgCtx, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBackground()
	go g.checker.Run(bgCtx)
	go g.keys.Run(bgCtx)
	go g.usage.Run(bgCtx, g.cfg.UsageFlushInterval)
	if g.limiter != nil {
		go g.limiter.Run(bgCtx)
	}

	errorLog := slog.NewLogLogger(g.log.Handler(), slog.LevelWarn)
	publicSrv := &http.Server{
		Handler:           g.handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      g.cfg.BackendResponseTimeout + writeTimeoutExtra,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          errorLog,
	}
	adminSrv := &http.Server{
		Handler:           g.adminHandler(),
		ReadHeaderTimeout: adminTimeout,
		ReadTimeout:       adminTimeout,
		WriteTimeout:      adminTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          errorLog,
	}

	errc := make(chan error, 2)
	go func() { errc <- serve("client", publicSrv, public) }()
	go func() { errc <- serve("admin", adminSrv, admin) }()
	g.log.Info("serving", "client_addr", public.Addr().String(), "admin_addr", admin.Addr().String(),
		"usage_source", g.usage.Source())

	var serveErr error
	select {
	case serveErr = <-errc: // one server failed; stop the other too
	case <-ctx.Done():
	}
	return errors.Join(serveErr, g.shutdown(publicSrv, adminSrv))
}

// shutdown stops the gateway in order. /readyz fails first, so anything
// routing by readiness stops sending traffic. The client server then stops
// accepting connections and waits up to ShutdownTimeout for active requests.
// Requests still running after that are cut off. Then no more usage can be
// counted, the last totals are written, and leases are given back. The admin
// server goes last, so /readyz can report draining the whole time.
func (g *Gateway) shutdown(publicSrv, adminSrv *http.Server) error {
	g.draining.Store(true)
	g.log.Info("draining", "timeout", g.cfg.ShutdownTimeout.String())

	var errs []error
	ctx, cancel := context.WithTimeout(context.Background(), g.cfg.ShutdownTimeout)
	defer cancel()
	if err := publicSrv.Shutdown(ctx); err != nil {
		cutOff := 0
		for _, s := range g.pool.Snapshot() {
			cutOff += s.Active
		}
		g.log.Warn("shutdown timed out; cutting off active requests", "active", cutOff)
		errs = append(errs, wrapShutdown("client", err), wrapShutdown("client", publicSrv.Close()))
	}

	recorded := true
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), drainTimeout)
	defer cancelDrain()
	if err := g.usage.Drain(drainCtx); err != nil {
		recorded = false
		errs = append(errs, fmt.Errorf("usage of %d requests is lost: %w", g.usage.Unwritten(), err))
	}
	if g.limiter != nil {
		releaseCtx, cancelRelease := context.WithTimeout(context.Background(), releaseTimeout)
		defer cancelRelease()
		g.limiter.Close(releaseCtx)
		if recorded {
			g.limiter.CatchUp(drainCtx) // no other gateway knows what this one let through
		}
	}

	adminCtx, cancelAdmin := context.WithTimeout(context.Background(), adminTimeout)
	defer cancelAdmin()
	errs = append(errs, wrapShutdown("admin", adminSrv.Shutdown(adminCtx)))
	return errors.Join(errs...)
}

// serve runs srv on l. It returns nil once Shutdown has been called.
func serve(name string, srv *http.Server, l net.Listener) error {
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve %s traffic: %w", name, err)
	}
	return nil
}

func wrapShutdown(name string, err error) error {
	if err != nil {
		return fmt.Errorf("shut down %s server: %w", name, err)
	}
	return nil
}
