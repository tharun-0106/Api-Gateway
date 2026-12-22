// Package store is the gateway's access to Postgres: customers, API keys, plans
// and the usage record. Postgres is the billing record, so every query here is
// bounded by a timeout and every error says which operation failed.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Store runs queries against one Postgres database.
type Store struct {
	pool    *pgxpool.Pool
	timeout time.Duration // per call, connecting included
}

// Open prepares a connection pool for databaseURL. It does not connect: the
// gateway must start, and keep serving cached keys, while Postgres is down.
func Open(databaseURL string, timeout time.Duration) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		// The parse error can quote the URL, password included.
		return nil, fmt.Errorf("parse database URL: invalid format")
	}
	cfg.ConnConfig.ConnectTimeout = timeout
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}
	return &Store{pool: pool, timeout: timeout}, nil
}

// Close closes every connection.
func (s *Store) Close() { s.pool.Close() }

// Ping checks that Postgres answers within the timeout.
func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}
	return nil
}
