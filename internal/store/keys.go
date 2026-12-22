package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"api-gateway/internal/apikey"
)

// CreateKey stores the hash of a new key for a customer and returns the key's
// ID. The key itself never reaches this package.
func (s *Store) CreateKey(ctx context.Context, customerID string, hash apikey.Hash) (string, error) {
	uid, ok := parseID(customerID)
	if !ok {
		return "", fmt.Errorf("create key: %w", ErrNotFound)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var id string
	err := s.pool.QueryRow(ctx,
		`INSERT INTO api_keys (customer_id, key_hash) VALUES ($1, $2) RETURNING id::text`,
		uid, hash[:]).Scan(&id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return "", fmt.Errorf("create key: %w", ErrNotFound) // no such customer
	}
	if err != nil {
		return "", fmt.Errorf("create key: %w", err)
	}
	return id, nil
}

// RevokeKey stops a key from working. Revoking it again is not an error and
// keeps the first revocation time.
func (s *Store) RevokeKey(ctx context.Context, keyID string) error {
	uid, ok := parseID(keyID)
	if !ok {
		return fmt.Errorf("revoke key: %w", ErrNotFound)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tag, err := s.pool.Exec(ctx,
		`UPDATE api_keys SET revoked_at = COALESCE(revoked_at, now()) WHERE id = $1`, uid)
	if err != nil {
		return fmt.Errorf("revoke key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("revoke key: %w", ErrNotFound)
	}
	return nil
}

// LookupKey returns the customer, with its current plan, that owns the key
// with this hash. A revoked or unknown key gives ErrNotFound.
func (s *Store) LookupKey(ctx context.Context, hash apikey.Hash) (Customer, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	c, err := scanCustomer(s.pool.QueryRow(ctx, `
		SELECT `+customerColumns+`
		FROM api_keys k
		JOIN customers c ON c.id = k.customer_id
		JOIN plans p ON p.id = c.plan_id
		WHERE k.key_hash = $1 AND k.revoked_at IS NULL`, hash[:]))
	if err != nil {
		return Customer{}, fmt.Errorf("look up key: %w", notFound(err))
	}
	return c, nil
}
