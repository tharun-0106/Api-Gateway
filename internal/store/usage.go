package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// PeriodOf returns the billing period, a UTC calendar month such as
// "2027-01", that t falls in.
func PeriodOf(t time.Time) string { return t.UTC().Format("2006-01") }

// UsageTotal is one source's cumulative count for a customer and period.
type UsageTotal struct {
	CustomerID string
	Period     string
	Used       int64
}

// RecordUsage stores a source's cumulative totals in one statement: all of them
// or none. The stored values only ever grow, so sending the same total twice,
// or an older total after a newer one, changes nothing. No two totals may be
// for the same customer and period.
func (s *Store) RecordUsage(ctx context.Context, sourceID string, totals []UsageTotal) error {
	customers := make([]pgtype.UUID, len(totals))
	periods := make([]string, len(totals))
	used := make([]int64, len(totals))
	for i, t := range totals {
		uid, ok := parseID(t.CustomerID)
		if !ok {
			return fmt.Errorf("record usage: %w", ErrNotFound)
		}
		customers[i], periods[i], used[i] = uid, t.Period, t.Used
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	_, err := s.pool.Exec(ctx, `
		INSERT INTO usage_counters (source_id, customer_id, period, used)
		SELECT $1, * FROM unnest($2::uuid[], $3::text[], $4::bigint[])
		ON CONFLICT (source_id, customer_id, period)
		DO UPDATE SET used = GREATEST(usage_counters.used, EXCLUDED.used)`,
		sourceID, customers, periods, used)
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
