package bench

import "api-gateway/internal/stack"

// row is a setup as it appears in a table.
type row struct{ label, setup string }

// table compares some setups.
type table struct {
	title string
	about string // Markdown
	rows  []row
	cols  []column
}

var both = []Kind{Busy, Fixed}

// The setups that are measured. The settings that a name does not mention are the
// defaults.
var setups = []setup{
	{name: "simple", settings: stack.Settings{Mode: "simple"}, loads: both},
	{name: "batch", settings: stack.Settings{Mode: "batch"}, loads: both},
}

var tables = []table{
	{
		title: "Quota modes",
		about: "Batch mode has its default settings: batches of 50, reported every second.",
		rows:  []row{{"simple", "simple"}, {"batch", "batch"}},
		cols:  allColumns,
	},
}
