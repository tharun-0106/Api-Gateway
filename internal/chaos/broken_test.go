package chaos

import (
	"path/filepath"
	"testing"
)

// The crash tests are only run now and then, so this notices at once when the code
// that a broken gateway changes has moved on.
func TestBrokenGatewaysStillBuild(t *testing.T) {
	for _, b := range BrokenGateways {
		t.Run(b.Name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := b.Build(t.Context(), "../..", dir, "", filepath.Join(dir, "gateway.exe")); err != nil {
				t.Fatal(err)
			}
		})
	}
}
