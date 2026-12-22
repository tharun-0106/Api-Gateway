package store_test

import (
	"errors"
	"testing"

	"api-gateway/internal/apikey"
	"api-gateway/internal/store"
	"api-gateway/internal/store/storetest"
)

func TestKeyLifecycle(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	c, err := s.CreateCustomer(t.Context(), "Acme", "pro")
	if err != nil {
		t.Fatal(err)
	}
	key, hash := apikey.Generate()
	id, err := s.CreateKey(t.Context(), c.ID, hash)
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.LookupKey(t.Context(), apikey.Of(key))
	if err != nil {
		t.Fatal(err)
	}
	if got != c {
		t.Fatalf("lookup = %+v, want %+v", got, c)
	}

	if err := s.RevokeKey(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupKey(t.Context(), hash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("lookup after revoke: err = %v, want ErrNotFound", err)
	}
	if err := s.RevokeKey(t.Context(), id); err != nil {
		t.Fatalf("second revoke: %v, want nil", err)
	}
}

func TestLookupSeesPlanChange(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	c, err := s.CreateCustomer(t.Context(), "Acme", "free")
	if err != nil {
		t.Fatal(err)
	}
	_, hash := apikey.Generate()
	if _, err := s.CreateKey(t.Context(), c.ID, hash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPlan(t.Context(), c.ID, "pro"); err != nil {
		t.Fatal(err)
	}
	got, err := s.LookupKey(t.Context(), hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.Plan.ID != "pro" || got.Plan.PerMinute != 100 {
		t.Fatalf("plan = %+v, want pro", got.Plan)
	}
}

func TestRevokingOneKeyLeavesOthers(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	c, err := s.CreateCustomer(t.Context(), "Acme", "pro")
	if err != nil {
		t.Fatal(err)
	}
	_, h1 := apikey.Generate()
	_, h2 := apikey.Generate()
	id1, err := s.CreateKey(t.Context(), c.ID, h1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateKey(t.Context(), c.ID, h2); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeKey(t.Context(), id1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupKey(t.Context(), h2); err != nil {
		t.Fatalf("other key stopped working: %v", err)
	}
}

func TestKeyErrors(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	const missing = "6f1c1d2e-0000-4000-8000-000000000000"
	_, hash := apikey.Generate()

	if _, err := s.LookupKey(t.Context(), hash); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown key: err = %v, want ErrNotFound", err)
	}
	if _, err := s.CreateKey(t.Context(), missing, hash); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("key for unknown customer: err = %v, want ErrNotFound", err)
	}
	if _, err := s.CreateKey(t.Context(), "nope", hash); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("key for malformed customer ID: err = %v, want ErrNotFound", err)
	}
	if err := s.RevokeKey(t.Context(), missing); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("revoke unknown key: err = %v, want ErrNotFound", err)
	}
	if err := s.RevokeKey(t.Context(), "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("revoke malformed key ID: err = %v, want ErrNotFound", err)
	}
}
