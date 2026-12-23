package chaos

import "fmt"

// Check is one thing that must hold in every run.
type Check string

const (
	CheckBilling    Check = "billing error within its bound"
	CheckOverLimit  Check = "requests over the limit within their bound"
	CheckGrant      Check = "nothing granted at or above the limit"
	CheckLeased     Check = "leased quota matches the live leases"
	CheckStaleLease Check = "no request served from a lost lease"
	CheckLeftOver   Check = "no leases left at the end"
	CheckDelivery   Check = "no request delivered twice"
	// CheckReplay is about the runner: its copy of Redis's state must be right.
	CheckReplay Check = "the replay matches Redis"
)

// Checks lists every check in the order they are reported.
var Checks = []Check{
	CheckBilling, CheckOverLimit, CheckGrant, CheckLeased, CheckStaleLease, CheckLeftOver, CheckDelivery, CheckReplay,
}

// Violations holds how often each check failed, and the first time in words.
type Violations struct {
	Count map[Check]int
	First map[Check]string
}

func (v *Violations) add(c Check, format string, args ...any) {
	v.addN(c, 1, fmt.Sprintf(format, args...))
}

func (v *Violations) addN(c Check, n int, first string) {
	if v.Count == nil {
		v.Count, v.First = map[Check]int{}, map[Check]string{}
	}
	if v.Count[c] == 0 {
		v.First[c] = first
	}
	v.Count[c] += n
}

func (v *Violations) merge(o Violations) {
	for c, n := range o.Count {
		v.addN(c, n, o.First[c])
	}
}
