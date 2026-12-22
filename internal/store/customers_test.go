package store_test

import (
	"errors"
	"testing"

	"api-gateway/internal/store"
	"api-gateway/internal/store/storetest"
)

func TestSeededPlans(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	want := map[string]store.Plan{
		"free":       {ID: "free", PerMinute: 10, PerMonth: 1000},
		"pro":        {ID: "pro", PerMinute: 100, PerMonth: 100000},
		"enterprise": {ID: "enterprise", PerMinute: 1000, PerMonth: 5000000},
	}
	for id, plan := range want {
		c, err := s.CreateCustomer(t.Context(), "on "+id, id)
		if err != nil {
			t.Fatal(err)
		}
		if c.Plan != plan {
			t.Errorf("plan %s = %+v, want %+v", id, c.Plan, plan)
		}
	}
}

func TestCreateAndGetCustomer(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	created, err := s.CreateCustomer(t.Context(), "Acme", "pro")
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == "" || created.Name != "Acme" || created.Plan.ID != "pro" {
		t.Fatalf("created %+v", created)
	}
	got, err := s.Customer(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got != created {
		t.Fatalf("got %+v, want %+v", got, created)
	}
}

func TestCreateCustomerUnknownPlan(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	_, err := s.CreateCustomer(t.Context(), "Acme", "platinum")
	if !errors.Is(err, store.ErrUnknownPlan) {
		t.Fatalf("err = %v, want ErrUnknownPlan", err)
	}
}

func TestCustomerNotFound(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for _, id := range []string{"6f1c1d2e-0000-4000-8000-000000000000", "not-a-uuid", ""} {
		if _, err := s.Customer(t.Context(), id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("Customer(%q) err = %v, want ErrNotFound", id, err)
		}
	}
}

func TestSetPlan(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	c, err := s.CreateCustomer(t.Context(), "Acme", "free")
	if err != nil {
		t.Fatal(err)
	}
	updated, err := s.SetPlan(t.Context(), c.ID, "enterprise")
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != c.ID || updated.Plan.ID != "enterprise" || updated.Plan.PerMonth != 5000000 {
		t.Fatalf("updated %+v", updated)
	}
	got, err := s.Customer(t.Context(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Plan.ID != "enterprise" {
		t.Fatalf("plan after change = %s, want enterprise", got.Plan.ID)
	}

	if _, err := s.SetPlan(t.Context(), c.ID, "platinum"); !errors.Is(err, store.ErrUnknownPlan) {
		t.Errorf("unknown plan: err = %v, want ErrUnknownPlan", err)
	}
	if _, err := s.SetPlan(t.Context(), "6f1c1d2e-0000-4000-8000-000000000000", "pro"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown customer: err = %v, want ErrNotFound", err)
	}
	if _, err := s.SetPlan(t.Context(), "nope", "pro"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("malformed ID: err = %v, want ErrNotFound", err)
	}
}
