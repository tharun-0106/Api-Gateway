package delay

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"api-gateway/internal/clock"
)

// start runs a proxy in front of a server that sends every byte back, and returns a
// connection through it.
func start(t *testing.T, clk clock.Clock) net.Conn {
	t.Helper()
	var lc net.ListenConfig
	server, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := server.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	p := &Proxy{Target: server.Addr().String(), Delay: 2 * time.Millisecond, Clock: clk, Log: slog.New(slog.DiscardHandler)}
	go func() { done <- p.Serve(ctx, l) }()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
		_ = conn.Close()
		_ = server.Close()
	})
	return conn
}

func waitFor(t *testing.T, clk *clock.Fake, timers int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); clk.Waiters() != timers; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d timers, want %d", clk.Waiters(), timers)
		}
	}
}

func TestRepliesWaitForTheDelay(t *testing.T) {
	clk := clock.NewFake(time.Unix(0, 0))
	conn := start(t, clk)
	got := make(chan string)
	go func() {
		buf := make([]byte, 5)
		for {
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			got <- string(buf)
		}
	}()
	for _, text := range []string{"first", "again"} {
		if _, err := conn.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, clk, 1)
		clk.Advance(2*time.Millisecond - 1)
		waitFor(t, clk, 1) // one nanosecond is missing
		select {
		case s := <-got:
			t.Fatalf("%q came too early", s)
		default:
		}
		clk.Advance(1)
		if s := <-got; s != text {
			t.Fatalf("got %q, want %q", s, text)
		}
	}
}

func TestStopEndsConnections(t *testing.T) {
	conn := start(t, clock.Real{})
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	// The cleanup stops the proxy while the connection is still open, and fails if
	// Serve does not return.
}
