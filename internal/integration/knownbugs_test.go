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
	{ticket: "HUTCH-337: a template from a published image without sudo can't be built", cells: `
		build/image-without-sudo`},
	{ticket: "unfiled: copying a running box with --from, /v1 from or a snapshot restore gives its last checkpoint, not what it holds now", cells: `
		contract/from-running/cli/disk@made,wake,restart,cold,resize
		contract/from-running/mcp/disk@made,wake,restart,cold,resize
		contract/from-running/v1/disk@made,wake,restart,cold,resize
		contract/snapshot-restore-running/v1/disk@made,wake,restart,cold,resize`},
	{ticket: "HUTCH-346: copying a box while it is resized answers 500", cells: `
		overlap/copy+resize/ends
		overlap/resize+copy/ends`},
	{ticket: "HUTCH-346: a copy or sleep of a box being put to sleep, woken or resized answers 500", cells: `
		overlap/resize+sleep/ends
		overlap/sleep+copy/ends
		overlap/sleep+sleep/ends
		overlap/sleep+wake/ends`},
	{ticket: "HUTCH-346: a command whose box is slept or resized under it answers 500 with a transport error", backend: "firecracker", cells: `
		overlap/resize+exec/ends
		overlap/sleep+exec/ends`},
	{ticket: "HUTCH-346: a create whose box is deleted while it is set up answers 404 with a Git fetch error", backend: "gvisor", cells: `
		overlap/create+delete/ends`},
	{ticket: "HUTCH-346: a create whose box is resized while it is set up fails, and so does the resize", backend: "firecracker", cells: `
		overlap/create+resize/ends`},
	{ticket: "HUTCH-346: a create whose box is put to sleep while it is set up never answers: its setup command waits for a wake", cells: `
		overlap/create+sleep/ends`},
	{ticket: "HUTCH-346: a move that a sleep, resize or delete of its box calls off answers 500", backend: "firecracker", cells: `
		overlap-moves/move+delete/ends
		overlap-moves/move+sleep/ends
		overlap-moves/resize+move/ends`},
	{ticket: "HUTCH-346: a create whose box is moved while it is set up fails, and the move succeeds", backend: "firecracker", cells: `
		overlap-moves/create+move/ends`},
	{ticket: "HUTCH-346: copying a box while it moves answers 500 \"box is asleep\"", backend: "firecracker", cells: `
		overlap-moves/move+copy/ends`},
	{ticket: "HUTCH-346: a command sent once its box's move has begun answers 500", backend: "firecracker", cells: `
		overlap-moves/move+exec/ends`},
	{ticket: "HUTCH-329", cells: `
		inputs/oncreate/fails-over-v1
		inputs/size/cpus-beyond-any-machine
		inputs/size/disk-smaller-than-template
		inputs/size/memory-beyond-any-machine`},
	{ticket: "HUTCH-348: a secret file of a few MB is accepted, and then no template can be built", cells: `
		inputs/secret/large`},
	{ticket: "HUTCH-348: applying a secret under a symlinked folder writes it outside the checkout", cells: `
		inputs/secret/symlinked-folder`},
	{ticket: "HUTCH-310: --from-box silently drops a repository inside the checkout", cells: `
		inputs/git/nested`},
	{ticket: "HUTCH-310: a box of a repository with submodules has them empty", cells: `
		inputs/git/submodules`},
	{ticket: "HUTCH-345: saving a gVisor box that holds much of its memory kills it and rolls it back to its last snapshot", backend: "gvisor", cells: `
		inputs/size/sleep-holding-half-its-memory`},
	{ticket: "HUTCH-347: a box may take the name <slug>-template or <slug>-v<n>, and then its environment can't publish", cells: `
		inputs/name/reserved-template
		inputs/name/reserved-v2`},
	{ticket: "HUTCH-347: a box with a name near the 63 allowed can't start: the Firecracker socket path is too long", backend: "firecracker", cells: `
		inputs/name/longest
		inputs/name/longest-fork-unnamed`},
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
