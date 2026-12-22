package admin

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"api-gateway/internal/clock"
	"api-gateway/internal/store"
	"api-gateway/internal/store/storetest"
)

var testNow = time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)

// testAPI returns the admin handler over a fresh database, and that database's store.
func testAPI(t *testing.T) (http.Handler, *store.Store) {
	t.Helper()
	st := storetest.New(t)
	return New(st, testToken, clock.NewFake(testNow), slog.New(slog.DiscardHandler)), st
}

// call sends an authorised admin request. body is sent as is if it is a
// string, otherwise as JSON. The response body is decoded into out if given.
func call(t *testing.T, h http.Handler, method, path string, body any, out any) int {
	t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = bytes.NewBufferString(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, r)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	routed := rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed
	if ct := rec.Header().Get("Content-Type"); routed && rec.Body.Len() > 0 && ct != "application/json" {
		t.Errorf("%s %s: Content-Type %q, want application/json", method, path, ct)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s: response %q is not JSON: %v", method, path, rec.Body.String(), err)
		}
	}
	return rec.Code
}

func createCustomer(t *testing.T, h http.Handler, name, plan string) customerJSON {
	t.Helper()
	var c customerJSON
	if code := call(t, h, http.MethodPost, "/admin/customers", map[string]string{"name": name, "plan": plan}, &c); code != http.StatusCreated {
		t.Fatalf("create customer: status %d", code)
	}
	return c
}

func TestCreateCustomer(t *testing.T) {
	t.Parallel()
	h, st := testAPI(t)
	c := createCustomer(t, h, "  Acme  ", "pro")
	want := customerJSON{ID: c.ID, Name: "Acme", Plan: "pro", PerMinute: 100, PerMonth: 100000}
	if c != want || c.ID == "" {
		t.Fatalf("created %+v, want %+v", c, want)
	}
	stored, err := st.Customer(t.Context(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Name != "Acme" || stored.Plan.ID != "pro" {
		t.Fatalf("stored %+v", stored)
	}
}

func TestCreateCustomerErrors(t *testing.T) {
	t.Parallel()
	h, _ := testAPI(t)
	long := string(bytes.Repeat([]byte("x"), 201))
	for name, tc := range map[string]struct {
		body any
		want int
	}{
		"not JSON":      {"{", http.StatusBadRequest},
		"two objects":   {`{"name":"a","plan":"pro"}{}`, http.StatusBadRequest},
		"unknown field": {`{"name":"a","plna":"pro"}`, http.StatusBadRequest},
		"no name":       {map[string]string{"plan": "pro"}, http.StatusBadRequest},
		"blank name":    {map[string]string{"name": "  ", "plan": "pro"}, http.StatusBadRequest},
		"long name":     {map[string]string{"name": long, "plan": "pro"}, http.StatusBadRequest},
		"no plan":       {map[string]string{"name": "a"}, http.StatusBadRequest},
		"unknown plan":  {map[string]string{"name": "a", "plan": "platinum"}, http.StatusUnprocessableEntity},
	} {
		var body map[string]string
		if code := call(t, h, http.MethodPost, "/admin/customers", tc.body, &body); code != tc.want {
			t.Errorf("%s: status %d, want %d", name, code, tc.want)
		}
		if body["error"] == "" {
			t.Errorf("%s: no error message", name)
		}
	}
}

func TestDatabaseDownIs503(t *testing.T) {
	t.Parallel()
	st, err := store.Open("postgres://u:p@127.0.0.1:1/db", time.Second) // nothing listens there
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h := New(st, testToken, clock.NewFake(testNow), slog.New(slog.DiscardHandler))
	var body map[string]string
	code := call(t, h, http.MethodPost, "/admin/customers", map[string]string{"name": "a", "plan": "pro"}, &body)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", code)
	}
	if body["error"] != "database unavailable" {
		t.Fatalf("error %q leaks detail or is missing", body["error"])
	}
}

func TestSetPlan(t *testing.T) {
	t.Parallel()
	h, st := testAPI(t)
	c := createCustomer(t, h, "Acme", "free")

	var got customerJSON
	if code := call(t, h, http.MethodPut, "/admin/customers/"+c.ID+"/plan", map[string]string{"plan": "enterprise"}, &got); code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	want := customerJSON{ID: c.ID, Name: "Acme", Plan: "enterprise", PerMinute: 1000, PerMonth: 5000000}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	stored, err := st.Customer(t.Context(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Plan.ID != "enterprise" {
		t.Fatalf("stored plan %s, want enterprise", stored.Plan.ID)
	}

	for name, tc := range map[string]struct {
		id   string
		body any
		want int
	}{
		"unknown plan":     {c.ID, map[string]string{"plan": "platinum"}, http.StatusUnprocessableEntity},
		"no plan":          {c.ID, map[string]string{}, http.StatusBadRequest},
		"not JSON":         {c.ID, "plan=pro", http.StatusBadRequest},
		"unknown customer": {"6f1c1d2e-0000-4000-8000-000000000000", map[string]string{"plan": "pro"}, http.StatusNotFound},
		"malformed ID":     {"nope", map[string]string{"plan": "pro"}, http.StatusNotFound},
	} {
		if code := call(t, h, http.MethodPut, "/admin/customers/"+tc.id+"/plan", tc.body, nil); code != tc.want {
			t.Errorf("%s: status %d, want %d", name, code, tc.want)
		}
	}
}
