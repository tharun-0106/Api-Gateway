package stack

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Variant is a gateway with some of its source changed. The change is made when it
// is built, so the repository holds no code that must not be used.
type Variant struct {
	Name  string // also the image's name
	Edits []Edit
}

// Edit replaces text that must be in the file exactly once. When the code changes,
// the edit then fails instead of quietly leaving the gateway as it was.
type Edit struct{ File, Old, New string }

// overlay writes the changed files to dir, along with a file for `go build
// -overlay`, whose path it returns. The source in root stays as it is.
func (v Variant) overlay(root, dir string) (string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("find the source: %w", err)
	}
	changed := map[string]string{}
	for _, e := range v.Edits {
		text, ok := changed[e.File]
		if !ok {
			data, err := os.ReadFile(filepath.Join(root, e.File)) //nolint:gosec // a source file of this repository
			if err != nil {
				return "", fmt.Errorf("change the gateway: %w", err)
			}
			text = string(data)
		}
		if n := strings.Count(text, e.Old); n != 1 {
			return "", fmt.Errorf("change the gateway (%s): %s has %q %d times, want once", v.Name, e.File, e.Old, n)
		}
		changed[e.File] = strings.Replace(text, e.Old, e.New, 1)
	}
	replace := map[string]string{}
	for file, text := range changed {
		to := filepath.Join(dir, strings.ReplaceAll(file, "/", "_"))
		if err := os.WriteFile(to, []byte(text), 0o600); err != nil {
			return "", fmt.Errorf("change the gateway: %w", err)
		}
		replace[filepath.Join(root, filepath.FromSlash(file))] = to
	}
	data, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", fmt.Errorf("change the gateway: %w", err)
	}
	path := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("change the gateway: %w", err)
	}
	return path, nil
}

// Build compiles the changed gateway for goos to out. An empty goos means this
// machine's own.
func (v Variant) Build(ctx context.Context, root, dir, goos, out string) error {
	overlay, err := v.overlay(root, dir)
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
		return fmt.Errorf("build the changed gateway (%s): %w: %s", v.Name, err, lastBytes(string(msg), 2000))
	}
	return nil
}

// BuildImage builds the changed gateway's image, which must come after BuildImages:
// only the binary differs from the normal one.
func (v Variant) BuildImage(ctx context.Context, root string) (image string, err error) {
	dir, err := os.MkdirTemp("", "gateway-")
	if err != nil {
		return "", fmt.Errorf("change the gateway: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	content := filepath.Join(dir, "image")
	if err := os.Mkdir(content, 0o700); err != nil {
		return "", fmt.Errorf("change the gateway: %w", err)
	}
	if err := v.Build(ctx, root, dir, "linux", filepath.Join(content, "gateway")); err != nil {
		return "", err
	}
	dockerfile := "FROM " + NormalImage + "\nCOPY --chmod=755 gateway /usr/local/bin/gateway\n"
	if err := os.WriteFile(filepath.Join(content, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		return "", fmt.Errorf("change the gateway: %w", err)
	}
	image = NormalImage + "-" + v.Name
	if _, err := docker(ctx, root, nil, "build", "-t", image, content); err != nil {
		return "", err
	}
	return image, nil
}
