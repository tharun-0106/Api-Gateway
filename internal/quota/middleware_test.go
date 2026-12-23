package quota

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"api-gateway/internal/auth"
	"api-gateway/internal/balancer"
	"api-gateway/internal/proxy"
	"api-gateway/internal/quota/redistest"
	"api-gateway/internal/store"
)

// limited serves the quota check and a real proxy over backends.
type limited struct {
	*httptest.Server
	counted atomic.Int64
	period  atomic.Value
}

func serveLimited(t *testing.T, l *Limiter, c store.Customer, healthy bool, backends ...string) *limited {
	t.Helper()
	var urls []*url.URL
	for _, b := range backends {
		u, err := url.Parse(b)
		if err != nil {
			t.Fatal(err)
		}
		urls = append(urls, u)
	}
	pool := balancer.New(urls)
	for _, b := range pool.Backends() {
		pool.SetHealthy(b, healthy)
	}
	p := proxy.New(pool, proxy.Options{DialTimeout: 500 * time.Millisecond, ResponseTimeout: 500 * time.Millisecond}, slog.New(slog.DiscardHandler))
	s := &limited{}
	h := proxy.BodyLimit(1000)(Middleware(l, func(id, period string) {
		if id != c.ID {
			t.Errorf("counted for customer %s, want %s", id, c.ID)
		}
		s.period.Store(period)
		s.counted.Add(1)
	})(p))
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(auth.WithCustomer(r.Context(), c)))
	}))
	t.Cleanup(s.Close)
	return s
}

type answer struct {
	status int
	header http.Header
	msg    string
}

func send(ctx context.Context, target string, body io.Reader) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, body)
	if err != nil {
		return answer{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var e struct{ Error string }
	_ = json.NewDecoder(resp.Body).Decode(&e)
	return answer{resp.StatusCode, resp.Header, e.Error}, nil
}

// closedPort returns a URL where nothing listens.
func closedPort(t *testing.T) string {
	t.Helper()
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()
	return s.URL
}

// A request counts exactly when a backend may have seen it, whatever the
// response. Otherwise its quota goes back.
func TestWhatCounts(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}") }
		drop := func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler) //nolint:forbidigo // closes the connection without an answer
		}
		hang := func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}
		for name, tc := range map[string]struct {
			backend   http.HandlerFunc // nil: nothing listens
			deadFirst bool             // an unreachable backend is tried before it
			unhealthy bool
			body      io.Reader
			status    int
			counted   int64
		}{
			"answered":                        {backend: ok, status: 200, counted: 1},
			"backend error":                   {backend: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, status: 500, counted: 1},
			"connection broke after sending":  {backend: drop, status: 502, counted: 1},
			"backend timed out":               {backend: hang, status: 504, counted: 1},
			"body grew too large while sent":  {backend: hang, body: io.MultiReader(strings.NewReader(strings.Repeat("x", 5000))), status: 413, counted: 1},
			"second backend after a dead one": {backend: ok, deadFirst: true, status: 200, counted: 1},
			"no healthy backend":              {backend: ok, unhealthy: true, status: 503, counted: 0},
			"connection could not be opened":  {status: 502, counted: 0},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				l, _ := newLimiter(t, m, redistest.URL(t), &record{used: 10})
				var backends []string
				if tc.deadFirst || tc.backend == nil {
					backends = append(backends, closedPort(t))
				}
				if tc.backend != nil {
					b := httptest.NewServer(tc.backend)
					t.Cleanup(b.Close)
					backends = append(backends, b.URL)
				}
				s := serveLimited(t, l, f.customer(plan(100, 100)), !tc.unhealthy, backends...)
				a, err := send(t.Context(), s.URL, tc.body)
				if err != nil {
					t.Fatal(err)
				}
				if a.status != tc.status {
					t.Fatalf("status %d (%s), want %d", a.status, a.msg, tc.status)
				}
				if n := s.counted.Load(); n != tc.counted {
					t.Errorf("counted %d times, want %d", n, tc.counted)
				}
				l.Close(t.Context()) // or an unused part of a lease would count too
				if n := f.used(); n != 10+tc.counted {
					t.Errorf("Redis counts %d used, want %d", n, 10+tc.counted)
				}
				if tc.counted > 0 && s.period.Load() != f.period.Name {
					t.Errorf("counted toward %v, want %s", s.period.Load(), f.period.Name)
				}
			})
		}
	})
}

func TestClientLeavingMidRequestCounts(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		l, _ := newLimiter(t, m, redistest.URL(t), &record{})
		arrived := make(chan struct{})
		b := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(arrived)
			<-r.Context().Done()
		}))
		defer b.Close()
		s := serveLimited(t, l, f.customer(plan(100, 100)), true, b.URL)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = send(ctx, s.URL, nil)
		}()
		<-arrived
		// Counted while the backend is still working, not once it has answered.
		if n := s.counted.Load(); n != 1 {
			t.Errorf("counted %d times when the backend got it, want 1", n)
		}
		cancel()
		<-done
		s.Close()            // waits for the handler, so a wrong release would have happened
		l.Close(t.Context()) // or an unused part of a lease would count too
		if n := f.used(); n != 1 || s.counted.Load() != 1 {
			t.Fatalf("used %d, counted %d; want 1 and 1", n, s.counted.Load())
		}
	})
}

func TestClientGoneBeforeSendingIsReleased(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		f.restoreTo(0) // so there is no rebuild to wait for
		l, _ := newLimiter(t, m, redistest.URL(t), &record{})
		c := f.customer(plan(100, 100))
		s := serveLimited(t, l, c, true, closedPort(t))
		ctx, cancel := context.WithCancel(auth.WithCustomer(t.Context(), c))
		cancel()
		s.Config.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
		l.Close(t.Context()) // or an unused part of a lease would count too
		if n := f.used(); n != 0 || s.counted.Load() != 0 {
			t.Fatalf("used %d, counted %d; want nothing", n, s.counted.Load())
		}
	})
}

func TestRefusals(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		var reached atomic.Int64
		b := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
		defer b.Close()

		for name, tc := range map[string]struct {
			plan       store.Plan
			msg        string
			remaining  string
			retryAfter func(*fixture) (lo, hi int64)
		}{
			"rate limit": {plan(1, 100), "rate limit exceeded", "99", func(*fixture) (int64, int64) { return 1, 60 }},
			"month": {plan(100, 1), "monthly quota exceeded", "0", func(f *fixture) (int64, int64) {
				left := f.period.end - time.Now().Unix()
				return left - 60, left + 60
			}},
		} {
			t.Run(name, func(t *testing.T) {
				f := newFixture(t)
				l, _ := newLimiter(t, m, redistest.URL(t), &record{})
				s := serveLimited(t, l, f.customer(tc.plan), true, b.URL)
				reached.Store(0)

				a, err := send(t.Context(), s.URL, nil)
				if err != nil || a.status != http.StatusOK {
					t.Fatalf("first request: %+v, %v", a, err)
				}
				limit := strconv.FormatInt(tc.plan.PerMonth, 10)
				if l, r := a.header.Get("X-Quota-Limit"), a.header.Get("X-Quota-Remaining"); l != limit || r != tc.remaining {
					t.Errorf("quota headers %s and %s, want %s and %s", l, r, limit, tc.remaining)
				}

				a, err = send(t.Context(), s.URL, nil)
				if err != nil || a.status != http.StatusTooManyRequests || a.msg != tc.msg {
					t.Fatalf("second request: %+v, %v; want 429 %q", a, err, tc.msg)
				}
				if r := a.header.Get("X-Quota-Remaining"); r != tc.remaining {
					t.Errorf("remaining %s on the refusal, want %s", r, tc.remaining)
				}
				lo, hi := tc.retryAfter(f)
				if n, err := strconv.ParseInt(a.header.Get("Retry-After"), 10, 64); err != nil || n < lo || n > hi {
					t.Errorf("Retry-After = %q, want %d to %d seconds", a.header.Get("Retry-After"), lo, hi)
				}
				if reached.Load() != 1 || s.counted.Load() != 1 {
					t.Errorf("%d reached the backend and %d counted, want only the first", reached.Load(), s.counted.Load())
				}
			})
		}
	})
}

func TestQuotaUnavailableIs503(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		relay := redistest.NewRelay(t)
		relay.Cut()
		l, _ := newLimiter(t, m, relay.URL, &record{})
		s := serveLimited(t, l, f.customer(plan(100, 100)), true, closedPort(t))
		a, err := send(t.Context(), s.URL, nil)
		if err != nil || a.status != http.StatusServiceUnavailable || a.msg != "cannot check quota right now" {
			t.Fatalf("got %+v, %v; want 503", a, err)
		}
		if a.header.Get("X-Quota-Remaining") != "" {
			t.Error("remaining quota sent although it is unknown")
		}
	})
}

func TestWholeSeconds(t *testing.T) {
	t.Parallel()
	for d, want := range map[time.Duration]int64{
		0: 1, time.Millisecond: 1, time.Second: 1, time.Second + 1: 2, 6 * time.Second: 6,
	} {
		if got := wholeSeconds(d); got != want {
			t.Errorf("wholeSeconds(%v) = %d, want %d", d, got, want)
		}
	}
}
