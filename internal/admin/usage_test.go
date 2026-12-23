package admin

import (
	"net/http"
	"testing"

	"api-gateway/internal/store"
)

type usageJSON struct {
	CustomerID string `json:"customer_id"`
	Period     string `json:"period"`
	Plan       string `json:"plan"`
	Used       int64  `json:"used"`
	Limit      int64  `json:"limit"`
}

func TestUsage(t *testing.T) {
	t.Parallel()
	h, st := testAPI(t)
	c := createCustomer(t, h, "Acme", "free")
	for _, u := range []struct {
		source, period string
		used           int64
	}{
		{"gw-1", "2027-01", 40},
		{"gw-2", "2027-01", 2},
		{"gw-1", "2026-12", 900},
	} {
		if err := st.RecordUsage(t.Context(), u.source, []store.UsageTotal{{CustomerID: c.ID, Period: u.period, Used: u.used}}); err != nil {
			t.Fatal(err)
		}
	}

	// Without a period: the clock's month, January 2027.
	var got usageJSON
	if code := call(t, h, http.MethodGet, "/admin/customers/"+c.ID+"/usage", nil, &got); code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	want := usageJSON{CustomerID: c.ID, Period: "2027-01", Plan: "free", Used: 42, Limit: 1000}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	if code := call(t, h, http.MethodGet, "/admin/customers/"+c.ID+"/usage?period=2026-12", nil, &got); code != http.StatusOK || got.Used != 900 {
		t.Fatalf("December: status %d, used %d; want 200, 900", code, got.Used)
	}
	if code := call(t, h, http.MethodGet, "/admin/customers/"+c.ID+"/usage?period=2025-06", nil, &got); code != http.StatusOK || got.Used != 0 {
		t.Fatalf("empty month: status %d, used %d; want 200, 0", code, got.Used)
	}
}

func TestUsageErrors(t *testing.T) {
	t.Parallel()
	h, _ := testAPI(t)
	c := createCustomer(t, h, "Acme", "free")
	for name, tc := range map[string]struct {
		path string
		want int
	}{
		"unknown customer": {"/admin/customers/6f1c1d2e-0000-4000-8000-000000000000/usage", http.StatusNotFound},
		"malformed ID":     {"/admin/customers/nope/usage", http.StatusNotFound},
		"month 13":         {"/admin/customers/" + c.ID + "/usage?period=2027-13", http.StatusBadRequest},
		"one-digit month":  {"/admin/customers/" + c.ID + "/usage?period=2027-1", http.StatusBadRequest},
		"a date":           {"/admin/customers/" + c.ID + "/usage?period=2027-01-05", http.StatusBadRequest},
		"words":            {"/admin/customers/" + c.ID + "/usage?period=january", http.StatusBadRequest},
	} {
		if code := call(t, h, http.MethodGet, tc.path, nil, nil); code != tc.want {
			t.Errorf("%s: status %d, want %d", name, code, tc.want)
		}
	}
}
