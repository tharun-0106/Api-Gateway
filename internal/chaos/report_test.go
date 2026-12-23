package chaos

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReportReplacesOnlyItsSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "RESULTS.md")
	write := func(command string) string {
		t.Helper()
		if err := (&Report{Command: command}).WriteFile(path); err != nil {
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
	if strings.Contains(second, "first command") || strings.Count(second, sectionBegin) != 1 ||
		!strings.HasPrefix(second, "before\n") || !strings.HasSuffix(second, "\nafter\n") {
		t.Fatalf("replaced file:\n%s", second)
	}
}

func TestReportFails(t *testing.T) {
	bad := &Result{}
	bad.Violations.add(CheckBilling, "off by one")
	for _, tc := range []struct {
		name string
		r    Report
		want bool
	}{
		{"nothing wrong", Report{Results: []*Result{{}}, Broken: []Caught{{Broken{By: CheckBilling}, []*Result{{}, bad}}}}, false},
		{"a check failed", Report{Results: []*Result{{}, bad}}, true},
		{"a run is missing", Report{Incomplete: []string{"batch crash, seed 4"}}, true},
		{"a run was repeated", Report{Repeated: []string{"batch crash, seed 4"}}, false},
		{"a mistake went unnoticed", Report{Broken: []Caught{{Broken{By: CheckBilling}, []*Result{{}}}}}, true},
		{"noticed by the wrong check", Report{Broken: []Caught{{Broken{By: CheckLeftOver}, []*Result{bad}}}}, true},
	} {
		if got := tc.r.Failed(); got != tc.want {
			t.Errorf("%s: Failed is %v", tc.name, got)
		}
		if !strings.Contains(tc.r.Markdown(), "off by one") && len(tc.r.Results) == 2 {
			t.Errorf("%s: the report does not say what failed", tc.name)
		}
	}
}
