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
	{ticket: "HUTCH-295", cells: `
		machines/template/v1/secret@move,restore
		contract/cloud/cli/secret@made,wake,restart,cold,resize
		contract/cloud/mcp/secret@made,wake,restart,cold,resize
		contract/template/cli/secret@made,wake,restart,cold,resize
		contract/template/mcp/secret@made,wake,restart,cold,resize
		contract/template/schedule/secret@made,wake,restart,cold,resize
		contract/template/v1/secret@made,wake,restart,cold,resize
		contract/work/cli/secret@made,wake,restart,cold,resize
		contract/work/mcp/secret@made,wake,restart,cold,resize
		contract/work/v1/secret@made,wake,restart,cold,resize`},
	{ticket: "HUTCH-296", cells: `
		refusals/snapshot-number-fork
		refusals/snapshot-number-restore`},
	{ticket: "HUTCH-310", cells: `
		git/changed-file
		git/deleted-base
		git/failing-hook
		git/merge-in-progress
		git/renamed-default
		git/replaced-branch`},
	{ticket: "HUTCH-314", cells: `
		refusals/removed-secret`},
	{ticket: "unfiled: --from-box drops its source's limits", cells: `
		contract/work/cli/inbound@made,wake,restart,cold,resize
		contract/work/cli/network@made,wake,restart,cold,resize
		contract/work/mcp/inbound@made,wake,restart,cold,resize
		contract/work/mcp/network@made,wake,restart,cold,resize
		contract/work/v1/inbound@made,wake,restart,cold,resize
		contract/work/v1/network@made,wake,restart,cold,resize`},
	{ticket: "HUTCH-319", cells: `
		refusals/fork-size`},
	{ticket: "unfiled: a box whose network blocks its repository can't be made from a template", cells: `
		requested/allowlist-asks-deny/template/cli/create
		requested/allowlist-asks-deny/template/mcp/create
		requested/allowlist-asks-deny/template/v1/create
		requested/deny-asks-allowlist/template/cli/create
		requested/deny-asks-allowlist/template/mcp/create
		requested/deny-asks-allowlist/template/v1/create
		user/template/cli/create
		user/template/mcp/create
		user/template/v1/create`},
	{ticket: "HUTCH-321", cells: `
		build/build-deny`},
	{ticket: "HUTCH-322", cells: `
		build/agents`},
	{ticket: "HUTCH-326", cells: `
		crash/copy/dir-made
		crash/copy/not-recorded
		crash/create/dir-made
		crash/delete/folder-going
		crash/create/not-recorded
		crash/create/setting-up
		crash/publish/renamed`},
	{ticket: "HUTCH-328", cells: `
		idle/fork/cli/idle_timeout
		idle/fork/mcp/idle_timeout
		idle/fork/v1/idle_timeout
		idle/from/cli/idle_timeout
		idle/from/v1/idle_timeout
		idle/template/mcp/idle_timeout
		idle/template/v1/idle_timeout
		idle/work/cli/idle_timeout
		idle/work/v1/idle_timeout
		settings/template/cli/base
		settings/template/mcp/autonomy
		settings/template/mcp/base
		settings/template/mcp/default_agent
		settings/template/v1/autonomy
		settings/template/v1/base
		settings/template/v1/default_agent
		user/image-default/mcp/credentials
		user/image-default/v1/credentials
		user/image/mcp/credentials
		user/image/v1/credentials`},
	{ticket: "unfiled: a template from a published image without sudo can't be built", cells: `
		build/image-without-sudo`},
	{ticket: "unfiled: copying a running box with --from, /v1 from or a snapshot restore gives its last checkpoint, not what it holds now", cells: `
		contract/from-running/cli/disk@made,wake,restart,cold,resize
		contract/from-running/mcp/disk@made,wake,restart,cold,resize
		contract/from-running/v1/disk@made,wake,restart,cold,resize
		contract/snapshot-restore-running/v1/disk@made,wake,restart,cold,resize`},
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
