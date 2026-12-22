package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	// ErrNotFound means the customer or key does not exist. An ID that is not
	// a valid UUID cannot exist either, so it gives this error too.
	ErrNotFound = errors.New("not found")
	// ErrUnknownPlan means the plan named does not exist.
	ErrUnknownPlan = errors.New("unknown plan")
)

// Plan is a customer's limits.
type Plan struct {
	ID        string
	PerMinute int64
	PerMonth  int64
}

// Customer is a customer with its current plan.
type Customer struct {
	ID   string
	Name string
	Plan Plan
}

// customerColumns are selected by every query that returns a Customer, from
// a customer row c joined to its plan p.
const customerColumns = `c.id::text, c.name, p.id, p.per_minute, p.per_month`

func scanCustomer(row pgx.Row) (Customer, error) {
	var c Customer
	err := row.Scan(&c.ID, &c.Name, &c.Plan.ID, &c.Plan.PerMinute, &c.Plan.PerMonth)
	return c, err
}

// CreateCustomer adds a customer on planID.
func (s *Store) CreateCustomer(ctx context.Context, name, planID string) (Customer, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	c, err := scanCustomer(s.pool.QueryRow(ctx, `
		WITH c AS (
			INSERT INTO customers (name, plan_id) VALUES ($1, $2)
			RETURNING id, name, plan_id
		)
		SELECT `+customerColumns+` FROM c JOIN plans p ON p.id = c.plan_id`,
		name, planID))
	if err != nil {
		return Customer{}, fmt.Errorf("create customer: %w", planError(err))
	}
	return c, nil
}

// Customer returns one customer with its plan.
func (s *Store) Customer(ctx context.Context, id string) (Customer, error) {
	uid, ok := parseID(id)
	if !ok {
		return Customer{}, fmt.Errorf("get customer: %w", ErrNotFound)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	c, err := scanCustomer(s.pool.QueryRow(ctx, `
		SELECT `+customerColumns+`
		FROM customers c JOIN plans p ON p.id = c.plan_id
		WHERE c.id = $1`, uid))
	if err != nil {
		return Customer{}, fmt.Errorf("get customer: %w", notFound(err))
	}
	return c, nil
}

// SetPlan moves a customer to planID at once. Usage so far is kept: it is
// stored per period, not per plan.
func (s *Store) SetPlan(ctx context.Context, customerID, planID string) (Customer, error) {
	uid, ok := parseID(customerID)
	if !ok {
		return Customer{}, fmt.Errorf("set plan: %w", ErrNotFound)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	c, err := scanCustomer(s.pool.QueryRow(ctx, `
		WITH c AS (
			UPDATE customers SET plan_id = $2 WHERE id = $1
			RETURNING id, name, plan_id
		)
		SELECT `+customerColumns+` FROM c JOIN plans p ON p.id = c.plan_id`,
		uid, planID))
	if err != nil {
		return Customer{}, fmt.Errorf("set plan: %w", notFound(planError(err)))
	}
	return c, nil
}

// parseID checks that id is a UUID, so a malformed ID is "not found" rather
// than a database error.
func parseID(id string) (pgtype.UUID, bool) {
	var u pgtype.UUID
	if err := u.Scan(id); err != nil {
		return pgtype.UUID{}, false
	}
	return u, true
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// planError turns a foreign key violation on the plan into ErrUnknownPlan.
func planError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "customers_plan_id_fkey" {
		return ErrUnknownPlan
	}
	return err
}
