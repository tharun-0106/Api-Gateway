package gateway

import (
	"encoding/json"
	"io"
	"net/http"

	"api-gateway/internal/admin"
)

// adminHandler serves the endpoints on the admin port:
//   - GET /healthz: 200 while the process runs
//   - GET /readyz: 200 when the gateway can serve traffic, 503 otherwise
//   - GET /metrics: Prometheus metrics
//   - /admin/...: the admin API, which needs the admin token
//
// The first three need no token, so Docker, load balancers and Prometheus can
// call them.
func (g *Gateway) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", g.serveReady)
	mux.Handle("GET /metrics", g.metrics.Handler())
	mux.Handle("/admin/", admin.New(g.store, g.cfg.AdminToken, g.clk, g.log))
	return mux
}

type readiness struct {
	Ready           bool `json:"ready"`
	HealthyBackends int  `json:"healthy_backends"`
	Draining        bool `json:"draining"`
}

// serveReady reports ready when at least one backend is healthy and the
// gateway is not shutting down.
func (g *Gateway) serveReady(w http.ResponseWriter, _ *http.Request) {
	r := readiness{HealthyBackends: g.pool.HealthyCount(), Draining: g.draining.Load()}
	r.Ready = r.HealthyBackends > 0 && !r.Draining
	w.Header().Set("Content-Type", "application/json")
	if !r.Ready {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(r)
}
