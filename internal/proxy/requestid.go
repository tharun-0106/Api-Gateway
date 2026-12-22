package proxy

import (
	"context"
	"crypto/rand"
	"net/http"
)

// RequestIDHeader carries the request ID to the backend and back to the client.
const RequestIDHeader = "X-Request-ID"

// maxRequestIDLen bounds what a client can make us store and log per request.
const maxRequestIDLen = 128

type requestIDKey struct{}

// RequestID gives every request an ID. A client's own ID is kept if it is safe
// to log and forward; otherwise a new random one replaces it. The ID is sent to
// the backend, returned to the client and stored in the request context.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(RequestIDHeader)
		if !validRequestID(id) {
			// 128 random bits in base32: no coordination between gateways needed.
			id = rand.Text()
		}
		r.Header.Set(RequestIDHeader, id)
		w.Header().Set(RequestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// RequestIDFrom returns the request's ID, or "" outside the RequestID handler.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// validRequestID accepts 1 to 128 of A-Z a-z 0-9 . _ -, which keeps IDs free of
// spaces, quotes and control characters that could forge or break log lines.
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for i := range len(id) {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}
