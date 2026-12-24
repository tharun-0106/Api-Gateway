package stack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditMustMatchOnce(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("one two two"), 0o600); err != nil {
		t.Fatal(err)
	}
	for old, ok := range map[string]bool{"one": true, "two": false, "three": false} {
		_, err := Variant{Name: "x", Edits: []Edit{{"a.go", old, "new"}}}.overlay(root, t.TempDir())
		if (err == nil) != ok || err != nil && !strings.Contains(err.Error(), old) {
			t.Errorf("replacing %q: %v", old, err)
		}
	}
}
