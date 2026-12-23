package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBackendCannotOverrideGatewayHeaders(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(RequestIDHeader, "from-backend")
		w.Header().Set(QuotaRemainingHeader, "999")
		w.Header().Set("Retry-After", "7") // the backend's own business
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(QuotaRemainingHeader, "5")
		New(newPool(t, backend.URL), testOpts, discard()).ServeHTTP(w, r)
	}))
	gw := httptest.NewServer(h)
	defer gw.Close()

	res, _ := do(t, http.MethodGet, gw.URL, "mine", nil)
	for name, want := range map[string]string{RequestIDHeader: "mine", QuotaRemainingHeader: "5", "Retry-After": "7"} {
		if got := res.Header.Values(name); len(got) != 1 || got[0] != want {
			t.Errorf("%s = %q, want only %q", name, got, want)
		}
	}
}
