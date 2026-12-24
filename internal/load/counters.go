package load

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"api-gateway/internal/quota"
)

// Counters are totals since the services started, or the difference of two of them.
type Counters struct {
	// RedisCalls is the scripts that Redis ran. Commands inside a script are part of
	// that one call.
	RedisCalls int64
	RedisCPU   float64 // seconds
	GatewayCPU float64 // seconds, all gateways together
}

func (c Counters) minus(o Counters) Counters {
	return Counters{c.RedisCalls - o.RedisCalls, c.RedisCPU - o.RedisCPU, c.GatewayCPU - o.GatewayCPU}
}

const (
	counterTimeout = 2 * time.Second
	roundTrips     = 101
)

// counterReader reads the counters from outside the gateways.
type counterReader struct {
	redis   *redis.Client // nil if there is none to read
	metrics []string
	http    *http.Client
}

func newCounterReader(opts Options) (*counterReader, error) {
	c := &counterReader{metrics: opts.Metrics, http: &http.Client{Timeout: counterTimeout}}
	if opts.Redis != "" {
		var err error
		if c.redis, err = quota.Open("redis://"+opts.Redis+"/0", counterTimeout); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (c *counterReader) close() {
	if c.redis != nil {
		_ = c.redis.Close()
	}
}

func (c *counterReader) read(ctx context.Context) (Counters, error) {
	var out Counters
	if c.redis != nil {
		info, err := c.redis.Info(ctx, "commandstats", "cpu").Result()
		if err != nil {
			return out, fmt.Errorf("read Redis's counters: %w", err)
		}
		if out.RedisCalls, out.RedisCPU, err = parseInfo(info); err != nil {
			return out, err
		}
	}
	for _, url := range c.metrics {
		s, err := c.gatewayCPU(ctx, url)
		if err != nil {
			return out, err
		}
		out.GatewayCPU += s
	}
	return out, nil
}

func (c *counterReader) gatewayCPU(ctx context.Context, url string) (float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("read metrics: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("read metrics: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return parseCPU(resp.Body)
}

func parseCPU(metrics io.Reader) (float64, error) {
	in := bufio.NewScanner(metrics)
	for in.Scan() {
		if v, ok := strings.CutPrefix(in.Text(), "process_cpu_seconds_total "); ok {
			s, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return 0, fmt.Errorf("read metrics: %w", err)
			}
			return s, nil
		}
	}
	return 0, errors.Join(errors.New("read metrics: no CPU time"), in.Err())
}

// parseInfo reads the answer to INFO commandstats cpu.
func parseInfo(info string) (calls int64, cpu float64, err error) {
	times := 0
	for line := range strings.Lines(info) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), ":")
		switch name {
		case "cmdstat_evalsha", "cmdstat_eval": // eval: the first call of a script
			first, _, _ := strings.Cut(value, ",")
			n, err := strconv.ParseInt(strings.TrimPrefix(first, "calls="), 10, 64)
			if err != nil {
				return 0, 0, fmt.Errorf("read Redis's counters: %w", err)
			}
			calls += n
		case "used_cpu_sys", "used_cpu_user":
			s, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return 0, 0, fmt.Errorf("read Redis's counters: %w", err)
			}
			cpu += s
			times++
		}
	}
	if times != 2 {
		return 0, 0, errors.New("read Redis's counters: no CPU time")
	}
	return calls, cpu, nil
}

// roundTrip returns the median time that Redis at addr takes to answer a PING.
func roundTrip(ctx context.Context, addr string) (time.Duration, error) {
	rdb, err := quota.Open("redis://"+addr+"/0", counterTimeout)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rdb.Close() }()
	var times []time.Duration
	for range roundTrips {
		start := time.Now()
		if err := rdb.Ping(ctx).Err(); err != nil {
			return 0, fmt.Errorf("ping Redis: %w", err)
		}
		times = append(times, time.Since(start))
	}
	return percentile(times, 50), nil
}

// cpuModel is the processor's name on Linux, or empty.
func cpuModel() string {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	return parseCPUModel(string(data))
}

func parseCPUModel(info string) string {
	for line := range strings.Lines(info) {
		if name, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "model name" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
