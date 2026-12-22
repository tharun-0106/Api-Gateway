package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"

	"api-gateway/internal/balancer"
)

// dialRetry sends a request to a second backend when the connection to the
// first could not be opened. Nothing was sent in that case, so trying again
// cannot run the request twice. Every other failure is returned as it is.
type dialRetry struct {
	base http.RoundTripper
	pool *balancer.Pool
}

func (t *dialRetry) RoundTrip(req *http.Request) (*http.Response, error) {
	a, ok := req.Context().Value(attemptKey{}).(*attempt)
	if !ok {
		return t.base.RoundTrip(req)
	}

	// The transport closes the body when a round trip fails. Keep it open
	// through the first try, and watch whether any of it was read: if it was,
	// it cannot be sent again.
	var guard *guardedBody
	if req.Body != nil && req.Body != http.NoBody {
		guard = &guardedBody{rc: req.Body}
		req.Body = guard
	}

	resp, err := t.base.RoundTrip(req)
	var dialErr *DialError
	if err == nil || !errors.As(err, &dialErr) || req.Context().Err() != nil || (guard != nil && guard.read > 0) {
		return resp, err
	}

	next, pickErr := t.pool.Pick(a.backend)
	if pickErr != nil {
		return nil, err // no other backend: report the original failure
	}
	t.pool.Done(a.backend)
	a.backend = next
	a.retried = true

	retry := req.Clone(req.Context())
	retry.URL = cloneURL(a.inURL)
	pr := &httputil.ProxyRequest{In: req, Out: retry}
	pr.SetURL(next.URL)
	if guard != nil {
		retry.Body = guard.rc // the real body: no third try, so it may be closed
	}
	return t.base.RoundTrip(retry)
}

// guardedBody counts bytes read and ignores Close, so a failed first try
// leaves the body usable for the second.
type guardedBody struct {
	rc   io.ReadCloser
	read int64
}

func (g *guardedBody) Read(p []byte) (int, error) {
	n, err := g.rc.Read(p)
	g.read += int64(n)
	return n, err
}

// Close does nothing. If no retry happens, the server closes the request body
// when the handler returns.
func (g *guardedBody) Close() error { return nil }

func cloneURL(u *url.URL) *url.URL {
	c := *u
	if u.User != nil {
		user := *u.User
		c.User = &user
	}
	return &c
}
