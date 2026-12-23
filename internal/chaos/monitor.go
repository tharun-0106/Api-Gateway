package chaos

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"api-gateway/internal/stack"
)

// snapshotScript returns every quota and lease hash. MONITOR shows it in its place
// among the other commands, so the state is known for an exact point in the stream.
const snapshotScript = `
local out = {}
for _, pattern in ipairs({'quota:*', 'lease:*'}) do
  for _, key in ipairs(redis.call('KEYS', pattern)) do
    out[#out + 1] = {key, redis.call('HGETALL', key)}
  end
end
return out`

const snapshotInterval = time.Second

// monitor records every write in Redis, across restarts, and how Redis's clock
// moves compared with the runner's.
type monitor struct {
	addr  string
	rdb   *redis.Client
	since func() time.Duration

	mu      sync.Mutex
	streams []*Stream
	marks   int
	clock   []clockSample
}

type clockSample struct {
	at     time.Duration // on the runner's clock
	offset time.Duration // of Redis's clock, from an arbitrary zero
}

// run records until ctx ends. ready is closed once the first stream has begun.
func (m *monitor) run(ctx context.Context, ready chan<- struct{}) {
	for ctx.Err() == nil {
		m.record(ctx, func() {
			if ready != nil {
				close(ready)
				ready = nil
			}
		})
		_ = stack.Sleep(ctx, 5*time.Millisecond) // Redis is down; try again
	}
}

// record follows one life of Redis.
func (m *monitor) record(ctx context.Context, started func()) {
	// Short, because Windows takes seconds to report a closed port, and every
	// moment that Redis is up unwatched counts.
	d := net.Dialer{Timeout: 200 * time.Millisecond}
	conn, err := d.DialContext(ctx, "tcp", m.addr)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := conn.Write([]byte("MONITOR\r\n")); err != nil {
		return
	}
	in := bufio.NewReaderSize(conn, 1<<20)
	if answer, err := in.ReadString('\n'); err != nil || !strings.HasPrefix(answer, "+OK") {
		return
	}

	s := &Stream{Later: map[string]State{}}
	streamEnded := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(streamEnded)
	wg.Go(func() { m.snapshots(ctx, s, streamEnded, started) })
	for {
		text, err := in.ReadString('\n')
		if err != nil {
			return
		}
		m.mu.Lock()
		s.Lines = append(s.Lines, Line{m.since(), strings.TrimRight(strings.TrimPrefix(text, "+"), "\r\n")})
		m.mu.Unlock()
	}
}

// snapshots takes the first snapshot of a stream as soon as possible, then one
// every second.
func (m *monitor) snapshots(ctx context.Context, s *Stream, ended <-chan struct{}, started func()) {
	t := time.NewTicker(snapshotInterval)
	defer t.Stop()
	for {
		mark, state, err := m.snapshot(ctx)
		m.mu.Lock()
		first := s.FirstMark == ""
		switch {
		case err != nil: // paused or gone
		case first:
			s.First, s.FirstMark = state, mark
			m.streams = append(m.streams, s)
		default:
			s.Later[mark] = state
		}
		m.mu.Unlock()
		if err == nil && first {
			started()
		}
		m.sampleClock(ctx)
		if err != nil && first {
			select {
			case <-ended:
				return
			default:
				_ = stack.Sleep(ctx, 5*time.Millisecond)
				continue
			}
		}
		select {
		case <-ended:
			return
		case <-t.C:
		}
	}
}

func (m *monitor) snapshot(ctx context.Context) (string, State, error) {
	m.mu.Lock()
	m.marks++
	mark := fmt.Sprintf("chaos-snapshot-%d", m.marks)
	m.mu.Unlock()
	hashes, err := m.rdb.Eval(ctx, snapshotScript, nil, mark).Slice()
	if err != nil {
		return "", State{}, fmt.Errorf("read the state in Redis: %w", err)
	}
	st := newState()
	for _, h := range hashes {
		pair, ok := h.([]any)
		if !ok || len(pair) != 2 {
			return "", State{}, fmt.Errorf("read the state in Redis: unexpected reply %v", h)
		}
		values, _ := pair[1].([]any)
		fields := make([]string, len(values))
		for i, v := range values {
			fields[i] = fmt.Sprint(v)
		}
		if err := st.setHash(fmt.Sprint(pair[0]), fields); err != nil {
			return "", State{}, err
		}
	}
	return mark, st, nil
}

// sampleClock compares Redis's clock with the runner's.
func (m *monitor) sampleClock(ctx context.Context) {
	before := m.since()
	now, err := m.rdb.Time(ctx).Result()
	after := m.since()
	if err != nil || after-before > 100*time.Millisecond {
		return // too slow to say when Redis read its clock
	}
	at := (before + after) / 2
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clock = append(m.clock, clockSample{at, time.Duration(now.UnixNano()) - at})
}

// clockGain returns the most that Redis's clock gained on the runner's within the
// lifetime of a lease.
func clockGain(samples []clockSample) time.Duration {
	var gain time.Duration
	for i, a := range samples {
		for _, b := range samples[i+1:] {
			if b.at-a.at > leaseTime {
				break
			}
			gain = max(gain, b.offset-a.offset)
		}
	}
	return gain
}

// result returns the streams and clock samples. Call it after run has returned.
func (m *monitor) result() ([]*Stream, []clockSample) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.streams, m.clock
}
