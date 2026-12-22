// Package admin is the HTTP API for managing customers, keys and plans. It is
// served on the gateway's admin port and needs the admin token.
package admin

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"api-gateway/internal/clock"
	"api-gateway/internal/store"
)

// maxBody limits request bodies; admin requests are small JSON objects.
const maxBody = 1 << 20

type api struct {
	store *store.Store
	clk   clock.Clock
	log   *slog.Logger
}

// New returns the handler for every /admin/ route. Requests without
// "Authorization: Bearer <token>" get 401.
func New(st *store.Store, token string, clk clock.Clock, log *slog.Logger) http.Handler {
	a := &api{store: st, clk: clk, log: log}
	return requireToken(token, a.routes())
}

func (a *api) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/customers", a.createCustomer)
	mux.HandleFunc("POST /admin/customers/{id}/keys", a.createKey)
	mux.HandleFunc("POST /admin/keys/{id}/revoke", a.revokeKey)
	mux.HandleFunc("PUT /admin/customers/{id}/plan", a.setPlan)
	mux.HandleFunc("GET /admin/customers/{id}/usage", a.usage)
	// Unknown paths and wrong methods get ServeMux's plain 404 and 405.
	return mux
}

// requireToken compares SHA-256 hashes of the tokens in constant time. Hashing
// first makes both sides the same length, so the time taken reveals neither
// the token's content nor its length.
func requireToken(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		sum := sha256.Sum256([]byte(got))
		if !ok || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="admin"`)
			writeError(w, http.StatusUnauthorized, "missing or wrong admin token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store") // responses can hold a new key
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// decode reads a JSON object into v. Unknown fields are refused, so a typo
// such as "plna" fails loudly instead of being ignored.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	if d.More() {
		writeError(w, http.StatusBadRequest, "body must hold one JSON object")
		return false
	}
	return true
}

// storeError answers a failed store call. Anything but a known error means
// Postgres could not answer, so the request may succeed later.
func (a *api) storeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrUnknownPlan):
		writeError(w, http.StatusUnprocessableEntity, "unknown plan")
	default:
		a.log.Error("admin request failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
	}
}
