package chaos

import (
	"maps"
	"slices"
	"testing"
)

// Docker can hand connections of the previous run to the gateways of this one.
func TestOtherRunsAreIgnored(t *testing.T) {
	r := &run{name: "NEW"}
	got := map[string]int{}
	r.addOwn(got, map[string]int{"NEW-0-1-2": 1, "OLD-0-1-2": 1})
	r.addOwn(got, map[string]int{"NEW-0-1-2": 1, "NEW-2-0-0": 1})
	// Arriving twice still shows, even at two backends.
	if want := map[string]int{"NEW-0-1-2": 2, "NEW-2-0-0": 1}; !maps.Equal(got, want) {
		t.Errorf("requests: got %v, want %v", got, want)
	}

	leases := ownLeases([]string{"lease:{old}:S1", "lease:{a}:S2", "lease:{b}:S2"}, []Customer{{ID: "a"}, {ID: "b"}})
	if want := []string{"lease:{a}:S2", "lease:{b}:S2"}; !slices.Equal(leases, want) {
		t.Errorf("leases: got %v, want %v", leases, want)
	}
}
