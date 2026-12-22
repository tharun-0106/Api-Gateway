package store

import (
	"context"
	"embed"
	"fmt"
	"hash/fnv"
	"io/fs"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migrator returns a goose provider over the embedded migrations. While it
// runs it holds a Postgres advisory lock, so two migrators started together
// apply each migration once. Close it when done; the pool stays open.
func (s *Store) Migrator(ctx context.Context) (*goose.Provider, error) {
	dir, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return nil, fmt.Errorf("open embedded migrations: %w", err)
	}
	lockID, err := s.migrationLockID(ctx)
	if err != nil {
		return nil, err
	}
	// Retry every second for up to two minutes. goose's default of every 5 s
	// makes a short wait for another migrator needlessly long.
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockID(lockID), lock.WithLockTimeout(1, 120))
	if err != nil {
		return nil, fmt.Errorf("create migration lock: %w", err)
	}
	p, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(s.pool), dir,
		goose.WithSessionLocker(locker))
	if err != nil {
		return nil, fmt.Errorf("create migrator: %w", err)
	}
	return p, nil
}

// migrationLockID is derived from the schema being migrated. Migrations of
// different schemas cannot conflict, so they need not wait for each other;
// tests rely on that to migrate one schema each in parallel.
func (s *Store) migrationLockID(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var schema string
	if err := s.pool.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return 0, fmt.Errorf("read current schema: %w", err)
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte("api-gateway migrations " + schema))
	return int64(h.Sum64()), nil //nolint:gosec // any 64 bits will do; wrapping is fine
}
