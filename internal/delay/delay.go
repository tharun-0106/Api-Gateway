// Package delay is a TCP proxy that holds back the replies of a server, to show how
// the gateways do when Redis is further away than on one machine.
package delay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"api-gateway/internal/clock"
)

const dialTimeout = 2 * time.Second

// Proxy forwards connections to Target. Requests pass at once and replies after
// Delay, so one round trip takes that much longer. Replies wait side by side: the
// delay limits how soon they arrive, not how many.
type Proxy struct {
	Target string // host:port
	Delay  time.Duration
	Clock  clock.Clock
	Log    *slog.Logger
}

// Serve accepts connections on l until ctx ends.
func (p *Proxy) Serve(ctx context.Context, l net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		client, err := l.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("accept: %w", err)
		}
		wg.Go(func() {
			if err := p.forward(ctx, client); err != nil {
				p.Log.Warn("connection failed", "err", err)
			}
		})
	}
}

func (p *Proxy) forward(ctx context.Context, client net.Conn) error {
	defer func() { _ = client.Close() }()
	d := net.Dialer{Timeout: dialTimeout}
	server, err := d.DialContext(ctx, "tcp", p.Target)
	if err != nil {
		return fmt.Errorf("connect to the server: %w", err)
	}
	defer func() { _ = server.Close() }()
	return p.pipe(ctx, client, server)
}

// pipe joins two connections until either side closes its own.
func (p *Proxy) pipe(ctx context.Context, client, server net.Conn) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
		_ = server.Close()
	})
	defer stop()

	var wg sync.WaitGroup
	wg.Go(func() {
		defer cancel()
		_, _ = io.Copy(server, client)
	})
	err := p.replies(ctx, client, server)
	cancel()
	wg.Wait()
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return nil // how a connection normally ends
	}
	return err
}

type chunk struct {
	data []byte
	due  time.Time
}

func (p *Proxy) replies(ctx context.Context, client io.Writer, server io.Reader) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	waiting := make(chan chunk, 1024)
	var readErr error
	go func() {
		defer close(waiting)
		for {
			buf := make([]byte, 16<<10)
			n, err := server.Read(buf)
			if n > 0 {
				select {
				case waiting <- chunk{buf[:n], p.Clock.Now().Add(p.Delay)}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				readErr = err
				return
			}
		}
	}()
	for c := range waiting {
		if d := c.due.Sub(p.Clock.Now()); d > 0 {
			t := p.Clock.NewTimer(d)
			select {
			case <-t.C():
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			}
		}
		if _, err := client.Write(c.data); err != nil {
			return fmt.Errorf("write a reply: %w", err)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return readErr
}
