// Package stack runs throwaway Compose stacks for the crash tests and benchmarks.
// They are separate from the one that `make up` starts.
package stack

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"api-gateway/internal/apikey"
	"api-gateway/internal/store"
)

// Gateways is how many gateways a stack has.
const Gateways = 3

// The services of a stack, apart from the gateways and backends.
const (
	Redis    = "redis"
	Postgres = "postgres"
)

// delayProxy is the service between the gateways and Redis when replies are delayed.
const delayProxy = "delay"

// GatewayName is the service name of gateway i, counted from 0.
func GatewayName(i int) string { return fmt.Sprintf("gateway%d", i+1) }

const (
	imagePrefix = "api-gateway-test/"
	// NormalImage is the gateway as it is in the source.
	NormalImage = imagePrefix + "gateway"
	// StartTimeout is how long a service may take to start.
	StartTimeout = 30 * time.Second
	// CallTimeout is for calls to Redis and Postgres from the runner.
	CallTimeout = 5 * time.Second
	// Docker's port forwarding sometimes stalls for a while. A call to a backend
	// before or after the load is therefore tried again, on a new connection.
	callTries = 5
	tryTime   = 5 * time.Second
	perMinute = 1_000_000 // requests, for every customer
)

// docker runs the Docker CLI in dir and returns what it printed.
func docker(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	return dockerWith(ctx, dir, env, nil, args...)
}

// dockerWith is docker with something to read on standard input.
func dockerWith(ctx context.Context, dir string, env []string, in io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // the arguments are the runner's own
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = in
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

// BuildImages builds the images of the services from the source in root, and those of
// any tools that the runner needs beside them.
func BuildImages(ctx context.Context, root string, tools ...string) error {
	for _, target := range append([]string{"gateway", "backend", "migrate"}, tools...) {
		if _, err := docker(ctx, root, nil, "build", "--target", target, "-t", imagePrefix+target, "."); err != nil {
			return err
		}
	}
	return nil
}

// Settings are what a runner may change about the gateways. Everything else is the
// default in .env.example, and so are values left at zero.
type Settings struct {
	Image          string // NormalImage if empty
	Mode           string // quota mode
	BatchSize      int
	ReportInterval time.Duration
	RedisDelay     time.Duration // added to every reply of Redis
	Procs          int           // GOMAXPROCS
	// DropLogs throws away what the gateways log. They still write it. Docker needs
	// more CPU time to store a line per request than Redis does to count them.
	DropLogs bool
	Backends string // comma-separated URLs
}

// RedisHost is the service that the gateways use as Redis.
func (s Settings) RedisHost() string {
	if s.RedisDelay > 0 {
		return delayProxy
	}
	return Redis
}

func (s Settings) env() []string {
	env := []string{"STACK_GATEWAY_IMAGE=" + cmp.Or(s.Image, NormalImage), "STACK_QUOTA_MODE=" + cmp.Or(s.Mode, "simple")}
	// Always set, so that a variable in the caller's shell cannot get in.
	size, interval, procs := "", "", ""
	if s.BatchSize > 0 {
		size = strconv.Itoa(s.BatchSize)
	}
	if s.ReportInterval > 0 {
		interval = s.ReportInterval.String()
	}
	if s.Procs > 0 {
		procs = strconv.Itoa(s.Procs)
	}
	logs := ""
	if s.DropLogs {
		logs = "none"
	}
	return append(env, "STACK_LOG_DRIVER="+logs, "STACK_BATCH_SIZE="+size, "STACK_REPORT_INTERVAL="+interval,
		"STACK_REDIS_URL=redis://"+s.RedisHost()+":6379/0", "STACK_REDIS_DELAY="+s.RedisDelay.String(),
		"STACK_GATEWAY_PROCS="+procs, "STACK_BACKENDS="+s.Backends)
}

// Stack is a Compose stack of its own. The addresses are on this machine.
type Stack struct {
	Clients  [Gateways]string // base URLs
	Admins   [Gateways]string
	Backends [3]string
	Redis    string // host:port
	Settings Settings

	root     string
	project  string
	env      []string
	database string // URL
	http     *http.Client
}

// Start starts a stack, except for its gateways. The name tells it apart from
// other stacks that run at the same time.
func Start(ctx context.Context, root, name string) (*Stack, error) {
	s := &Stack{root: root, project: "api-gateway-" + name, http: controlClient()}
	ports, err := freePorts(ctx, 2*Gateways+len(s.Backends)+2)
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
		s.Clients[i] = "http://" + next(fmt.Sprintf("GATEWAY%d_HOST_PORT", i+1))
		s.Admins[i] = "http://" + next(fmt.Sprintf("GATEWAY%d_ADMIN_HOST_PORT", i+1))
	}
	for i := range s.Backends {
		s.Backends[i] = "http://" + next(fmt.Sprintf("BACKEND%d_HOST_PORT", i+1))
	}
	s.Redis = next("REDIS_HOST_PORT")
	// The credentials from .env.example, repeated so that variables set in the
	// caller's shell cannot replace them.
	s.database = "postgres://gateway:change-me@" + next("POSTGRES_HOST_PORT") + "/gateway?sslmode=disable"
	s.env = append(s.env, "POSTGRES_USER=gateway", "POSTGRES_PASSWORD=change-me", "POSTGRES_DB=gateway",
		"STACK_ADMIN_TOKEN="+rand.Text()+rand.Text())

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
	_, err := s.composeWith(ctx, nil, args...)
	return err
}

func (s *Stack) composeWith(ctx context.Context, in io.Reader, args ...string) (string, error) {
	all := append([]string{
		// The profile is for removing the services in it; none starts unasked.
		"compose", "-p", s.project, "--profile", "bench", "--env-file", ".env.example",
		"-f", "docker-compose.yml", "-f", "docker-compose.test.yml",
	}, args...)
	return dockerWith(ctx, s.root, append(slices.Clone(s.env), s.Settings.env()...), in, all...)
}

// RunTool runs a one-off container of a service, gives it in on standard input, and
// returns what it printed.
func (s *Stack) RunTool(ctx context.Context, service string, in io.Reader) (string, error) {
	return s.composeWith(ctx, in, "run", "--rm", "-T", "--no-deps", service)
}

// Remove deletes the stack with its data.
func (s *Stack) Remove(ctx context.Context) error {
	return s.compose(ctx, "down", "-v", "--remove-orphans", "--timeout", "1")
}

// UseGateways replaces the gateways by ones with the given settings. They do not
// run yet.
func (s *Stack) UseGateways(ctx context.Context, settings Settings) error {
	s.Settings = settings
	if settings.RedisDelay > 0 {
		if err := s.compose(ctx, "up", "-d", "--no-build", "--no-deps", "--wait", delayProxy); err != nil {
			return err
		}
	}
	args := []string{"up", "--no-start", "--no-build", "--no-deps", "--force-recreate"}
	for i := range Gateways {
		args = append(args, GatewayName(i))
	}
	return s.compose(ctx, args...)
}

func (s *Stack) container(service string) string { return s.project + "-" + service + "-1" }

// BackendAddresses returns the backends' URLs inside the stack, with IP addresses
// instead of names.
func (s *Stack) BackendAddresses(ctx context.Context) (string, error) {
	var urls []string
	for i := range s.Backends {
		ip, err := docker(ctx, s.root, nil, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
			s.container(fmt.Sprintf("backend%d", i+1)))
		if err != nil {
			return "", err
		}
		urls = append(urls, "http://"+strings.TrimSpace(ip)+":8081")
	}
	return strings.Join(urls, ","), nil
}

// Control runs a docker command such as kill or start on services.
func (s *Stack) Control(ctx context.Context, command string, services ...string) error {
	args := []string{command}
	for _, name := range services {
		args = append(args, s.container(name))
	}
	_, err := docker(ctx, s.root, nil, args...)
	return err
}

// AwaitReady waits until gateway i, which was just started, is ready.
func (s *Stack) AwaitReady(ctx context.Context, i int) error {
	ctx, cancel := context.WithTimeout(ctx, StartTimeout)
	defer cancel()
	for s.once(ctx, http.MethodGet, s.Admins[i]+"/readyz", nil) != nil {
		if err := Sleep(ctx, 50*time.Millisecond); err != nil {
			return fmt.Errorf("gateway%d did not get ready: %w", i+1, err)
		}
	}
	return nil
}

// AwaitSession waits until gateway i, which was just started, is ready, and returns
// the ID of its new session. seen has the IDs of earlier ones.
func (s *Stack) AwaitSession(ctx context.Context, i int, seen map[string]bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, StartTimeout)
	defer cancel()
	if err := s.AwaitReady(ctx, i); err != nil {
		return "", err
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
		if err := Sleep(ctx, 100*time.Millisecond); err != nil {
			return "", fmt.Errorf("gateway%d did not log its session: %w", i+1, err)
		}
	}
}

// Handled tells which session of gateway i answered each request, by request ID, from
// the gateway's log. A request that was cut off when the gateway died is not in it.
func (s *Stack) Handled(ctx context.Context, i int) (map[string]string, error) {
	out, err := docker(ctx, s.root, nil, "logs", s.container(GatewayName(i)))
	if err != nil {
		return nil, err
	}
	return parseHandled(out), nil
}

func parseHandled(log string) map[string]string {
	handled := map[string]string{}
	session := ""
	for line := range strings.Lines(log) {
		var entry struct {
			Source  string `json:"usage_source"`
			Request string `json:"request_id"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue // cut off when the gateway was killed
		}
		if entry.Source != "" {
			session = entry.Source
		}
		if entry.Request != "" {
			handled[entry.Request] = session
		}
	}
	return handled
}

// Connect opens a connection to the stack's Postgres.
func (s *Stack) Connect(ctx context.Context) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	db, err := pgx.Connect(ctx, s.database)
	if err != nil {
		return nil, fmt.Errorf("connect to Postgres: %w", err)
	}
	return db, nil
}

// Customer is a customer that a runner made.
type Customer struct {
	ID  string
	Key string
}

// CreateCustomers makes one customer for each of the monthly limits. The per-minute
// limit is far away.
func (s *Stack) CreateCustomers(ctx context.Context, limits []int64) ([]Customer, error) {
	db, err := s.Connect(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close(context.WithoutCancel(ctx)) }()
	st, err := store.Open(s.database, CallTimeout)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	var customers []Customer
	for i, limit := range limits {
		plan := fmt.Sprintf("test-%d", limit)
		if _, err := db.Exec(ctx, `INSERT INTO plans (id, per_minute, per_month) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, plan, perMinute, limit); err != nil {
			return nil, fmt.Errorf("create plan: %w", err)
		}
		c, err := st.CreateCustomer(ctx, fmt.Sprintf("test %d", i+1), plan)
		if err != nil {
			return nil, err
		}
		key, hash := apikey.Generate()
		if _, err := st.CreateKey(ctx, c.ID, hash); err != nil {
			return nil, err
		}
		customers = append(customers, Customer{ID: c.ID, Key: key})
	}
	return customers, nil
}

// Get fetches a URL and decodes the JSON answer into out, if out is not nil.
func (s *Stack) Get(ctx context.Context, url string, out any) error {
	return s.Call(ctx, http.MethodGet, url, out)
}

// Call tries a request until it works. It must be one that is safe to repeat.
func (s *Stack) Call(ctx context.Context, method, url string, out any) error {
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

// Sleep waits for d, or until ctx ends.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
