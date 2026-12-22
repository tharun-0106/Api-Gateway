package proxy

import "net/http"

// BodyLimit rejects request bodies larger than limit bytes with 413. A declared
// Content-Length over the limit is refused before anything is forwarded. A body
// without a length is cut off when it passes the limit; by then part of it has
// reached the backend, and the proxy's error handler answers 413.
func BodyLimit(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > limit {
				WriteError(w, r, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			next.ServeHTTP(w, r)
		})
	}
}
