// Command delay is a TCP proxy that holds back a server's replies, for benchmarks
// with a Redis that is further away. Settings: LISTEN_ADDR, TARGET and DELAY.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"api-gateway/internal/clock"
	"api-gateway/internal/delay"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d, err := time.ParseDuration(os.Getenv("DELAY"))
	if err != nil {
		return fmt.Errorf("DELAY: %w", err)
	}
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", os.Getenv("LISTEN_ADDR"))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	p := &delay.Proxy{
		Target: os.Getenv("TARGET"), Delay: d, Clock: clock.Real{},
		Log: slog.New(slog.NewJSONHandler(os.Stdout, nil)),
	}
	return p.Serve(ctx, l)
}
