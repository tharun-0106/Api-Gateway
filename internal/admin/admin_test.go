package admin

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"api-gateway/internal/clock"
)

const testToken = "0123456789abcdef0123456789abcdef"

func TestAdminTokenRequired(t *testing.T) {
	h := New(nil, testToken, clock.NewFake(time.Now()), slog.New(slog.DiscardHandler))
	for name, header := range map[string]string{
		"no header":      "",
		"wrong token":    "Bearer " + testToken[:31] + "X",
		"token prefix":   "Bearer " + testToken[:16],
		"token too long": "Bearer " + testToken + "0",
		"not bearer":     "Basic " + testToken,
		"bare token":     testToken,
		"lowercase":      "bearer " + testToken,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/anything", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, rec.Code)
		}
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: no WWW-Authenticate header", name)
		}
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/anything", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("right token on an unknown route: status %d, want 404", rec.Code)
	}
}

func TestAdminUnknownRouteAndMethod(t *testing.T) {
	h := New(nil, testToken, clock.NewFake(time.Now()), slog.New(slog.DiscardHandler))
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/admin/customers", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/admin/customers", http.StatusMethodNotAllowed},
		{http.MethodPost, "/admin/nothing-here", http.StatusNotFound},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
}
