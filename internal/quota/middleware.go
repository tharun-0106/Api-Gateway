package quota

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"api-gateway/internal/auth"
	"api-gateway/internal/proxy"
)

// Middleware lets a request through only if the customer's plan has room for
// it. It needs auth.Middleware before it and the proxy after it.
//
// count is called for each request that may have reached a backend, just before
// it is sent, so a gateway that crashes while a slow backend works has already
// counted it. A request that was never sent gets its quota back instead.
func Middleware(l *Limiter, count func(customerID, period string)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, ok := auth.CustomerFrom(r.Context())
			if !ok {
				proxy.WriteError(w, r, http.StatusUnauthorized, "missing or invalid API key")
				return
			}
			res, err := l.Reserve(r.Context(), c)
			switch {
			case errors.Is(err, context.Canceled):
				proxy.WriteError(w, r, proxy.StatusClientClosedRequest, "client closed request")
				return
			case err != nil:
				proxy.WriteError(w, r, http.StatusServiceUnavailable, "cannot check quota right now")
				return
			}

			w.Header().Set(proxy.QuotaLimitHeader, strconv.FormatInt(res.Limit, 10))
			if res.Remaining != Unknown {
				w.Header().Set(proxy.QuotaRemainingHeader, strconv.FormatInt(res.Remaining, 10))
			}
			if res.Decision != Allowed {
				msg := "monthly quota exceeded"
				if res.Decision == RateLimited {
					msg = "rate limit exceeded"
				}
				w.Header().Set("Retry-After", strconv.FormatInt(wholeSeconds(res.RetryAfter), 10))
				proxy.WriteError(w, r, http.StatusTooManyRequests, msg)
				return
			}

			var sent atomic.Bool
			// Deferred so it also runs when the proxy aborts a broken response.
			defer func() {
				if !sent.Load() {
					l.Release(r.Context(), res)
				}
			}()
			next.ServeHTTP(w, r.WithContext(proxy.OnSend(r.Context(), func() {
				if !sent.Swap(true) {
					count(c.ID, res.Period())
					l.Sent(res)
				}
			})))
		})
	}
}

// wholeSeconds rounds up, so a client that waits exactly this long is not early.
func wholeSeconds(d time.Duration) int64 {
	return max(1, int64((d+time.Second-1)/time.Second))
}
