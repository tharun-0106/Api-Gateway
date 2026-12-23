package metrics

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"api-gateway/internal/balancer"
)

func TestExport(t *testing.T) {
	m := New(func() []balancer.Status {
		return []balancer.Status{{Name: "b1:80", Healthy: true, Active: 3}, {Name: "b2:80"}}
	}, func() int64 { return 12 })
	m.Request(200, 3*time.Millisecond)
	m.Request(200, 40*time.Millisecond)
	m.Request(429, time.Millisecond)
	m.RedisCall("reserve", nil)
	m.RedisCall("reserve", errors.New("down"))
	m.Decision("allowed")
	m.UsageWrite(nil)
	m.Lease("reclaimed", 3)
	m.WatchGateways(func() int64 { return 2 })

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	lines := map[string]bool{}
	for l := range strings.SplitSeq(rec.Body.String(), "\n") {
		lines[l] = true
	}
	for _, want := range []string{
		`gateway_requests_total{status="200"} 2`,
		`gateway_requests_total{status="429"} 1`,
		`gateway_request_duration_seconds_bucket{le="0.005"} 2`,
		`gateway_request_duration_seconds_count 3`,
		`gateway_redis_calls_total{result="ok",script="reserve"} 1`,
		`gateway_redis_calls_total{result="error",script="reserve"} 1`,
		`gateway_quota_decisions_total{decision="allowed"} 1`,
		`gateway_usage_writes_total{result="ok"} 1`,
		`gateway_usage_unwritten_requests 12`,
		`gateway_leases_total{event="reclaimed"} 3`,
		`gateway_live_gateways 2`,
		`gateway_backend_healthy{backend="b1:80"} 1`,
		`gateway_backend_healthy{backend="b2:80"} 0`,
		`gateway_backend_active_requests{backend="b1:80"} 3`,
	} {
		if !lines[want] {
			t.Errorf("missing line: %s", want)
		}
	}
}
