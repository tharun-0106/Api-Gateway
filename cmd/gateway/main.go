// Command gateway is the API gateway.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"api-gateway/internal/clock"
	"api-gateway/internal/config"
	"api-gateway/internal/gateway"
)

func main() {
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var lc net.ListenConfig
	public, err := lc.Listen(ctx, "tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddr, err)
	}
	return gateway.New(cfg, log, clock.Real{}).Serve(ctx, public)
}
