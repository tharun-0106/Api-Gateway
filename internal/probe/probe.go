// Package probe checks a server running on this machine. Container images have
// no shell or curl, so each binary probes itself for Docker health checks.
package probe

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Local sends GET path to the server listening on addr (such as ":8081") and
// returns an error unless it answers 200 within timeout. Only the port is taken
// from addr: the probe runs next to the server, so the target is always loopback.
//
//nolint:gosec // G704: the request only goes to loopback; the port is this process's own setting.
func Local(addr, path string, timeout time.Duration) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("parse address %q: %w", addr, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	target := "http://" + net.JoinHostPort("127.0.0.1", port) + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("build probe request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("probe %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("probe %s: status %d", path, resp.StatusCode)
	}
	return nil
}
