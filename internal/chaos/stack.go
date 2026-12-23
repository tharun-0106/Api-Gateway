package chaos

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	imagePrefix = "api-gateway-chaos/"
	// NormalImage is the gateway as it is in the source.
	NormalImage  = imagePrefix + "gateway"
	startTimeout = 30 * time.Second
	// Docker's port forwarding sometimes stalls for a while. A call to a backend
	// before or after the load is therefore tried again, on a new connection.
	callTries = 5
	tryTime   = 5 * time.Second
)

// docker runs the Docker CLI in dir and returns what it printed.
func docker(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // the arguments are the runner's own
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, lastBytes(errOut.String(), 2000))
	}
	return out.String(), nil
}

func lastBytes(s string, n int) string {
	return strings.TrimSpace(s[max(0, len(s)-n):])
}

// BuildImages builds the images of the services from the source in root.
func BuildImages(ctx context.Context, root string) error {
	for _, target := range []string{"gateway", "backend", "migrate"} {
		if _, err := docker(ctx, root, nil, "build", "--target", target, "-t", imagePrefix+target, "."); err != nil {
			return err
		}
	}
	return nil
}

// Stack is a Compose stack of its own, apart from the one `make up` starts.
type Stack struct {
	root    string
	project string
	env     []string
	image   string // of the gateways
	mode    string // their quota mode

	clients  [Gateways]string // base URLs
	admins   [Gateways]string
	backends [3]string
	redis    string // host:port
	database string // URL
	http     *http.Client
}

// StartStack starts a stack, except for its gateways. The name tells it apart from
// other stacks that run at the same time.
func StartStack(ctx context.Context, root, name string) (*Stack, error) {
	s := &Stack{
		root: root, project: "api-gateway-chaos-" + name, image: NormalImage, mode: "simple",
		http: controlClient(),
	}
	ports, err := freePorts(ctx, 2*Gateways+len(s.backends)+2)
	if err != nil {
		return nil, err
	}
	next := func(variable string) string {
		p := ports[0]
		ports = ports[1:]
		s.env = append(s.env, variable+"="+p)
		return "127.0.0.1:" + p
	}
	for i := range Gateways {
		s.clients[i] = "http://" + next(fmt.Sprintf("GATEWAY%d_HOST_PORT", i+1))
		s.admins[i] = "http://" + next(fmt.Sprintf("GATEWAY%d_ADMIN_HOST_PORT", i+1))
	}
	for i := range s.backends {
		s.backends[i] = "http://" + next(fmt.Sprintf("BACKEND%d_HOST_PORT", i+1))
	}
	s.redis = next("REDIS_HOST_PORT")
	// The credentials from .env.example, repeated so that variables set in the
	// caller's shell cannot replace them.
	s.database = "postgres://gateway:change-me@" + next("POSTGRES_HOST_PORT") + "/gateway?sslmode=disable"
	s.env = append(s.env, "POSTGRES_USER=gateway", "POSTGRES_PASSWORD=change-me", "POSTGRES_DB=gateway",
		"CHAOS_ADMIN_TOKEN="+rand.Text()+rand.Text())

	// Left over if an earlier run was interrupted.
	if err := s.Remove(ctx); err != nil {
		return nil, err
	}
	if err := s.compose(ctx, "up", "-d", "--no-build", "--wait", Redis, Postgres, "backend1", "backend2", "backend3"); err != nil {
		return nil, errors.Join(err, s.Remove(context.WithoutCancel(ctx)))
	}
	if err := s.compose(ctx, "run", "--rm", "--no-deps", "migrate"); err != nil {
		return nil, errors.Join(err, s.Remove(context.WithoutCancel(ctx)))
	}
	return s, nil
}

func controlClient() *http.Client {
	return &http.Client{Timeout: tryTime, Transport: &http.Transport{DisableKeepAlives: true}}
}

// freePorts returns ports that nothing on this machine uses right now.
func freePorts(ctx context.Context, n int) ([]string, error) {
	var ports []string
	var lc net.ListenConfig
	for range n {
		l, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("find a free port: %w", err)
		}
		defer func() { _ = l.Close() }() // all stay open until the end, so none repeats
		_, port, err := net.SplitHostPort(l.Addr().String())
		if err != nil {
			return nil, fmt.Errorf("find a free port: %w", err)
		}
		ports = append(ports, port)
	}
	return ports, nil
}

func (s *Stack) compose(ctx context.Context, args ...string) error {
	all := append([]string{
		"compose", "-p", s.project, "--env-file", ".env.example",
		"-f", "docker-compose.yml", "-f", "docker-compose.chaos.yml",
	}, args...)
	_, err := docker(ctx, s.root, append(s.env, "CHAOS_GATEWAY_IMAGE="+s.image, "CHAOS_QUOTA_MODE="+s.mode), all...)
	return err
}

// Remove deletes the stack with its data.
func (s *Stack) Remove(ctx context.Context) error {
	return s.compose(ctx, "down", "-v", "--remove-orphans", "--timeout", "1")
}

// UseGateways replaces the gateways by ones with the given image and quota mode.
// They do not run yet.
func (s *Stack) UseGateways(ctx context.Context, image, mode string) error {
	s.image, s.mode = image, mode
	args := []string{"up", "--no-start", "--no-build", "--no-deps", "--force-recreate"}
	for i := range Gateways {
		args = append(args, GatewayName(i))
	}
	return s.compose(ctx, args...)
}

func (s *Stack) container(service string) string { return s.project + "-" + service + "-1" }

// control runs a docker command such as kill or start on services.
func (s *Stack) control(ctx context.Context, command string, services ...string) error {
	args := []string{command}
	for _, name := range services {
		args = append(args, s.container(name))
	}
	_, err := docker(ctx, s.root, nil, args...)
	return err
}

// awaitSession waits until gateway i, which was just started, is ready, and returns
// the ID of its new session. seen has the IDs of earlier ones.
func (s *Stack) awaitSession(ctx context.Context, i int, seen map[string]bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	for s.once(ctx, http.MethodGet, s.admins[i]+"/readyz", nil) != nil {
		if err := sleep(ctx, 50*time.Millisecond); err != nil {
			return "", fmt.Errorf("gateway%d did not get ready: %w", i+1, err)
		}
	}
	for {
		// Far enough back to reach the start of the log of this session.
		out, err := docker(ctx, s.root, nil, "logs", "--tail", "5000", s.container(GatewayName(i)))
		if err != nil {
			return "", err
		}
		id := ""
		for line := range strings.Lines(out) {
			var entry struct {
				Source string `json:"usage_source"`
			}
			if strings.Contains(line, `"usage_source"`) && json.Unmarshal([]byte(line), &entry) == nil && !seen[entry.Source] {
				id = entry.Source
			}
		}
		if id != "" {
			return id, nil
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return "", fmt.Errorf("gateway%d did not log its session: %w", i+1, err)
		}
	}
}

// get fetches a URL and decodes the JSON answer into out, if out is not nil.
func (s *Stack) get(ctx context.Context, url string, out any) error {
	return s.call(ctx, http.MethodGet, url, out)
}

// call tries a request until it works. It must be one that is safe to repeat.
func (s *Stack) call(ctx context.Context, method, url string, out any) error {
	var err error
	for range callTries {
		if err = s.once(ctx, method, url, out); err == nil || ctx.Err() != nil {
			return err
		}
	}
	return fmt.Errorf("after %d tries: %w", callTries, err)
}

func (s *Stack) once(ctx context.Context, method, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, url, err)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: status %d", method, url, resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("%s %s: %w", method, url, err)
		}
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
