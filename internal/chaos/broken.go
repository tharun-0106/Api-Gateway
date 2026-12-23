package chaos

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Broken is a gateway with a mistake put in on purpose. If the checks do not
// notice it, they prove nothing about the real one.
type Broken struct {
	Name  string // also the image's name
	What  string
	Mode  string
	Kind  Kind  // of run that should expose it
	By    Check // the check that is meant to notice
	edits []edit
}

// edit replaces text that must be in the file exactly once. When the code changes,
// the edit then fails instead of quietly leaving the gateway in order.
type edit struct{ file, old, new string }

// BrokenGateways are the mistakes that the crash tests have to notice.
var BrokenGateways = []Broken{
	{
		Name: "increments", What: "Sends increments to Postgres instead of cumulative totals",
		Mode: "simple", Kind: Clean, By: CheckBilling,
		edits: []edit{
			{
				"internal/usage/usage.go",
				"Period: k.period, Used: c.total}",
				"Period: k.period, Used: c.total - c.written}",
			},
			{
				"internal/usage/usage.go",
				"\t\ttotal = c.total\n",
				"\t\ttotal = c.total - c.written\n",
			},
			{
				"internal/usage/usage.go",
				"c.written = max(c.written, t.Used)",
				"c.written += t.Used",
			},
			{
				"internal/store/usage.go",
				"used = GREATEST(usage_counters.used, EXCLUDED.used)",
				"used = usage_counters.used + EXCLUDED.used",
			},
		},
	},
	{
		Name: "deadline", What: "Ignores the local deadline of a lease",
		Mode: "batch", Kind: Crash, By: CheckStaleLease,
		edits: []edit{{
			"internal/quota/leases.go",
			"le.reserved < le.granted && now.Before(le.deadline) && now.Before(le.monthEnd)",
			"le.reserved < le.granted && now.Before(le.monthEnd)",
		}},
	},
	{
		Name: "reclaim", What: "Reclaims an expired lease without deleting it",
		Mode: "batch", Kind: Crash, By: CheckLeased,
		edits: []edit{{
			"internal/quota/lease_common.lua",
			"close(id, l[1], tonumber(l[2] or 0) - tonumber(l[3] or 0))",
			"redis.call('HINCRBY', quotaKey, 'leased', tonumber(l[3] or 0) - tonumber(l[2] or 0))",
		}},
	},
}

// overlay writes the changed files to dir, along with a file for `go build
// -overlay`, whose path it returns. The source in root stays as it is.
func (b Broken) overlay(root, dir string) (string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("find the source: %w", err)
	}
	changed := map[string]string{}
	for _, e := range b.edits {
		text, ok := changed[e.file]
		if !ok {
			data, err := os.ReadFile(filepath.Join(root, e.file)) //nolint:gosec // a source file of this repository
			if err != nil {
				return "", fmt.Errorf("break the gateway: %w", err)
			}
			text = string(data)
		}
		if n := strings.Count(text, e.old); n != 1 {
			return "", fmt.Errorf("break the gateway (%s): %s has %q %d times, want once", b.Name, e.file, e.old, n)
		}
		changed[e.file] = strings.Replace(text, e.old, e.new, 1)
	}
	replace := map[string]string{}
	for file, text := range changed {
		to := filepath.Join(dir, strings.ReplaceAll(file, "/", "_"))
		if err := os.WriteFile(to, []byte(text), 0o600); err != nil {
			return "", fmt.Errorf("break the gateway: %w", err)
		}
		replace[filepath.Join(root, filepath.FromSlash(file))] = to
	}
	data, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", fmt.Errorf("break the gateway: %w", err)
	}
	path := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("break the gateway: %w", err)
	}
	return path, nil
}

// build compiles the broken gateway for goos to out. An empty goos means this
// machine's own.
func (b Broken) build(ctx context.Context, root, dir, goos, out string) error {
	overlay, err := b.overlay(root, dir)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-overlay", overlay, "-o", out, "./cmd/gateway") //nolint:gosec // the arguments are the runner's own
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if goos != "" {
		cmd.Env = append(cmd.Env, "GOOS="+goos)
	}
	if msg, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build the broken gateway (%s): %w: %s", b.Name, err, lastBytes(string(msg), 2000))
	}
	return nil
}

// BuildImage builds the broken gateway's image, which must come after BuildImages:
// only the binary differs from the normal one.
func (b Broken) BuildImage(ctx context.Context, root string) (image string, err error) {
	dir, err := os.MkdirTemp("", "chaos-")
	if err != nil {
		return "", fmt.Errorf("break the gateway: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	content := filepath.Join(dir, "image")
	if err := os.Mkdir(content, 0o700); err != nil {
		return "", fmt.Errorf("break the gateway: %w", err)
	}
	if err := b.build(ctx, root, dir, "linux", filepath.Join(content, "gateway")); err != nil {
		return "", err
	}
	dockerfile := "FROM " + NormalImage + "\nCOPY --chmod=755 gateway /usr/local/bin/gateway\n"
	if err := os.WriteFile(filepath.Join(content, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		return "", fmt.Errorf("break the gateway: %w", err)
	}
	image = NormalImage + "-" + b.Name
	if _, err := docker(ctx, root, nil, "build", "-t", image, content); err != nil {
		return "", err
	}
	return image, nil
}
