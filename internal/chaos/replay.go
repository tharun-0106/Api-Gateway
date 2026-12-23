package chaos

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Line is one line of Redis's MONITOR output and when it arrived.
type Line struct {
	At   time.Duration
	Text string
}

// Stream is what MONITOR showed between two restarts of Redis.
type Stream struct {
	// First is the state when the snapshot with FirstMark was taken. Lines before
	// that one are already part of it.
	First     State
	FirstMark string
	Lines     []Line
	Later     map[string]State // further snapshots by mark, to check the replay itself
}

// State is the quota state in Redis, by key.
type State struct {
	Quotas map[string]Quota
	Leases map[string]Lease
}

// Quota is one customer's month.
type Quota struct{ Used, Leased, Limit int64 }

// Lease is quota held by a gateway.
type Lease struct {
	Gateway           string
	Period            string
	Granted, Reported int64
}

func newState() State { return State{Quotas: map[string]Quota{}, Leases: map[string]Lease{}} }

func (s State) clone() State {
	return State{Quotas: maps.Clone(s.Quotas), Leases: maps.Clone(s.Leases)}
}

// customerOf returns the part of a key in braces.
func customerOf(key string) string {
	_, rest, _ := strings.Cut(key, "{")
	id, _, _ := strings.Cut(rest, "}")
	return id
}

func quotaKeyOf(customer, period string) string { return "quota:{" + customer + "}:" + period }

// setHash stores the fields and values of a quota or lease hash.
func (s State) setHash(key string, fields []string) error {
	for i := 0; i+1 < len(fields); i += 2 {
		name, value := fields[i], fields[i+1]
		number := func(to *int64) error {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return fmt.Errorf("%s of %s: %w", name, key, err)
			}
			*to = n
			return nil
		}
		var err error
		switch {
		case strings.HasPrefix(key, "quota:"):
			q := s.Quotas[key]
			switch name {
			case "used":
				err = number(&q.Used)
			case "leased":
				err = number(&q.Leased)
			case "limit":
				err = number(&q.Limit)
			}
			s.Quotas[key] = q
		case strings.HasPrefix(key, "lease:"):
			l := s.Leases[key]
			switch name {
			case "gateway":
				l.Gateway = value
			case "period":
				l.Period = value
			case "granted":
				err = number(&l.Granted)
			case "reported":
				err = number(&l.Reported)
			}
			s.Leases[key] = l
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// add applies HINCRBY.
func (s State) add(key, field string, n int64) {
	switch {
	case strings.HasPrefix(key, "quota:"):
		q := s.Quotas[key]
		switch field {
		case "used":
			q.Used += n
		case "leased":
			q.Leased += n
		}
		s.Quotas[key] = q
	case strings.HasPrefix(key, "lease:"):
		l := s.Leases[key]
		if field == "reported" {
			l.Reported += n
		}
		s.Leases[key] = l
	}
}

// LeaseHistory is what happened to one lease.
type LeaseHistory struct {
	Customer string
	Lease
	GrantedAt time.Duration // 0 if it existed before the stream began
	// Reclaimed is set if the lease expired, and Redis took it back at ReclaimedAt.
	Reclaimed   bool
	ReclaimedAt time.Duration
}

// Replayed is what the writes in a stream amount to.
type Replayed struct {
	End        State
	LastLine   time.Duration            // when Redis last ran a command, as far as the runner saw
	Leases     map[string]*LeaseHistory // by key
	Granted    int                      // leases seen being granted
	Unwatched  int                      // leases granted before the first snapshot
	Violations Violations
}

// Replay carries out the writes that Redis reported on a copy of its state, and
// checks after each script that the rules for quota held. It knows nothing about
// how the scripts decide, so a mistake in them shows up here.
func Replay(s Stream) (*Replayed, error) {
	r := &Replayed{End: s.First.clone(), Leases: map[string]*LeaseHistory{}, Unwatched: len(s.First.Leases)}
	for key, l := range s.First.Leases {
		r.Leases[key] = &LeaseHistory{Customer: customerOf(key), Lease: l}
	}
	started := false
	var cur *script
	for _, line := range s.Lines {
		r.LastLine = line.At
		cmd, inScript, err := parseLine(line.Text)
		if err != nil {
			return nil, err
		}
		if len(cmd) == 0 {
			continue
		}
		if !inScript {
			if cur != nil {
				r.finish(cur)
			}
			cur = nil
			mark := cmd[len(cmd)-1]
			if !started {
				started = mark == s.FirstMark
				continue
			}
			if want, ok := s.Later[mark]; ok {
				r.compare(mark, want)
			}
			cur = &script{args: cmd, at: line.At}
			continue
		}
		if started && cur != nil {
			if err := r.apply(cur, cmd); err != nil {
				return nil, err
			}
		}
	}
	// The last script may be cut short by a crash, so its result is not checked.
	return r, nil
}

// script is one script being replayed.
type script struct {
	args    []string // the command that ran it
	at      time.Duration
	quota   string // quota key that it changed
	leaseID string // key of the lease it granted
	reserve bool   // it took one request, which simple mode does
}

func (r *Replayed) apply(c *script, cmd []string) error {
	name, args := strings.ToUpper(cmd[0]), cmd[1:]
	if len(args) == 0 {
		return nil
	}
	key := args[0]
	switch name {
	case "HSET":
		if err := r.End.setHash(key, args[1:]); err != nil {
			return err
		}
		if strings.HasPrefix(key, "lease:") && r.Leases[key] == nil {
			c.leaseID = key
			r.Leases[key] = &LeaseHistory{Customer: customerOf(key), GrantedAt: c.at}
			r.Granted++
		}
	case "HINCRBY":
		n, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil {
			return fmt.Errorf("replay %v: %w", cmd, err)
		}
		r.End.add(key, args[1], n)
	case "SET":
		c.reserve = c.reserve || strings.HasPrefix(key, "rate:")
	case "DEL":
		l, known := r.End.Leases[key]
		if !known {
			return nil
		}
		h := r.Leases[key]
		h.Lease = l
		// A release names the lease it ends. Any other script that deletes one
		// found it expired.
		if !c.names(key) {
			h.Reclaimed, h.ReclaimedAt = true, c.at
		}
		delete(r.End.Leases, key)
	}
	if strings.HasPrefix(key, "quota:") {
		c.quota = key
	}
	if l, ok := r.End.Leases[key]; ok {
		r.Leases[key].Lease = l
	}
	return nil
}

// names tells whether the lease's ID was passed to the script.
func (c *script) names(leaseKey string) bool {
	id := leaseKey[strings.LastIndexByte(leaseKey, ':')+1:]
	return slices.Contains(c.args, id)
}

// finish checks the state after a script.
func (r *Replayed) finish(c *script) {
	if c.quota == "" {
		return
	}
	q := r.End.Quotas[c.quota]
	customer := customerOf(c.quota)
	if c.leaseID != "" {
		granted := r.End.Leases[c.leaseID].Granted
		if before := q.Used + q.Leased - granted; before >= q.Limit || before+granted > q.Limit {
			r.Violations.add(CheckGrant, "customer %s: %d granted with %d of %d taken", customer, granted, before, q.Limit)
		}
	}
	if c.reserve && q.Used > q.Limit {
		r.Violations.add(CheckGrant, "customer %s: a request was reserved at %d of %d", customer, q.Used-1, q.Limit)
	}
	var unreported int64
	for key, l := range r.End.Leases {
		if quotaKeyOf(customerOf(key), l.Period) == c.quota {
			unreported += l.Granted - l.Reported
		}
	}
	if unreported != q.Leased {
		r.Violations.add(CheckLeased, "customer %s: leased is %d, but live leases hold %d", customer, q.Leased, unreported)
	}
}

// compare checks the replay against what Redis really held.
func (r *Replayed) compare(mark string, want State) {
	same := maps.Equal(r.End.Quotas, want.Quotas) && maps.Equal(r.End.Leases, want.Leases)
	if !same {
		r.Violations.add(CheckReplay, "at %s the replay has %+v, but Redis had %+v", mark, r.End, want)
	}
}

// parseLine splits a line such as
//
//	1798032744.524040 [0 lua] "HINCRBY" "quota:{x}:2027-01" "leased" "50"
//
// into the command, and whether a script ran it.
func parseLine(line string) (cmd []string, inScript bool, err error) {
	_, rest, ok := strings.Cut(line, " [")
	source, quoted, ok2 := strings.Cut(rest, "] ")
	if !ok || !ok2 {
		return nil, false, fmt.Errorf("unexpected MONITOR line %.200q", line)
	}
	for quoted != "" {
		q, err := strconv.QuotedPrefix(quoted)
		if err != nil {
			return nil, false, fmt.Errorf("unexpected MONITOR line %.200q: %w", line, err)
		}
		arg, err := strconv.Unquote(q)
		if err != nil {
			return nil, false, fmt.Errorf("unexpected MONITOR line %.200q: %w", line, err)
		}
		cmd = append(cmd, arg)
		quoted = strings.TrimPrefix(quoted[len(q):], " ")
	}
	return cmd, strings.HasSuffix(source, " lua"), nil
}
