// Command gateway is the API gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"api-gateway/internal/clock"
	"api-gateway/internal/config"
	"api-gateway/internal/gateway"
	"api-gateway/internal/probe"
	"api-gateway/internal/quota"
	"api-gateway/internal/store"
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe /healthz on ADMIN_ADDR and exit")
	flag.Parse()
	if *healthcheck {
		// The container image has no shell or curl, so Docker runs this.
		addr := os.Getenv("ADMIN_ADDR")
		if addr == "" {
			addr = ":9090"
		}
		if err := probe.Local(addr, "/healthz", 2*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// Secrets (admin token, Redis and Postgres URLs) are deliberately left out.
	log.Info("starting",
		"listen_addr", cfg.ListenAddr,
		"admin_addr", cfg.AdminAddr,
		"backends", len(cfg.Backends),
		"quota_mode", cfg.QuotaMode,
		"quota_on_redis_down", cfg.QuotaOnRedisDown,
	)
	if err := run(cfg, log); err != nil {
		log.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
	log.Info("gateway stopped")
}

func run(cfg config.Config, log *slog.Logger) error {
	if cfg.QuotaMode == config.QuotaBatch {
		return errors.New("QUOTA_MODE=batch is not available yet; use simple")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var lc net.ListenConfig
	public, err := lc.Listen(ctx, "tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddr, err)
	}
	admin, err := lc.Listen(ctx, "tcp", cfg.AdminAddr)
	if err != nil {
		_ = public.Close()
		return fmt.Errorf("listen on %s: %w", cfg.AdminAddr, err)
	}
	// Postgres and Redis need not be up yet: both connect on first use.
	st, err := store.Open(cfg.DatabaseURL, cfg.PostgresTimeout)
	if err != nil {
		_ = public.Close()
		_ = admin.Close()
		return err
	}
	defer st.Close()
	rdb, err := quota.Open(cfg.RedisURL, cfg.RedisTimeout)
	if err != nil {
		_ = public.Close()
		_ = admin.Close()
		return err
	}
	defer func() { _ = rdb.Close() }()
	return gateway.New(cfg, log, clock.Real{}, st, rdb).Serve(ctx, public, admin)
}
