package chaos

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The crash tests are only run now and then, so this notices at once when the code
// that a broken gateway changes has moved on.
func TestBrokenGatewaysStillBuild(t *testing.T) {
	for _, b := range BrokenGateways {
		t.Run(b.Name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := b.build(t.Context(), "../..", dir, "", filepath.Join(dir, "gateway.exe")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEditMustMatchOnce(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("one two two"), 0o600); err != nil {
		t.Fatal(err)
	}
	for old, ok := range map[string]bool{"one": true, "two": false, "three": false} {
		_, err := Broken{Name: "x", edits: []edit{{"a.go", old, "new"}}}.overlay(root, t.TempDir())
		if (err == nil) != ok || err != nil && !strings.Contains(err.Error(), old) {
			t.Errorf("replacing %q: %v", old, err)
		}
	}
}
