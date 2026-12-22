// Command backend runs a demo backend for local runs and crash tests.
//
// Settings: BACKEND_NAME (default: the host name) and LISTEN_ADDR (default :8081).
// Run with -healthcheck to probe the backend on this machine and exit 0 or 1; the
// container image has no shell or curl, so Docker uses this instead.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"api-gateway/internal/demobackend"
)

const shutdownTimeout = 10 * time.Second

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe /healthz on LISTEN_ADDR and exit")
	flag.Parse()

	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8081"
	}
	if *healthcheck {
		if err := probe(addr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	name := os.Getenv("BACKEND_NAME")
	if name == "" {
		h, err := os.Hostname()
		if err != nil {
			fmt.Fprintln(os.Stderr, "BACKEND_NAME is not set and the host name is unknown:", err)
			os.Exit(1)
		}
		name = h
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("backend", name)
	if err := run(log, name, addr); err != nil {
		log.Error("backend stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, name, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           demobackend.New(name).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", addr)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return fmt.Errorf("listen on %s: %w", addr, err)
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

//nolint:gosec // G704: the request only goes to loopback; the port is this process's own setting.
func probe(addr string) error {
	// Only the port is taken from LISTEN_ADDR: the probe runs inside the
	// container, so the backend is always on loopback.
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("parse LISTEN_ADDR %q: %w", addr, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	target := "http://" + net.JoinHostPort("127.0.0.1", port) + "/healthz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("health check request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health check: status %d", resp.StatusCode)
	}
	return nil
}
