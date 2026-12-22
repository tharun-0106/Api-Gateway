package store

import (
	"context"
	"fmt"
	"time"
)

// PeriodOf returns the billing period, a UTC calendar month such as
// "2027-01", that t falls in.
func PeriodOf(t time.Time) string { return t.UTC().Format("2006-01") }

// RecordUsage stores used, a source's cumulative total for a customer and
// period. The stored value only ever grows, so sending the same total twice,
// or an older total after a newer one, changes nothing.
func (s *Store) RecordUsage(ctx context.Context, sourceID, customerID, period string, used int64) error {
	uid, ok := parseID(customerID)
	if !ok {
		return fmt.Errorf("record usage: %w", ErrNotFound)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	_, err := s.pool.Exec(ctx, `
		INSERT INTO usage_counters (source_id, customer_id, period, used)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (source_id, customer_id, period)
		DO UPDATE SET used = GREATEST(usage_counters.used, EXCLUDED.used)`,
		sourceID, uid, period, used)
	if err != nil {
		return fmt.Errorf("record usage: %w", err)
	}
	return nil
}

// Usage returns a customer's total for a period: the sum over every source.
// A customer with no usage yet has 0.
func (s *Store) Usage(ctx context.Context, customerID, period string) (int64, error) {
	uid, ok := parseID(customerID)
	if !ok {
		return 0, fmt.Errorf("sum usage: %w", ErrNotFound)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var used int64
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(used), 0)::bigint FROM usage_counters
		WHERE customer_id = $1 AND period = $2`, uid, period).Scan(&used)
	if err != nil {
		return 0, fmt.Errorf("sum usage: %w", err)
	}
	return used, nil
}
