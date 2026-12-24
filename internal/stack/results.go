package stack

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// Section is the part of the results file that one runner writes. Begin and End
// mark it in the file.
type Section struct{ Begin, End string }

// WriteFile replaces the section, or adds it at the end. The rest of the file stays
// as it is.
func (s Section) WriteFile(path, text string) error {
	old, err := os.ReadFile(path) //nolint:gosec // the path is a command-line flag
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read results: %w", err)
	}
	if err := os.WriteFile(path, []byte(s.replace(string(old), text)), 0o644); err != nil { //nolint:gosec // meant to be read by everyone
		return fmt.Errorf("write results: %w", err)
	}
	return nil
}

func (s Section) replace(file, text string) string {
	text = s.Begin + "\n" + text + s.End
	before, rest, ok := strings.Cut(file, s.Begin)
	_, after, ok2 := strings.Cut(rest, s.End)
	switch {
	case ok && ok2:
		return before + text + after
	case strings.TrimSpace(file) == "":
		return "# Results\n\n" + text + "\n"
	default:
		return strings.TrimRight(file, "\n") + "\n\n" + text + "\n"
	}
}

func output(ctx context.Context, name string, args ...string) string {
	b, err := exec.CommandContext(ctx, name, args...).Output() //nolint:gosec // fixed commands
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Commit names the commit that is checked out, and says if there are changes to it.
func Commit(ctx context.Context) string {
	c := output(ctx, "git", "rev-parse", "--short", "HEAD")
	if c == "" {
		return "unknown"
	}
	if output(ctx, "git", "status", "--porcelain", "--", ".", ":!docs/RESULTS.md") != "" {
		c += " with uncommitted changes"
	}
	return c
}

// Machine describes the machine and its Docker.
func Machine(ctx context.Context) string {
	docker := output(ctx, "docker", "info", "--format", "Docker {{.ServerVersion}} with {{.NCPU}} CPUs and {{.MemTotal}} bytes of memory")
	return fmt.Sprintf("%s/%s, %d CPU threads, %s; %s", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), docker, runtime.Version())
}
