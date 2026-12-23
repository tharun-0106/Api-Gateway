// Package metrics exports what a gateway does in Prometheus format. Customers
// are never a label: one time series per customer would grow without bound.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"api-gateway/internal/balancer"
)

// Metrics belongs to one gateway. It has its own registry, not the global one,
// so several gateways can run in one process.
type Metrics struct {
	registry    *prometheus.Registry
	requests    *prometheus.CounterVec
	duration    prometheus.Histogram
	redisCalls  *prometheus.CounterVec
	decisions   *prometheus.CounterVec
	usageWrites *prometheus.CounterVec
	leases      *prometheus.CounterVec
}

// New returns metrics that read the backends' state and the number of unwritten
// requests at each scrape.
func New(backends func() []balancer.Status, unwritten func() int64) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_requests_total", Help: "Client requests by response status. 499 means the client left first.",
		}, []string{"status"}),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "gateway_request_duration_seconds", Help: "Time from receiving a request to finishing its response.",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
		}),
		redisCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_redis_calls_total", Help: "Redis calls by script and result (ok or error).",
		}, []string{"script", "result"}),
		decisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_quota_decisions_total",
			Help: "Quota checks by outcome. unchecked: allowed without Redis. unavailable: refused because quota could not be checked.",
		}, []string{"decision"}),
		usageWrites: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_usage_writes_total", Help: "Writes of usage totals to Postgres by result (ok or error).",
		}, []string{"result"}),
		leases: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_leases_total",
			Help: "Leases by event. granted: to this gateway. reclaimed: expired ones it closed, of any gateway. rejected: its own that Redis no longer accepted.",
		}, []string{"event"}),
	}
	m.registry.MustRegister(
		m.requests, m.duration, m.redisCalls, m.decisions, m.usageWrites, m.leases,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "gateway_usage_unwritten_requests", Help: "Counted requests not yet in Postgres. A crash now would lose them.",
		}, func() float64 { return float64(unwritten()) }),
		backendCollector{backends},
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Handler serves the metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Request records one finished client request.
func (m *Metrics) Request(status int, d time.Duration) {
	m.requests.WithLabelValues(strconv.Itoa(status)).Inc()
	m.duration.Observe(d.Seconds())
}

// RedisCall records one Redis call.
func (m *Metrics) RedisCall(script string, err error) {
	m.redisCalls.WithLabelValues(script, result(err)).Inc()
}

// Decision records the outcome of one quota check.
func (m *Metrics) Decision(decision string) { m.decisions.WithLabelValues(decision).Inc() }

// UsageWrite records one write of usage totals.
func (m *Metrics) UsageWrite(err error) { m.usageWrites.WithLabelValues(result(err)).Inc() }

// Lease records something that happened to n leases.
func (m *Metrics) Lease(event string, n int64) { m.leases.WithLabelValues(event).Add(float64(n)) }

// WatchGateways exports how many live gateways this one counts.
func (m *Metrics) WatchGateways(count func() int64) {
	m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "gateway_live_gateways", Help: "Gateways that share the per-minute limits, this one included.",
	}, func() float64 { return float64(count()) }))
}

func result(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

var (
	backendHealthy = prometheus.NewDesc("gateway_backend_healthy", "1 if the backend can take traffic, else 0.", []string{"backend"}, nil)
	backendActive  = prometheus.NewDesc("gateway_backend_active_requests", "Requests in progress on the backend from this gateway.", []string{"backend"}, nil)
)

type backendCollector struct{ status func() []balancer.Status }

func (c backendCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- backendHealthy
	ch <- backendActive
}

func (c backendCollector) Collect(ch chan<- prometheus.Metric) {
	for _, s := range c.status() {
		healthy := 0.0
		if s.Healthy {
			healthy = 1
		}
		ch <- prometheus.MustNewConstMetric(backendHealthy, prometheus.GaugeValue, healthy, s.Name)
		ch <- prometheus.MustNewConstMetric(backendActive, prometheus.GaugeValue, float64(s.Active), s.Name)
	}
}
