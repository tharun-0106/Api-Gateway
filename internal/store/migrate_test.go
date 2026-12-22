package store_test

import (
	"testing"

	"github.com/pressly/goose/v3"

	"api-gateway/internal/store/storetest"
)

// Every migration must undo cleanly, or a bad deploy could not be rolled back.
func TestMigrationsGoDownAndUpAgain(t *testing.T) {
	t.Parallel()
	s := storetest.New(t) // already migrated up
	m, err := s.Migrator(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	n := len(m.ListSources())
	if n == 0 {
		t.Fatal("no migrations found")
	}

	down, err := m.DownTo(t.Context(), 0)
	if err != nil {
		t.Fatalf("down: %v", err)
	}
	if len(down) != n {
		t.Fatalf("rolled back %d migrations, want %d", len(down), n)
	}
	up, err := m.Up(t.Context())
	if err != nil {
		t.Fatalf("up again: %v", err)
	}
	if len(up) != n {
		t.Fatalf("applied %d migrations, want %d", len(up), n)
	}

	status, err := m.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range status {
		if s.State != goose.StateApplied {
			t.Errorf("migration %s is %s, want applied", s.Source.Path, s.State)
		}
	}
}

// A second run must find nothing to do, so migrations can run on every start.
func TestMigrateTwiceIsANoOp(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	m, err := s.Migrator(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	again, err := m.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("second run applied %d migrations, want 0", len(again))
	}
}

// Two migrators racing on one schema must apply each migration exactly once.
func TestConcurrentMigratorsApplyEachMigrationOnce(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	reset, err := s.Migrator(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reset.Close() }()
	if _, err := reset.DownTo(t.Context(), 0); err != nil {
		t.Fatal(err)
	}

	applied := make(chan int, 2)
	for range 2 {
		go func() {
			m, err := s.Migrator(t.Context())
			if err != nil {
				t.Error(err)
				applied <- 0
				return
			}
			defer func() { _ = m.Close() }()
			res, err := m.Up(t.Context())
			if err != nil {
				t.Error(err)
			}
			applied <- len(res)
		}()
	}
	total := <-applied + <-applied
	if want := len(reset.ListSources()); total != want {
		t.Fatalf("applied %d migrations in total, want %d", total, want)
	}
}
