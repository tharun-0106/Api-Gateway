// Package config reads the gateway's settings from environment variables and
// checks them once at startup, so a bad value stops the process instead of
// surfacing later as odd behaviour.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// QuotaMode selects how the monthly quota is enforced.
type QuotaMode string

const (
	// QuotaSimple runs one Redis script per request.
	QuotaSimple QuotaMode = "simple"
	// QuotaBatch serves requests from leases held in memory.
	QuotaBatch QuotaMode = "batch"
)

// RedisDownPolicy says what to do with a request when quota cannot be checked.
type RedisDownPolicy string

const (
	// RedisDownClosed rejects with 503, so quota is never given away.
	RedisDownClosed RedisDownPolicy = "closed"
	// RedisDownOpen allows the request and keeps counting it for billing.
	RedisDownOpen RedisDownPolicy = "open"
)

// Config holds every gateway setting.
type Config struct {
	ListenAddr string // client traffic
	AdminAddr  string // admin API, /metrics, /healthz, /readyz
	AdminToken string

	Backends    []*url.URL
	RedisURL    string
	DatabaseURL string

	QuotaMode        QuotaMode
	QuotaOnRedisDown RedisDownPolicy

	BatchSize         int
	ReportInterval    time.Duration
	LeaseTime         time.Duration
	LeaseSafetyMargin time.Duration
	IdleRelease       time.Duration

	UsageFlushInterval time.Duration // how often cumulative usage goes to Postgres

	HealthInterval  time.Duration
	HealthTimeout   time.Duration
	HealthFailures  int // failures in a row that remove a backend
	HealthSuccesses int // successes in a row that restore it

	BackendDialTimeout     time.Duration
	BackendResponseTimeout time.Duration // until response headers arrive; then 504
	RedisTimeout           time.Duration
	PostgresTimeout        time.Duration
	ShutdownTimeout        time.Duration

	MaxBodyBytes  int64
	AuthCacheTTL  time.Duration
	AuthCacheSize int // most keys cached at once
}

// minAdminTokenLen keeps the admin token long enough that guessing is not practical.
const minAdminTokenLen = 32

// Load reads settings through getenv (os.Getenv in production). An empty value
// means "use the default". It returns every problem at once, not only the first.
func Load(getenv func(string) string) (Config, error) {
	r := reader{getenv: getenv}
	c := Config{
		ListenAddr: r.str("LISTEN_ADDR", ":8080"),
		AdminAddr:  r.str("ADMIN_ADDR", ":9090"),
		AdminToken: r.secret("ADMIN_TOKEN"),

		Backends:    r.backends("BACKENDS"),
		RedisURL:    r.secretURL("REDIS_URL", "redis", "rediss"),
		DatabaseURL: r.secretURL("DATABASE_URL", "postgres", "postgresql"),

		QuotaMode:        QuotaMode(r.oneOf("QUOTA_MODE", string(QuotaSimple), string(QuotaSimple), string(QuotaBatch))),
		QuotaOnRedisDown: RedisDownPolicy(r.oneOf("QUOTA_ON_REDIS_DOWN", string(RedisDownClosed), string(RedisDownClosed), string(RedisDownOpen))),

		BatchSize:         r.positiveInt("BATCH_SIZE", 50),
		ReportInterval:    r.positiveDuration("REPORT_INTERVAL", time.Second),
		LeaseTime:         r.positiveDuration("LEASE_TIME", 10*time.Second),
		LeaseSafetyMargin: r.positiveDuration("LEASE_SAFETY_MARGIN", 2*time.Second),
		IdleRelease:       r.positiveDuration("IDLE_RELEASE", 5*time.Second),

		UsageFlushInterval: r.positiveDuration("USAGE_FLUSH_INTERVAL", time.Second),

		HealthInterval:  r.positiveDuration("HEALTH_INTERVAL", 2*time.Second),
		HealthTimeout:   r.positiveDuration("HEALTH_TIMEOUT", time.Second),
		HealthFailures:  r.positiveInt("HEALTH_FAILURES", 3),
		HealthSuccesses: r.positiveInt("HEALTH_SUCCESSES", 2),

		BackendDialTimeout:     r.positiveDuration("BACKEND_DIAL_TIMEOUT", 2*time.Second),
		BackendResponseTimeout: r.positiveDuration("BACKEND_RESPONSE_TIMEOUT", 30*time.Second),
		RedisTimeout:           r.positiveDuration("REDIS_TIMEOUT", 500*time.Millisecond),
		PostgresTimeout:        r.positiveDuration("POSTGRES_TIMEOUT", 2*time.Second),
		ShutdownTimeout:        r.positiveDuration("SHUTDOWN_TIMEOUT", 30*time.Second),

		MaxBodyBytes:  int64(r.positiveInt("MAX_BODY_BYTES", 10<<20)),
		AuthCacheTTL:  r.positiveDuration("AUTH_CACHE_TTL", 5*time.Second),
		AuthCacheSize: r.positiveInt("AUTH_CACHE_SIZE", 100_000),
	}

	if c.AdminToken != "" && len(c.AdminToken) < minAdminTokenLen {
		r.fail("ADMIN_TOKEN", "must be at least %d characters", minAdminTokenLen)
	}
	if c.ListenAddr == c.AdminAddr {
		r.fail("ADMIN_ADDR", "must differ from LISTEN_ADDR (%s)", c.ListenAddr)
	}
	r.crossCheck(c)

	if len(r.errs) > 0 {
		return Config{}, fmt.Errorf("invalid settings:\n%w", errors.Join(r.errs...))
	}
	return c, nil
}

// crossCheck validates rules that involve more than one setting. It skips a
// rule when one of its settings already failed, to avoid a confusing second error.
func (r *reader) crossCheck(c Config) {
	if r.ok("LEASE_TIME", "LEASE_SAFETY_MARGIN") && c.LeaseSafetyMargin >= c.LeaseTime {
		r.fail("LEASE_SAFETY_MARGIN", "must be less than LEASE_TIME (%s), or a lease could never be used", c.LeaseTime)
	}
	// A lease is usable locally for LeaseTime - margin after each report. If
	// reports come less often, every lease would lapse before it is renewed.
	if r.ok("LEASE_TIME", "LEASE_SAFETY_MARGIN", "REPORT_INTERVAL") {
		if usable := c.LeaseTime - c.LeaseSafetyMargin; c.ReportInterval >= usable {
			r.fail("REPORT_INTERVAL", "must be less than LEASE_TIME - LEASE_SAFETY_MARGIN (%s)", usable)
		}
	}
	if r.ok("HEALTH_INTERVAL", "HEALTH_TIMEOUT") && c.HealthTimeout > c.HealthInterval {
		r.fail("HEALTH_TIMEOUT", "must not exceed HEALTH_INTERVAL (%s), or checks would overlap", c.HealthInterval)
	}
}

// reader parses values and collects errors. The names of settings that failed
// are kept so cross-field rules can skip them.
type reader struct {
	getenv func(string) string
	errs   []error
	failed map[string]bool
}

func (r *reader) fail(name, format string, args ...any) {
	if r.failed == nil {
		r.failed = map[string]bool{}
	}
	r.failed[name] = true
	r.errs = append(r.errs, fmt.Errorf("%s: %s", name, fmt.Sprintf(format, args...)))
}

func (r *reader) ok(names ...string) bool {
	for _, n := range names {
		if r.failed[n] {
			return false
		}
	}
	return true
}

func (r *reader) get(name string) string {
	return strings.TrimSpace(r.getenv(name))
}

func (r *reader) str(name, def string) string {
	if v := r.get(name); v != "" {
		return v
	}
	return def
}

// secret reads a required value. Errors never include the value itself.
func (r *reader) secret(name string) string {
	v := r.get(name)
	if v == "" {
		r.fail(name, "is required")
	}
	return v
}

// secretURL reads a required URL that may contain a password. url.Parse puts
// the input in its error text, so that error is not passed on.
func (r *reader) secretURL(name string, schemes ...string) string {
	v := r.secret(name)
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil {
		r.fail(name, "is not a valid URL")
		return ""
	}
	if slices.Contains(schemes, u.Scheme) {
		if u.Host == "" {
			r.fail(name, "has no host")
			return ""
		}
		return v
	}
	r.fail(name, "scheme must be one of %s, got %q", strings.Join(schemes, ", "), u.Scheme)
	return ""
}

func (r *reader) oneOf(name, def string, allowed ...string) string {
	v := r.str(name, def)
	if slices.Contains(allowed, v) {
		return v
	}
	r.fail(name, "must be one of %s, got %q", strings.Join(allowed, ", "), v)
	return def
}

func (r *reader) positiveInt(name string, def int) int {
	v := r.get(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		r.fail(name, "must be a whole number, got %q", v)
		return def
	}
	if n < 1 {
		r.fail(name, "must be at least 1, got %d", n)
		return def
	}
	return n
}

func (r *reader) positiveDuration(name string, def time.Duration) time.Duration {
	v := r.get(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		r.fail(name, "must be a duration such as 500ms or 2s, got %q", v)
		return def
	}
	if d <= 0 {
		r.fail(name, "must be positive, got %s", d)
		return def
	}
	return d
}

// backends reads a comma-separated list of backend base URLs.
func (r *reader) backends(name string) []*url.URL {
	v := r.get(name)
	if v == "" {
		r.fail(name, "is required: a comma-separated list such as http://backend1:8081,http://backend2:8081")
		return nil
	}
	var out []*url.URL
	seen := map[string]bool{}
	for raw := range strings.SplitSeq(v, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			r.fail(name, "has an empty entry")
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			r.fail(name, "entry %q must be an http or https URL with a host", raw)
			continue
		}
		if u.User != nil {
			r.fail(name, "entry for host %q must not contain credentials", u.Host)
			continue
		}
		if seen[u.String()] {
			r.fail(name, "lists %q twice", raw)
			continue
		}
		seen[u.String()] = true
		out = append(out, u)
	}
	return out
}
