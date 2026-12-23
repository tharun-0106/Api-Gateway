package auth

import (
	"context"
	"errors"
	"net/http"

	"api-gateway/internal/apikey"
	"api-gateway/internal/proxy"
	"api-gateway/internal/store"
)

// Header carries the customer's API key.
const Header = "X-API-Key"

type customerKey struct{}

// WithCustomer returns a context for a request that authenticated as c.
func WithCustomer(ctx context.Context, c store.Customer) context.Context {
	return context.WithValue(ctx, customerKey{}, c)
}

// CustomerFrom returns the customer that the request authenticated as.
func CustomerFrom(ctx context.Context) (store.Customer, bool) {
	c, ok := ctx.Value(customerKey{}).(store.Customer)
	return c, ok
}

// Middleware lets a request through only with a valid key, and removes the
// key before the request goes further, so no backend or later log sees it.
//
//   - missing, malformed, unknown or revoked key: 401
//   - the key cannot be checked (Postgres down, key not cached): 503
func Middleware(cache *Cache) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			values := r.Header.Values(Header)
			r.Header.Del(Header)
			// A malformed key cannot exist, so it is refused without a lookup.
			// Exactly one value is accepted: with two, which one counts would
			// be ambiguous.
			if len(values) != 1 || !apikey.WellFormed(values[0]) {
				proxy.WriteError(w, r, http.StatusUnauthorized, "missing or invalid API key")
				return
			}
			cust, found, err := cache.Get(r.Context(), apikey.Of(values[0]))
			switch {
			case errors.Is(err, context.Canceled):
				proxy.WriteError(w, r, proxy.StatusClientClosedRequest, "client closed request")
				return
			case err != nil:
				proxy.WriteError(w, r, http.StatusServiceUnavailable, "cannot check API key right now")
				return
			case !found:
				proxy.WriteError(w, r, http.StatusUnauthorized, "missing or invalid API key")
				return
			}
			proxy.NoteCustomer(r.Context(), cust.ID)
			next.ServeHTTP(w, r.WithContext(WithCustomer(r.Context(), cust)))
		})
	}
}
