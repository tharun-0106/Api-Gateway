// Command gateway is the API gateway. For now it only loads and checks its
// settings; serving traffic is added on top of this.
package main

import (
	"fmt"
	"log/slog"
	"os"

	"api-gateway/internal/config"
)

func main() {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// Secrets (admin token, Redis and Postgres URLs) are deliberately left out.
	log.Info("settings valid",
		"listen_addr", cfg.ListenAddr,
		"admin_addr", cfg.AdminAddr,
		"backends", len(cfg.Backends),
		"quota_mode", cfg.QuotaMode,
		"quota_on_redis_down", cfg.QuotaOnRedisDown,
	)
}
