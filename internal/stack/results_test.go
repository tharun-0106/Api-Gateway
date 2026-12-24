package stack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileReplacesOnlyItsSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "RESULTS.md")
	section := Section{Begin: "<!-- begin -->", End: "<!-- end -->"}
	write := func(command string) string {
		t.Helper()
		if err := section.WriteFile(path, command+"\n"); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	first := write("first command")
	if !strings.HasPrefix(first, "# Results\n") || !strings.Contains(first, "first command") {
		t.Fatalf("new file:\n%s", first)
	}
	if err := os.WriteFile(path, []byte("before\n"+first+"\nafter\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := write("second command")
	if strings.Contains(second, "first command") || strings.Count(second, section.Begin) != 1 ||
		!strings.HasPrefix(second, "before\n") || !strings.HasSuffix(second, "\nafter\n") {
		t.Fatalf("replaced file:\n%s", second)
	}
}
