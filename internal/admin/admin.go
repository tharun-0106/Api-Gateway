// Package admin is the HTTP API for managing customers, keys and plans. It is
// served on the gateway's admin port and needs the admin token.
package admin

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"api-gateway/internal/clock"
	"api-gateway/internal/store"
)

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
	mux.HandleFunc("/admin/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "no such admin endpoint")
	})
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
