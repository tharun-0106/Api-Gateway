package quota

import (
	"context"
	_ "embed" // for the Lua scripts
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	//go:embed lease_common.lua
	leaseCommon string
	//go:embed lease_acquire.lua
	acquireSource string
	//go:embed lease_report.lua
	reportSource string
	//go:embed lease_release.lua
	releaseLeaseSource string
	//go:embed lease_reclaim.lua
	reclaimSource string

	acquireScript      = redis.NewScript(leaseCommon + acquireSource)
	reportScript       = redis.NewScript(leaseCommon + reportSource)
	releaseLeaseScript = redis.NewScript(leaseCommon + releaseLeaseSource)
	reclaimScript      = redis.NewScript(leaseCommon + reclaimSource)
)

// BatchOptions are the settings for serving requests from leases.
type BatchOptions struct {
	Gateway   string        // identifies this gateway's leases
	Size      int           // most requests in one lease
	LeaseTime time.Duration // until Redis takes back a lease that is not renewed
	Margin    time.Duration // a lease is not used for this long before that

	ReportInterval time.Duration
	IdleRelease    time.Duration // without requests; the lease is then given back
}

type acquireReply struct {
	status    status    // statusOK, statusQuota, statusMissing or statusPeriod
	now       time.Time // Redis time
	granted   int64     // only with statusOK
	taken     int64     // used and leased requests this month, this lease included
	leased    int64     // the part of taken that gateways hold and have not reported
	reclaimed int64     // expired leases closed on the way
}

func leasesKey(customerID string, p Period) string { return "leases:{" + customerID + "}:" + p.Name }
func leasePrefix(customerID string) string         { return "lease:{" + customerID + "}:" }

// acquire asks for a new lease under the given ID. If the reply is lost, the
// lease may exist without anyone using it, until it expires and is reclaimed.
func (s scripts) acquire(ctx context.Context, customerID string, p Period, id string, limit int64, o BatchOptions) (acquireReply, error) {
	v, err := s.runLease(ctx, "acquire", acquireScript, customerID, p,
		id, o.Gateway, p.Name, p.start, p.end, limit, o.Size, o.LeaseTime.Milliseconds(),
		p.end+int64(keepAfterPeriod/time.Second)).Slice()
	if err != nil {
		return acquireReply{}, fmt.Errorf("acquire lease: %w", err)
	}
	if len(v) == 6 {
		st, ok := v[0].(string)
		var n [5]int64
		for i := range n {
			var isInt bool
			n[i], isInt = v[i+1].(int64)
			ok = ok && isInt
		}
		if ok {
			return acquireReply{status(st), time.UnixMilli(n[0]), n[1], n[2], n[3], n[4]}, nil
		}
	}
	return acquireReply{}, fmt.Errorf("acquire lease: unexpected reply %v", v)
}

// report sends the number of requests sent under a lease since it was granted,
// and renews the lease. If held is false the lease is gone and must not be used.
func (s scripts) report(ctx context.Context, customerID string, p Period, id string, total int64, o BatchOptions) (taken int64, held bool, err error) {
	v, err := s.runLease(ctx, "report", reportScript, customerID, p, id, o.Gateway, total, o.LeaseTime.Milliseconds()).Int64Slice()
	return leaseReply("report lease", v, err)
}

// releaseLease is a final report that also gives back the rest of the lease.
func (s scripts) releaseLease(ctx context.Context, customerID string, p Period, id string, total int64, o BatchOptions) (taken int64, held bool, err error) {
	v, err := s.runLease(ctx, "release", releaseLeaseScript, customerID, p, id, o.Gateway, total).Int64Slice()
	return leaseReply("release lease", v, err)
}

// reclaim closes a customer's expired leases and returns how many there were.
func (s scripts) reclaim(ctx context.Context, customerID string, p Period) (int64, error) {
	n, err := s.runLease(ctx, "reclaim", reclaimScript, customerID, p).Int64()
	if err != nil {
		return 0, fmt.Errorf("reclaim leases: %w", err)
	}
	return n, nil
}

// Reclaim closes a customer's expired leases in the period and returns how many
// there were. Gateways do this themselves when they need quota; it is for tools
// that look at Redis after every gateway has stopped.
func Reclaim(ctx context.Context, rdb *redis.Client, customerID string, p Period, timeout time.Duration) (int64, error) {
	return scripts{rdb: rdb, timeout: timeout}.reclaim(ctx, customerID, p)
}

func (s scripts) runLease(ctx context.Context, name string, script *redis.Script, customerID string, p Period, args ...any) *redis.Cmd {
	ctx, cancel := s.callContext(ctx)
	defer cancel()
	cmd := script.Run(ctx, s.rdb, []string{quotaKey(customerID, p), leasesKey(customerID, p)},
		append([]any{leasePrefix(customerID)}, args...)...)
	s.observe(name, cmd.Err())
	return cmd
}

func leaseReply(what string, v []int64, err error) (int64, bool, error) {
	if err == nil && len(v) != 2 {
		err = fmt.Errorf("unexpected reply %v", v)
	}
	if err != nil {
		return 0, false, fmt.Errorf("%s: %w", what, err)
	}
	return v[1], v[0] == 1, nil
}
