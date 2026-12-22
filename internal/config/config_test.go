package config

import (
	"maps"
	"strings"
	"testing"
	"time"
)

const testToken = "0123456789abcdef0123456789abcdef"

// env returns a getenv that serves the required settings plus overrides. An
// override of "" removes the setting.
func env(overrides map[string]string) func(string) string {
	m := map[string]string{
		"ADMIN_TOKEN":  testToken,
		"BACKENDS":     "http://backend1:8081,http://backend2:8081",
		"REDIS_URL":    "redis://redis:6379/0",
		"DATABASE_URL": "postgres://gateway:s3cret-pw@postgres:5432/gateway?sslmode=disable",
	}
	maps.Copy(m, overrides)
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"ListenAddr", c.ListenAddr, ":8080"},
		{"AdminAddr", c.AdminAddr, ":9090"},
		{"QuotaMode", c.QuotaMode, QuotaSimple},
		{"QuotaOnRedisDown", c.QuotaOnRedisDown, RedisDownClosed},
		{"BatchSize", c.BatchSize, 50},
		{"ReportInterval", c.ReportInterval, time.Second},
		{"LeaseTime", c.LeaseTime, 10 * time.Second},
		{"LeaseSafetyMargin", c.LeaseSafetyMargin, 2 * time.Second},
		{"IdleRelease", c.IdleRelease, 5 * time.Second},
		{"UsageFlushInterval", c.UsageFlushInterval, time.Second},
		{"HealthInterval", c.HealthInterval, 2 * time.Second},
		{"HealthFailures", c.HealthFailures, 3},
		{"HealthSuccesses", c.HealthSuccesses, 2},
		{"MaxBodyBytes", c.MaxBodyBytes, int64(10 << 20)},
		{"AuthCacheTTL", c.AuthCacheTTL, 5 * time.Second},
		{"AuthCacheSize", c.AuthCacheSize, 100_000},
		{"backend count", len(c.Backends), 2},
		{"first backend", c.Backends[0].String(), "http://backend1:8081"},
	}
	for _, ch := range checks {
		if ch.got != ch.want {
			t.Errorf("%s = %v, want %v", ch.name, ch.got, ch.want)
		}
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := Load(env(map[string]string{
		"QUOTA_MODE":          "batch",
		"QUOTA_ON_REDIS_DOWN": "open",
		"BATCH_SIZE":          " 200 ",
		"REPORT_INTERVAL":     "200ms",
		"BACKENDS":            "http://a:1, https://b:2",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.QuotaMode != QuotaBatch || c.QuotaOnRedisDown != RedisDownOpen {
		t.Errorf("modes = %s/%s, want batch/open", c.QuotaMode, c.QuotaOnRedisDown)
	}
	if c.BatchSize != 200 {
		t.Errorf("BatchSize = %d, want 200", c.BatchSize)
	}
	if c.ReportInterval != 200*time.Millisecond {
		t.Errorf("ReportInterval = %s, want 200ms", c.ReportInterval)
	}
	if len(c.Backends) != 2 || c.Backends[1].Host != "b:2" {
		t.Errorf("Backends = %v, want a:1 and b:2", c.Backends)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"missing token", map[string]string{"ADMIN_TOKEN": ""}, "ADMIN_TOKEN: is required"},
		{"short token", map[string]string{"ADMIN_TOKEN": "short"}, "ADMIN_TOKEN: must be at least 32"},
		{"missing backends", map[string]string{"BACKENDS": ""}, "BACKENDS: is required"},
		{"backend not http", map[string]string{"BACKENDS": "ftp://x:1"}, "must be an http or https URL"},
		{"backend no host", map[string]string{"BACKENDS": "http://"}, "must be an http or https URL"},
		{"backend empty entry", map[string]string{"BACKENDS": "http://a:1,,http://b:1"}, "has an empty entry"},
		{"backend twice", map[string]string{"BACKENDS": "http://a:1,http://a:1"}, "twice"},
		{"backend credentials", map[string]string{"BACKENDS": "http://u:p@a:1"}, "must not contain credentials"},
		{"redis wrong scheme", map[string]string{"REDIS_URL": "http://redis:6379"}, "REDIS_URL: scheme must be one of redis, rediss"},
		{"database missing", map[string]string{"DATABASE_URL": ""}, "DATABASE_URL: is required"},
		{"database no host", map[string]string{"DATABASE_URL": "postgres:///db"}, "DATABASE_URL: has no host"},
		{"unknown quota mode", map[string]string{"QUOTA_MODE": "fast"}, `QUOTA_MODE: must be one of simple, batch, got "fast"`},
		{"unknown redis policy", map[string]string{"QUOTA_ON_REDIS_DOWN": "maybe"}, "QUOTA_ON_REDIS_DOWN: must be one of closed, open"},
		{"batch size zero", map[string]string{"BATCH_SIZE": "0"}, "BATCH_SIZE: must be at least 1"},
		{"batch size text", map[string]string{"BATCH_SIZE": "fifty"}, "BATCH_SIZE: must be a whole number"},
		{"duration without unit", map[string]string{"LEASE_TIME": "10"}, "LEASE_TIME: must be a duration"},
		{"negative duration", map[string]string{"REDIS_TIMEOUT": "-1s"}, "REDIS_TIMEOUT: must be positive"},
		{"same addresses", map[string]string{"ADMIN_ADDR": ":8080"}, "ADMIN_ADDR: must differ from LISTEN_ADDR"},
		{"margin not below lease time", map[string]string{"LEASE_SAFETY_MARGIN": "10s"}, "LEASE_SAFETY_MARGIN: must be less than LEASE_TIME"},
		{"report slower than lease", map[string]string{"REPORT_INTERVAL": "8s"}, "REPORT_INTERVAL: must be less than LEASE_TIME - LEASE_SAFETY_MARGIN (8s)"},
		{"health timeout over interval", map[string]string{"HEALTH_TIMEOUT": "3s"}, "HEALTH_TIMEOUT: must not exceed HEALTH_INTERVAL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(env(tt.env))
			if err == nil {
				t.Fatalf("Load succeeded, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadReportsEveryError(t *testing.T) {
	_, err := Load(env(map[string]string{
		"ADMIN_TOKEN": "",
		"BATCH_SIZE":  "-5",
		"QUOTA_MODE":  "x",
	}))
	if err == nil {
		t.Fatal("Load succeeded, want errors")
	}
	for _, name := range []string{"ADMIN_TOKEN", "BATCH_SIZE", "QUOTA_MODE"} {
		if !strings.Contains(err.Error(), name+":") {
			t.Errorf("error does not mention %s:\n%v", name, err)
		}
	}
}

func TestLoadSkipsCrossCheckOnBrokenInput(t *testing.T) {
	// A bad LEASE_TIME should give one error, not also a confusing margin error
	// computed from the default it fell back to.
	_, err := Load(env(map[string]string{"LEASE_TIME": "oops", "LEASE_SAFETY_MARGIN": "20s"}))
	if err == nil {
		t.Fatal("Load succeeded, want error")
	}
	if strings.Contains(err.Error(), "LEASE_SAFETY_MARGIN") {
		t.Fatalf("got a cross-field error on top of the parse error:\n%v", err)
	}
}

func TestLoadNeverEchoesSecrets(t *testing.T) {
	secrets := map[string]string{
		"ADMIN_TOKEN":  "tiny-but-secret",
		"DATABASE_URL": "mysql://gateway:hunter2-pw@db:3306/x",
		"REDIS_URL":    "redis://:hunter3-pw@%zz",
	}
	_, err := Load(env(secrets))
	if err == nil {
		t.Fatal("Load succeeded, want errors")
	}
	for _, leak := range []string{"tiny-but-secret", "hunter2-pw", "hunter3-pw"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error text contains secret %q:\n%v", leak, err)
		}
	}
}
