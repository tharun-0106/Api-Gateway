// Command migrate applies the database migrations and exits. It runs once
// before the gateways start, so gateways never need permission to change the
// schema.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"api-gateway/internal/store"
)

const (
	connectTimeout = 5 * time.Second
	// Migrations wait for each other through an advisory lock, so this allows
	// for waiting as well as running.
	runTimeout = 2 * time.Minute
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("migration failed", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	s, err := store.Open(url, connectTimeout)
	if err != nil {
		return err
	}
	defer s.Close()

	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	m, err := s.Migrator(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = m.Close() }()

	results, err := m.Up(ctx)
	for _, r := range results {
		log.Info("applied migration", "file", r.Source.Path, "duration_ms", r.Duration.Milliseconds())
	}
	if err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	version, err := m.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	log.Info("database is up to date", "version", version, "applied", len(results))
	return nil
}
