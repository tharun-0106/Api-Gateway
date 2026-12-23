package chaos

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	testQuota = "quota:{acme}:2027-01"
	leaseA    = "lease:{acme}:AAA"
	leaseB    = "lease:{acme}:BBB"
)

// monitored builds a stream from commands. A command that starts with a space
// was run by the script above it.
func monitored(cmds ...string) Stream {
	s := Stream{First: newState(), FirstMark: "start"}
	for i, c := range append([]string{"eval snapshot 0 start"}, cmds...) {
		source := "127.0.0.1:4000"
		if strings.HasPrefix(c, " ") {
			source = "lua"
		}
		text := fmt.Sprintf("1798032744.%06d [0 %s]", i, source)
		for a := range strings.FieldsSeq(c) {
			text += fmt.Sprintf(" %q", a)
		}
		s.Lines = append(s.Lines, Line{At: time.Duration(i) * time.Second, Text: text})
	}
	return s
}

func grant(lease, gateway string, n, limit int) []string {
	return []string{
		"evalsha acquire 2 " + testQuota + " leases " + "prefix " + strings.TrimPrefix(lease, "lease:{acme}:") + " " + gateway,
		fmt.Sprintf(" HSET %s gateway %s period 2027-01 gen g granted %d reported 0 expires_at 99", lease, gateway, n),
		fmt.Sprintf(" HSET %s limit %d", testQuota, limit),
		fmt.Sprintf(" HINCRBY %s leased %d", testQuota, n),
	}
}

func TestReplay(t *testing.T) {
	reclaimA := []string{
		"evalsha reclaim 2 " + testQuota + " leases prefix",
		" DEL " + leaseA,
		" HINCRBY " + testQuota + " leased -35",
	}
	reportA := []string{
		"evalsha report 2 " + testQuota + " leases prefix AAA gw1 15",
		" HINCRBY " + testQuota + " used 15",
		" HINCRBY " + testQuota + " leased -15",
		" HINCRBY " + leaseA + " reported 15",
	}
	reserve := []string{
		"evalsha reserve 2 " + testQuota + " rate:{acme} 1 2 100 60",
		" SET rate:{acme} 5 PX 100",
		" HINCRBY " + testQuota + " used 1",
		" HSET " + testQuota + " limit 100",
	}
	restore := func(used int) []string {
		return []string{"evalsha restore 1 " + testQuota, fmt.Sprintf(" HINCRBY %s used %d", testQuota, used)}
	}
	join := func(parts ...[]string) (all []string) {
		for _, p := range parts {
			all = append(all, p...)
		}
		return append(all, "ping") // ends the last script
	}

	for _, tc := range []struct {
		name string
		cmds []string
		want map[Check]int
	}{
		{"normal life of a lease", join(grant(leaseA, "gw1", 50, 100), reportA, reclaimA), nil},
		{"last request", join(restore(99), reserve), nil},
		{"last lease", join(restore(99), grant(leaseA, "gw1", 1, 100)), nil},
		{"lease at the limit", join(restore(100), grant(leaseA, "gw1", 1, 100)), map[Check]int{CheckGrant: 1}},
		{"lease past the limit", join(restore(99), grant(leaseA, "gw1", 2, 100)), map[Check]int{CheckGrant: 1}},
		{"request at the limit", join(restore(100), reserve), map[Check]int{CheckGrant: 1}},
		{"reclaimed twice", join(grant(leaseA, "gw1", 50, 100), reportA, reclaimA, reclaimA), map[Check]int{CheckLeased: 1}},
		{"reclaimed but not deleted", join(grant(leaseA, "gw1", 50, 100), reportA, []string{reclaimA[0], reclaimA[2]}), map[Check]int{CheckLeased: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Replay(monitored(tc.cmds...))
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(r.Violations.Count) != fmt.Sprint(tc.want) {
				t.Fatalf("got %+v, want %v", r.Violations, tc.want)
			}
		})
	}
}

func TestReplayFollowsLeases(t *testing.T) {
	cmds := append(grant(leaseA, "gw1", 50, 100), grant(leaseB, "gw2", 10, 100)...)
	cmds = append(cmds,
		"evalsha release 2 "+testQuota+" leases prefix BBB gw2 4",
		" HINCRBY "+testQuota+" used 4", " HINCRBY "+testQuota+" leased -4", " HINCRBY "+leaseB+" reported 4",
		" DEL "+leaseB, " HINCRBY "+testQuota+" leased -6",
		"evalsha reclaim 2 "+testQuota+" leases prefix", " DEL "+leaseA, " HINCRBY "+testQuota+" leased -50",
	)
	s := monitored(cmds...)
	r, err := Replay(s)
	if err != nil {
		t.Fatal(err)
	}
	if a := r.Leases[leaseA]; !a.Reclaimed || a.Granted != 50 || a.Reported != 0 || a.Gateway != "gw1" || a.GrantedAt == 0 || a.ReclaimedAt == 0 {
		t.Errorf("expired lease: %+v", a)
	}
	if b := r.Leases[leaseB]; b.Reclaimed || b.Reported != 4 {
		t.Errorf("released lease: %+v", b)
	}
	if q := r.End.Quotas[testQuota]; q.Used != 4 || q.Leased != 0 || q.Limit != 100 {
		t.Errorf("quota at the end: %+v", q)
	}
}

func TestReplayStartsAtTheFirstSnapshot(t *testing.T) {
	early := monitored(grant(leaseA, "gw1", 50, 100)...)
	late := monitored("evalsha report 2 "+testQuota, " HINCRBY "+testQuota+" used 5", " HINCRBY "+testQuota+" leased -5",
		" HINCRBY "+leaseA+" reported 5", "eval snapshot 0 second")
	first := newState()
	first.Quotas[testQuota] = Quota{Leased: 50, Limit: 100}
	first.Leases[leaseA] = Lease{Gateway: "gw1", Period: "2027-01", Granted: 50}
	second := newState()
	second.Quotas[testQuota] = Quota{Used: 5, Leased: 45, Limit: 100}
	second.Leases[leaseA] = Lease{Gateway: "gw1", Period: "2027-01", Granted: 50, Reported: 5}

	s := Stream{First: first, FirstMark: "start", Later: map[string]State{"second": second}}
	s.Lines = append(append(s.Lines, early.Lines[1:]...), late.Lines...) // granted before the snapshot
	r, err := Replay(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Violations.Count) != 0 || r.Unwatched != 1 || r.Granted != 0 {
		t.Fatalf("got %+v", r)
	}

	second.Quotas[testQuota] = Quota{Used: 6, Leased: 45, Limit: 100}
	if r, err = Replay(s); err != nil || r.Violations.Count[CheckReplay] != 1 {
		t.Fatalf("a wrong replay was not noticed: %+v, %v", r, err)
	}
}

func TestParseLine(t *testing.T) {
	cmd, inScript, err := parseLine(`1798032744.524040 [0 lua] "SET" "a \"b\" \\ \n\x00" ""`)
	if err != nil || !inScript || len(cmd) != 3 || cmd[1] != "a \"b\" \\ \n\x00" || cmd[2] != "" {
		t.Fatalf("got %q, %v, %v", cmd, inScript, err)
	}
	for _, bad := range []string{"", "OK", `1.0 [0 lua] "SET`} {
		if _, _, err := parseLine(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
