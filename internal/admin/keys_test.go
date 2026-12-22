package admin

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"api-gateway/internal/apikey"
	"api-gateway/internal/clock"
	"api-gateway/internal/store/storetest"
)

type keyJSON struct {
	ID         string `json:"id"`
	CustomerID string `json:"customer_id"`
	Key        string `json:"key"`
}

func createKey(t *testing.T, h http.Handler, customerID string) keyJSON {
	t.Helper()
	var k keyJSON
	if code := call(t, h, http.MethodPost, "/admin/customers/"+customerID+"/keys", nil, &k); code != http.StatusCreated {
		t.Fatalf("create key: status %d", code)
	}
	return k
}

func TestCreateKey(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	st := storetest.New(t)
	h := New(st, testToken, clock.NewFake(testNow), slog.New(slog.NewJSONHandler(&logs, nil)))
	c := createCustomer(t, h, "Acme", "pro")

	k := createKey(t, h, c.ID)
	if k.ID == "" || k.CustomerID != c.ID || !apikey.WellFormed(k.Key) {
		t.Fatalf("created %+v", k)
	}
	owner, err := st.LookupKey(t.Context(), apikey.Of(k.Key))
	if err != nil {
		t.Fatalf("new key does not work: %v", err)
	}
	if owner.ID != c.ID {
		t.Fatalf("key belongs to %s, want %s", owner.ID, c.ID)
	}
	if other := createKey(t, h, c.ID); other.Key == k.Key || other.ID == k.ID {
		t.Fatal("two keys are the same")
	}
	if strings.Contains(logs.String(), k.Key) {
		t.Fatal("the key was logged")
	}
	if !strings.Contains(logs.String(), k.ID) {
		t.Fatal("key creation was not logged by ID")
	}
}

func TestCreateKeyUnknownCustomer(t *testing.T) {
	t.Parallel()
	h, _ := testAPI(t)
	for _, id := range []string{"6f1c1d2e-0000-4000-8000-000000000000", "not-a-uuid"} {
		var body map[string]string
		if code := call(t, h, http.MethodPost, "/admin/customers/"+id+"/keys", nil, &body); code != http.StatusNotFound {
			t.Errorf("customer %q: status %d, want 404", id, code)
		}
		if body["key"] != "" {
			t.Errorf("customer %q: a key was returned", id)
		}
	}
}
