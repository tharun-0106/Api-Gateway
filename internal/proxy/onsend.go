package proxy

import (
	"context"
	"net/http"
	"net/http/httptrace"
)

// Headers that tell a client about its monthly quota.
const (
	QuotaLimitHeader     = "X-Quota-Limit"
	QuotaRemainingHeader = "X-Quota-Remaining"
)

// OnSend returns a context under which the proxy calls fn once a connection to
// a backend is open, just before the request is written to it. If fn was never
// called, no backend can have seen the request. If it was, one may have.
//
// It is called at most once per request: a second backend is tried only when
// the first gave no connection.
func OnSend(ctx context.Context, fn func()) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { fn() },
	})
}

// dropGatewayHeaders removes a backend's own copies of headers that the gateway
// sets. ReverseProxy adds to what is there, so a client would get two values.
func dropGatewayHeaders(resp *http.Response) error {
	for _, h := range []string{RequestIDHeader, QuotaLimitHeader, QuotaRemainingHeader} {
		resp.Header.Del(h)
	}
	return nil
}
