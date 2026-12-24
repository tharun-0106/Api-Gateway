package bench

import (
	"time"

	"api-gateway/internal/stack"
)

// row is a setup as it appears in a table.
type row struct{ label, setup string }

// table compares some setups.
type table struct {
	title string
	about string // Markdown
	// delayed means that about has a place for how long a round trip to Redis took.
	delayed bool
	rows    []row
	cols    []column
}

var (
	both      = []Kind{Busy, Fixed}
	onlyFixed = []Kind{Fixed}
)

// far is added to Redis's replies to see what a Redis on another machine would mean.
const far = 2 * time.Millisecond

// The setups that are measured. The settings that a name does not mention are the
// defaults.
var setups = []setup{
	{name: "simple", settings: stack.Settings{Mode: "simple"}, loads: both},
	{name: "batch", settings: stack.Settings{Mode: "batch"}, loads: both},
	{name: "size 10", settings: stack.Settings{Mode: "batch", BatchSize: 10}, loads: both},
	{name: "size 200", settings: stack.Settings{Mode: "batch", BatchSize: 200}, loads: both},
	{name: "every 0.2 s", settings: stack.Settings{Mode: "batch", ReportInterval: 200 * time.Millisecond}, loads: both},
	{name: "every 5 s", settings: stack.Settings{Mode: "batch", ReportInterval: 5 * time.Second}, loads: both},

	{name: "simple, far", settings: stack.Settings{Mode: "simple", RedisDelay: far}, loads: both},
	{name: "batch, far", settings: stack.Settings{Mode: "batch", RedisDelay: far}, loads: both},
	{name: "size 10, far", settings: stack.Settings{Mode: "batch", BatchSize: 10, RedisDelay: far}, loads: onlyFixed},
	{name: "size 200, far", settings: stack.Settings{Mode: "batch", BatchSize: 200, RedisDelay: far}, loads: onlyFixed},
	{name: "every 0.2 s, far", settings: stack.Settings{Mode: "batch", ReportInterval: 200 * time.Millisecond, RedisDelay: far}, loads: onlyFixed},
	{name: "every 5 s, far", settings: stack.Settings{Mode: "batch", ReportInterval: 5 * time.Second, RedisDelay: far}, loads: onlyFixed},

	{name: "simple, many", settings: stack.Settings{Mode: "simple"}, loads: onlyFixed, many: true},
	{name: "batch, many", settings: stack.Settings{Mode: "batch"}, loads: onlyFixed, many: true},

	{name: "by address", settings: stack.Settings{Mode: "simple"}, loads: both, byAddress: true},
	{name: "keep-alives", settings: stack.Settings{Mode: "simple"}, loads: both, change: &keepAlives},
	{name: "direct", settings: stack.Settings{Mode: "simple"}, loads: both, direct: true},
}

// keepAlives is a gateway that keeps its connections to backends open. It may deliver
// a request twice, so this exists only to be measured.
var keepAlives = stack.Variant{Name: "keep-alives", Edits: []stack.Edit{{
	File: "internal/proxy/proxy.go",
	Old:  "DisableKeepAlives:      true,",
	New:  "MaxIdleConnsPerHost:    1024,",
}}}

// The batch settings that are compared. Each differs from the default in one thing.
var batchLabels = []row{
	{"batches of 10, every 1 s", "size 10"},
	{"batches of 50, every 1 s (default)", "batch"},
	{"batches of 200, every 1 s", "size 200"},
	{"batches of 50, every 0.2 s", "every 0.2 s"},
	{"batches of 50, every 5 s", "every 5 s"},
}

// farAway returns the same rows for the setups with a delayed Redis.
func farAway(rows []row) []row {
	var out []row
	for _, r := range rows {
		out = append(out, row{r.label, r.setup + ", far"})
	}
	return out
}

var tables = []table{
	{
		title: "Quota modes",
		about: "Batch mode has its default settings: batches of 50, reported every second.",
		rows:  []row{{"simple", "simple"}, {"batch", "batch"}},
		cols:  allColumns,
	},
	{
		title: "Quota modes, with a Redis that is further away",
		about: "**Added delay:** a proxy between the gateways and Redis holds back every reply for 2 ms, as\n" +
			"if Redis were on another machine. A round trip then took %s ms (lowest and highest median of 101).",
		delayed: true,
		rows:    farAway([]row{{"simple", "simple"}, {"batch", "batch"}}),
		cols:    allColumns,
	},
	{
		title: "Batch settings",
		about: "How many requests a gateway borrows at once, and how often it reports what it used.",
		rows:  batchLabels,
		cols:  allColumns,
	},
	{
		title: "Batch settings, with a Redis that is further away",
		about: "**Added delay:** 2 ms, as above.",
		rows:  farAway(batchLabels),
		cols:  []column{p50, p99, calls},
	},
	{
		title: "Many quiet customers",
		about: "The same traffic from more customers, so that each of them sends less. Every gateway holds a\n" +
			"lease for each active customer and reports it every second, whether or not it was used. With\n" +
			"1000 customers the warm-up is at least 15 s, because a customer's first request costs more.",
		rows: []row{
			{"simple, 30 customers", "simple"},
			{"batch, 30 customers", "batch"},
			{"simple, 1000 customers", "simple, many"},
			{"batch, 1000 customers", "batch, many"},
		},
		cols: []column{p50, p99, calls},
	},
	{
		title: "Connections to backends",
		about: "The gateway opens a new connection for every request, because Go would otherwise send some\n" +
			"requests a second time by itself. This is what that costs, in simple mode. The gateways reach\n" +
			"the backends by name, so each connection also needs a DNS lookup, which Docker answers. The last\n" +
			"row sends the load to the backends without a gateway, over connections that stay open: it shows\n" +
			"what the load generator and the machine can do.",
		rows: []row{
			{"as it is", "simple"},
			{"backends by IP address, so no DNS lookup", "by address"},
			{"keep-alives on (unsafe, not an option)", "keep-alives"},
			{"no gateway", "direct"},
		},
		cols: []column{busyRate, p50, p99, gatewayCPU},
	},
}
