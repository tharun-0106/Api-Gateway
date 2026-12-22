package store_test

import (
	"testing"
	"time"

	"api-gateway/internal/store"
	"api-gateway/internal/store/storetest"
)

func TestPeriodOf(t *testing.T) {
	t.Parallel()
	// 23:30 on 31 January in UTC-5 is already February in UTC.
	est := time.FixedZone("EST", -5*3600)
	for in, want := range map[time.Time]string{
		time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC):             "2027-01",
		time.Date(2027, 1, 31, 23, 59, 59, 999999999, time.UTC): "2027-01",
		time.Date(2027, 1, 31, 23, 30, 0, 0, est):               "2027-02",
		time.Date(2027, 12, 31, 23, 59, 59, 0, time.UTC):        "2027-12",
	} {
		if got := store.PeriodOf(in); got != want {
			t.Errorf("PeriodOf(%v) = %s, want %s", in, got, want)
		}
	}
}

// usedBy reads one source's stored total straight from the table.
func usedBy(t *testing.T, databaseURL, source, customer, period string) int64 {
	t.Helper()
	return storetest.QueryInt(t, databaseURL,
		`SELECT used FROM usage_counters WHERE source_id = $1 AND customer_id = $2 AND period = $3`,
		source, customer, period)
}

func TestRecordUsageKeepsTheLargestTotal(t *testing.T) {
	t.Parallel()
	url := storetest.URL(t)
	s := storetest.Open(t, url)
	c, err := s.CreateCustomer(t.Context(), "Acme", "pro")
	if err != nil {
		t.Fatal(err)
	}
	// A repeat and a late, older total arrive after the newest one.
	for _, total := range []int64{5, 12, 12, 7} {
		if err := s.RecordUsage(t.Context(), "gw-a", c.ID, "2027-01", total); err != nil {
			t.Fatal(err)
		}
	}
	if got := usedBy(t, url, "gw-a", c.ID, "2027-01"); got != 12 {
		t.Fatalf("stored total = %d, want 12", got)
	}
}

func TestRecordUsageRejectsBadInput(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	c, err := s.CreateCustomer(t.Context(), "Acme", "pro")
	if err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func() error{
		"bad period":     func() error { return s.RecordUsage(t.Context(), "gw", c.ID, "2027-13", 1) },
		"negative total": func() error { return s.RecordUsage(t.Context(), "gw", c.ID, "2027-01", -1) },
		"unknown customer": func() error {
			return s.RecordUsage(t.Context(), "gw", "6f1c1d2e-0000-4000-8000-000000000000", "2027-01", 1)
		},
		"malformed ID": func() error { return s.RecordUsage(t.Context(), "gw", "nope", "2027-01", 1) },
	} {
		if err := call(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestUsageSumsSourcesWithinAPeriod(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	a, err := s.CreateCustomer(t.Context(), "A", "pro")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateCustomer(t.Context(), "B", "pro")
	if err != nil {
		t.Fatal(err)
	}
	record := func(source, customer, period string, used int64) {
		t.Helper()
		if err := s.RecordUsage(t.Context(), source, customer, period, used); err != nil {
			t.Fatal(err)
		}
	}
	record("gw-1", a.ID, "2027-01", 10)
	record("gw-2", a.ID, "2027-01", 15)
	record("gw-1", a.ID, "2027-02", 100)  // another month
	record("gw-1", b.ID, "2027-01", 1000) // another customer

	used, err := s.Usage(t.Context(), a.ID, "2027-01")
	if err != nil {
		t.Fatal(err)
	}
	if used != 25 {
		t.Fatalf("usage = %d, want 25", used)
	}

	none, err := s.Usage(t.Context(), a.ID, "2027-03")
	if err != nil {
		t.Fatal(err)
	}
	if none != 0 {
		t.Fatalf("usage in an empty month = %d, want 0", none)
	}
}
