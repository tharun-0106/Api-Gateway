package chaos

import "api-gateway/internal/stack"

// Broken is a gateway with a mistake put in on purpose. If the checks do not
// notice it, they prove nothing about the real one.
type Broken struct {
	stack.Variant
	What string
	Mode string
	Kind Kind  // of run that should expose it
	By   Check // the check that is meant to notice
}

// BrokenGateways are the mistakes that the crash tests have to notice.
var BrokenGateways = []Broken{
	{
		What: "Sends increments to Postgres instead of cumulative totals",
		Mode: "simple", Kind: Clean, By: CheckBilling,
		Variant: stack.Variant{Name: "increments", Edits: []stack.Edit{
			{
				File: "internal/usage/usage.go",
				Old:  "Period: k.period, Used: c.total}",
				New:  "Period: k.period, Used: c.total - c.written}",
			},
			{
				File: "internal/usage/usage.go",
				Old:  "\t\ttotal = c.total\n",
				New:  "\t\ttotal = c.total - c.written\n",
			},
			{
				File: "internal/usage/usage.go",
				Old:  "c.written = max(c.written, t.Used)",
				New:  "c.written += t.Used",
			},
			{
				File: "internal/store/usage.go",
				Old:  "used = GREATEST(usage_counters.used, EXCLUDED.used)",
				New:  "used = usage_counters.used + EXCLUDED.used",
			},
		}},
	},
	{
		What: "Ignores the local deadline of a lease",
		Mode: "batch", Kind: Crash, By: CheckStaleLease,
		Variant: stack.Variant{Name: "deadline", Edits: []stack.Edit{{
			File: "internal/quota/leases.go",
			Old:  "le.reserved < le.granted && now.Before(le.deadline) && now.Before(le.monthEnd)",
			New:  "le.reserved < le.granted && now.Before(le.monthEnd)",
		}}},
	},
	{
		What: "Reclaims an expired lease without deleting it",
		Mode: "batch", Kind: Crash, By: CheckLeased,
		Variant: stack.Variant{Name: "reclaim", Edits: []stack.Edit{{
			File: "internal/quota/lease_common.lua",
			Old:  "close(id, l[1], tonumber(l[2] or 0) - tonumber(l[3] or 0))",
			New:  "redis.call('HINCRBY', quotaKey, 'leased', tonumber(l[3] or 0) - tonumber(l[2] or 0))",
		}}},
	},
}
