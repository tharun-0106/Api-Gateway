package gateway

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"api-gateway/internal/apikey"
	"api-gateway/internal/auth"
	"api-gateway/internal/clock"
	"api-gateway/internal/demobackend"
	"api-gateway/internal/quota"
	"api-gateway/internal/quota/redistest"
	"api-gateway/internal/store"
	"api-gateway/internal/store/storetest"
)

// cluster is several gateways sharing Redis, Postgres and backends, with one
// customer.
type cluster struct {
	t        *testing.T
	gateways []*instance
	backends []*demobackend.Backend
	store    *store.Store
	rdb      *redis.Client
	customer store.Customer
	key      string
	period   string // Redis's current month
	client   *http.Client
}

// newCluster starts n gateways. The customer has used some of its month already,
// according to Postgres; Redis knows nothing about it yet.
func newCluster(t *testing.T, n int, perMinute, perMonth, used int64, overrides map[string]string) *cluster {
	t.Helper()
	dbURL := storetest.URL(t)
	c := &cluster{t: t, store: storetest.Open(t, dbURL), client: &http.Client{Transport: &http.Transport{}}}
	t.Cleanup(c.client.CloseIdleConnections)
	storetest.QueryInt(t, dbURL, `INSERT INTO plans (id, per_minute, per_month) VALUES ('test', $1, $2) RETURNING 1`, perMinute, perMonth)
	var err error
	if c.customer, err = c.store.CreateCustomer(t.Context(), "Acme", "test"); err != nil {
		t.Fatal(err)
	}
	var hash apikey.Hash
	c.key, hash = apikey.Generate()
	if _, err := c.store.CreateKey(t.Context(), c.customer.ID, hash); err != nil {
		t.Fatal(err)
	}

	c.rdb = openRedis(t, redistest.URL(t))
	now, err := c.rdb.Time(t.Context()).Result()
	if err != nil {
		t.Fatal(err)
	}
	c.period = store.PeriodOf(now)
	t.Cleanup(c.emptyRedis)
	if err := c.store.RecordUsage(t.Context(), "earlier", []store.UsageTotal{{CustomerID: c.customer.ID, Period: c.period, Used: used}}); err != nil {
		t.Fatal(err)
	}

	var urls []string
	for i := range 3 {
		b := demobackend.New(fmt.Sprintf("b%d", i+1))
		srv := httptest.NewServer(b.Handler())
		t.Cleanup(srv.Close)
		c.backends = append(c.backends, b)
		urls = append(urls, srv.URL)
	}
	env := map[string]string{"DATABASE_URL": dbURL, "REDIS_URL": redistest.URL(t) + "?pool_size=32", "REDIS_TIMEOUT": "5s", "POSTGRES_TIMEOUT": "5s"}
	maps.Copy(env, overrides)
	for range n {
		cfg := testConfig(t, urls, env)
		st, err := store.Open(cfg.DatabaseURL, cfg.PostgresTimeout)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(st.Close)
		rdb, err := quota.Open(cfg.RedisURL, cfg.RedisTimeout)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rdb.Close() })
		g := New(cfg, slog.New(slog.DiscardHandler), clock.Real{}, st, rdb)
		c.gateways = append(c.gateways, start(t, g))
		waitFor(t, "every backend healthy", func() bool { return g.pool.HealthyCount() == 3 })
	}
	return c
}

func openRedis(t *testing.T, url string) *redis.Client {
	t.Helper()
	rdb, err := quota.Open(url, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

// emptyRedis deletes the customer's keys, as a Redis restart would.
func (c *cluster) emptyRedis() {
	ctx := context.WithoutCancel(c.t.Context())
	c.rdb.Del(ctx, "quota:{"+c.customer.ID+"}:"+c.period, "rate:{"+c.customer.ID+"}")
}

// send sends one request through gateway i.
func (c *cluster) send(i int, id string) (int, http.Header, error) {
	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodGet, c.gateways[i].client+"/", nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set(auth.Header, c.key)
	req.Header.Set(demobackend.RequestIDHeader, id)
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header, nil
}

// received returns how many distinct requests the backends got, and fails the
// test if any arrived twice.
func (c *cluster) received() int {
	c.t.Helper()
	n := 0
	for _, b := range c.backends {
		for id, times := range b.Snapshot().Requests {
			if times != 1 {
				c.t.Errorf("request %s arrived %d times", id, times)
			}
			n++
		}
	}
	return n
}

func (c *cluster) recorded() int64 {
	c.t.Helper()
	used, err := c.store.Usage(c.t.Context(), c.customer.ID, c.period)
	if err != nil {
		c.t.Fatal(err)
	}
	return used
}

func (c *cluster) stopAll() {
	c.t.Helper()
	var wg sync.WaitGroup
	for i, g := range c.gateways {
		wg.Go(func() {
			if err := g.stop(); err != nil {
				c.t.Errorf("gateway %d: %v", i, err)
			}
		})
	}
	wg.Wait()
}

// The last write happens after the last request, so a clean stop loses nothing
// even if no periodic write ever ran.
func TestCleanStopRecordsAllUsage(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 1, 1000, 1000, 0, map[string]string{"USAGE_FLUSH_INTERVAL": "1h"})
	for i := range 7 {
		if code, _, err := c.send(0, fmt.Sprint(i)); err != nil || code != http.StatusOK {
			t.Fatalf("request %d: %d, %v", i, code, err)
		}
	}
	if n := c.recorded(); n != 0 {
		t.Fatalf("%d recorded before the stop, want 0 with an hourly write", n)
	}
	c.stopAll()
	if got, n := c.received(), c.recorded(); got != 7 || n != 7 {
		t.Fatalf("%d received, %d recorded after a clean stop; want 7 and 7", got, n)
	}
}

func TestQuotaIsRebuiltWhenRedisIsEmptied(t *testing.T) {
	t.Parallel()
	// No periodic writes: the rebuild itself must write what the gateway holds.
	c := newCluster(t, 1, 1000, 100, 90, map[string]string{"USAGE_FLUSH_INTERVAL": "1h"})
	send := func(n int, want string) {
		t.Helper()
		code, h, err := c.send(0, fmt.Sprint(n))
		if err != nil || code != http.StatusOK || h.Get("X-Quota-Remaining") != want {
			t.Fatalf("request %d: %d, %s remaining, %v; want 200 with %s", n, code, h.Get("X-Quota-Remaining"), err, want)
		}
	}
	send(1, "9")
	send(2, "8")
	c.emptyRedis()
	send(3, "7")
}

// With "open", an outage of Redis costs no requests and loses no usage, and the
// quota is right again afterwards.
func TestOpenThroughARedisOutage(t *testing.T) {
	t.Parallel()
	relay := redistest.NewRelay(t)
	c := newCluster(t, 1, 1000, 100, 0, map[string]string{
		"REDIS_URL": relay.URL, "REDIS_TIMEOUT": "1s", "QUOTA_ON_REDIS_DOWN": "open",
	})
	send := func(id string) http.Header {
		t.Helper()
		code, h, err := c.send(0, id)
		if err != nil || code != http.StatusOK {
			t.Fatalf("request %s: %d, %v; want 200", id, code, err)
		}
		return h
	}
	send("before")
	relay.Cut()
	for i := range 4 {
		h := send(fmt.Sprint("during-", i))
		if h.Get("X-Quota-Limit") != "100" || h.Get("X-Quota-Remaining") != "" {
			t.Fatalf("headers during the outage: %v; want the limit, and no guess of what remains", h)
		}
	}
	relay.Restore()
	waitFor(t, "Redis to count the outage", func() bool {
		n, _ := c.rdb.HGet(t.Context(), "quota:{"+c.customer.ID+"}:"+c.period, "used").Int()
		return n == 5
	})
	if h := send("after"); h.Get("X-Quota-Remaining") != "94" {
		t.Fatalf("%s remaining after the outage, want 94", h.Get("X-Quota-Remaining"))
	}
	c.stopAll()
	if got, n := c.received(), c.recorded(); got != 6 || n != 6 {
		t.Fatalf("%d received, %d recorded; want 6 and 6", got, n)
	}
}

func TestMetricsShowQuotaDecisions(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 1, 1000, 100, 98, nil)
	for i := range 3 {
		if _, _, err := c.send(0, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, c.gateways[0].admin+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/metrics = %d, %v", resp.StatusCode, err)
	}
	for _, want := range []string{
		`gateway_requests_total{status="200"} 2`,
		`gateway_requests_total{status="429"} 1`,
		`gateway_quota_decisions_total{decision="allowed"} 2`,
		`gateway_quota_decisions_total{decision="quota_exceeded"} 1`,
		// Four calls for three requests: the first found the quota missing.
		`gateway_redis_calls_total{result="ok",script="reserve"} 4`,
		`gateway_redis_calls_total{result="ok",script="restore"} 1`,
	} {
		if !strings.Contains(string(body), want+"\n") {
			t.Errorf("missing: %s", want)
		}
	}
	if strings.Contains(string(body), c.customer.ID) {
		t.Error("the metrics name a customer")
	}
}
