//go:build runtime && linux

package integration

// knownBugs are the cells that fail today, each with why. A fix removes its
// entry: a listed cell that passes fails the suite. Nothing is listed that was
// not seen to fail for that reason.

import (
	"slices"
	"strings"
)

type knownBug struct {
	ticket  string // HUTCH-n, or "unfiled: …" until there is one
	backend string // empty means both
	cells   string // one a line, in full; "@made,wake" is that cell at each
}

var knownBugs = []knownBug{
	{ticket: "HUTCH-296", cells: `
		refusals/snapshot-number-fork
		refusals/snapshot-number-restore`},
	{ticket: "HUTCH-326", cells: `
		crash/create/setting-up
		crash/publish/renamed`},
	{ticket: "HUTCH-382", cells: `
		random/kill/create-left`},
	{ticket: "HUTCH-393", cells: `
		random/power/record
		random/power/snapshot`},
	{ticket: "HUTCH-395", cells: `
		random/version-left
		random/bucket/left`},
	{ticket: "HUTCH-396", cells: `
		random/kill/publish-left`},
	{ticket: "HUTCH-407", cells: `
		random/lock-left`},
	{ticket: "HUTCH-407", backend: "firecracker", cells: `
		random/jail-left`},
	{ticket: "HUTCH-409", cells: `
		random/template-failed`},
	{ticket: "HUTCH-410", backend: "gvisor", cells: `
		random/save-left
		random/save-paused`},
}

// expand is the cells a line names: one, or one a phase after its @.
func expand(cells string) []string {
	var out []string
	for _, line := range strings.Fields(cells) {
		name, phases, found := strings.Cut(line, "@")
		if !found {
			out = append(out, line)
			continue
		}
		for phase := range strings.SplitSeq(phases, ",") {
			out = append(out, name+"@"+phase)
		}
	}
	return out
}

func listedCells(backend string) []string {
	var out []string
	for _, b := range knownBugs {
		if b.backend == "" || b.backend == backend {
			out = append(out, expand(b.cells)...)
		}
	}
	return out
}

func ticketFor(cell, backend string) string {
	for _, b := range knownBugs {
		if (b.backend == "" || b.backend == backend) && slices.Contains(expand(b.cells), cell) {
			return b.ticket
		}
	}
	return ""
}
