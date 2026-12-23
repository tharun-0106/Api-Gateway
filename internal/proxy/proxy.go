// Package proxy forwards client requests to a backend chosen by the balancer,
// and turns failures into clear status codes.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"api-gateway/internal/balancer"
)

// StatusClientClosedRequest is logged when the client went away before the
// response. It is never seen by the client; the code follows nginx's convention.
const StatusClientClosedRequest = 499

// Options are the proxy's timeouts.
type Options struct {
	DialTimeout     time.Duration // to open a connection to a backend
	ResponseTimeout time.Duration // from sending the request to the response headers
}

// DialError means the connection to a backend could not be opened, so the
// request was never sent.
type DialError struct {
	Addr string
	Err  error
}

func (e *DialError) Error() string { return fmt.Sprintf("connect to backend %s: %v", e.Addr, e.Err) }
func (e *DialError) Unwrap() error { return e.Err }

// Proxy is an http.Handler that forwards each request to one backend.
type Proxy struct {
	pool *balancer.Pool
	rp   *httputil.ReverseProxy
}

// New returns a proxy over pool.
func New(pool *balancer.Pool, opts Options, log *slog.Logger) *Proxy {
	p := &Proxy{pool: pool}
	dialer := &net.Dialer{Timeout: opts.DialTimeout}
	transport := &http.Transport{
		// Proxy is left nil: HTTP_PROXY from the environment must not reroute
		// traffic meant for backends.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				// Marked so the error handler knows nothing was sent.
				return nil, &DialError{Addr: addr, Err: err}
			}
			return conn, nil
		},
		// With keep-alives on, http.Transport re-sends GET, HEAD and other
		// idempotent requests by itself when a reused connection fails after
		// the request was written. The backend may already have run it. A new
		// connection per request means a connection is never reused, so that
		// retry cannot happen.
		DisableKeepAlives:      true,
		ResponseHeaderTimeout:  opts.ResponseTimeout,
		TLSHandshakeTimeout:    opts.DialTimeout,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: 1 << 20,
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite:        rewrite,
		Transport:      &dialRetry{base: transport, pool: pool},
		ModifyResponse: dropGatewayHeaders,
		ErrorHandler:   handleError,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	return p
}

type attemptKey struct{}

// attempt carries the chosen backend from ServeHTTP into Rewrite and the
// transport. dialRetry may switch it to a second backend once.
type attempt struct {
	backend *balancer.Backend
	inURL   *url.URL // the client's URL, to rebuild the target on a retry
	retried bool
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, err := p.pool.Pick(nil)
	if err != nil {
		WriteError(w, r, http.StatusServiceUnavailable, "no healthy backend")
		return
	}
	a := &attempt{backend: b}
	// Deferred so this runs even if the response copy aborts the handler.
	defer func() {
		p.pool.Done(a.backend)
		noteBackend(r.Context(), a.backend.Name(), a.retried)
	}()
	p.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), attemptKey{}, a)))
}

func rewrite(pr *httputil.ProxyRequest) {
	a, ok := pr.In.Context().Value(attemptKey{}).(*attempt)
	if !ok {
		// Cannot happen through ServeHTTP. Leaving the URL empty makes the
		// transport fail, which becomes a 502 rather than a crash.
		return
	}
	a.inURL = pr.In.URL
	pr.SetURL(a.backend.URL)
	pr.SetXForwarded()
}

func handleError(w http.ResponseWriter, r *http.Request, err error) {
	status, msg := classify(r, err)
	WriteError(w, r, status, msg)
}

// classify maps a failed round trip to a status. The order matters: a dial
// timeout is a DialError first (never sent, 502) and a timeout second.
func classify(r *http.Request, err error) (int, string) {
	var dialErr *DialError
	var maxErr *http.MaxBytesError
	var netErr net.Error
	switch {
	case errors.Is(r.Context().Err(), context.Canceled):
		return StatusClientClosedRequest, "client closed request"
	case errors.As(err, &maxErr):
		return http.StatusRequestEntityTooLarge, "request body too large"
	case errors.As(err, &dialErr):
		return http.StatusBadGateway, "backend unreachable"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return http.StatusGatewayTimeout, "backend timed out"
	default:
		return http.StatusBadGateway, "backend connection failed"
	}
}

// WriteError sends a JSON error body with status. It includes the request ID,
// so a client can quote it when reporting a problem.
func WriteError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	body := map[string]string{"error": msg}
	if id := RequestIDFrom(r.Context()); id != "" {
		body["request_id"] = id
	}
	_ = json.NewEncoder(w).Encode(body)
}
