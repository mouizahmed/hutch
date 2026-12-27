package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/boxgit"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// findBox returns a box by name, with its threads, branch, and base.
func findBox(ctx context.Context, sess *yamux.Session, id string) (api.Box, error) {
	boxes, err := listBoxes(ctx, sess)
	if err != nil {
		return api.Box{}, err
	}
	for _, b := range boxes {
		if b.ID == id {
			return b, nil
		}
	}
	return api.Box{}, rpc.Errorf(rpc.NotFound, "no box %q", id)
}

// boxBranch returns a box with a git repository: one created in an environment.
func boxBranch(ctx context.Context, sess *yamux.Session, id string) (api.Box, error) {
	b, err := findBox(ctx, sess, id)
	if err == nil && b.Base == "" {
		err = fmt.Errorf("%s has no repository: only boxes created in an environment have one", id)
	}
	return b, err
}

func gitCommands() []*cobra.Command {
	var stat, asJSON bool
	diff := &cobra.Command{
		Use:     "diff <box>",
		Short:   "Show a box's changes against its base, committed or not",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			b, err := boxBranch(ctx, sess, args[0])
			if err != nil {
				return err
			}
			if asJSON {
				d, err := boxDiff(ctx, sess, b, !stat)
				if err != nil {
					return err
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(d)
			}
			flags := ""
			if stat {
				flags += " --stat"
			}
			if term.IsTerminal(int(os.Stdout.Fd())) {
				flags += " --color=always"
			}
			code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: b.ID, Dir: "/workspace", Argv: []string{"sh", "-c", diffScript(flags), "sh", b.Base}}, os.Stdout, os.Stderr)
			if err == nil && code != 0 {
				err = exitError(code)
			}
			return err
		}),
	}
	diff.Flags().BoolVar(&stat, "stat", false, "only a summary per file")
	diff.Flags().BoolVar(&asJSON, "json", false, "print as JSON: files with lines added and removed, untracked files, and the patch (not with --stat)")

	var prRepo string
	pr := &cobra.Command{
		Use:     "pr <box> [-- <gh pr create flags>]",
		Short:   "Push a box's branch and open a pull request from it",
		GroupID: "boxes",
		Args:    cobra.MinimumNArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			b, dir, base, err := prRepository(ctx, sess, args[0], prRepo)
			if err != nil {
				return err
			}
			// Uncommitted work would be left out of the PR without a word, so it's
			// the agent's or your call what to commit.
			// Without a base of its own, a repository's pull request goes to its default branch.
			argv := append([]string{"bash", "-c", boxPRScript, "bash", base}, args[1:]...)
			code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: b.ID, Dir: dir, Argv: argv}, os.Stdout, os.Stderr)
			if err == nil && code != 0 {
				err = exitError(code)
			}
			return err
		}),
	}
	pr.Flags().StringVar(&prRepo, "repo", api.RootPath, "path of the repository under /workspace, in an environment with several")
	return []*cobra.Command{diff, pr}
}

// diffScript is hutch diff's: the changes since the merge base with origin/$1,
// then the untracked files.
func diffScript(flags string) string {
	return boxgit.ReadOnlyShell + `base=$(git merge-base HEAD "origin/$1") && git diff` + flags + ` "$base" && git ls-files --others --exclude-standard | sed 's/^/untracked: /'`
}

// boxPRScript is hutch pr's. $1 is the base branch, empty for origin's default
// one; the rest are gh pr create flags.
const boxPRScript = boxgit.ReadOnlyShell + `[ -n "$1" ] || set -- "$(git symbolic-ref --short refs/remotes/origin/HEAD | sed 's,^origin/,,')" "${@:2}"
branch=$(git symbolic-ref --short -q HEAD) || { echo "HEAD is detached in the box; check out a branch first" >&2; exit 3; }
if [ "$branch" = "$1" ]; then echo "the box is on $1, the default branch; a pull request needs a branch of its own (git switch -c <name> in the box)" >&2; exit 3; fi
if [ -n "$(git status --porcelain)" ]; then
  echo "the box has uncommitted changes; commit them first (or ask the agent to):" >&2
  git status --short >&2
  exit 3
fi
git push -q -u origin "refs/heads/$branch:refs/heads/$branch" && gh pr create --head "$branch" --base "$1" --fill "${@:2}"`

// prRepository is the box id, the directory of its repository at path, and the
// branch a pull request from it goes to ("" for its default one).
func prRepository(ctx context.Context, sess *yamux.Session, id, path string) (b api.Box, dir, base string, err error) {
	if path = filepath.ToSlash(filepath.Clean(path)); path == api.RootPath {
		b, err = boxBranch(ctx, sess, id)
		return b, boxRepoDir(path), b.Base, err
	}
	if b, err = findBox(ctx, sess, id); err != nil {
		return b, "", "", err
	}
	if b.Environment == "" {
		return b, "", "", fmt.Errorf("%s was not created in an environment", id)
	}
	e, err := environmentFor(ctx, sess, b.Environment)
	if err != nil {
		return b, "", "", err
	}
	paths := make([]string, len(e.Repos))
	for i, r := range e.Repos {
		if r.Path == path {
			return b, boxRepoDir(path), r.Ref, nil
		}
		paths[i] = r.Path
	}
	return b, "", "", fmt.Errorf("%s has no repository at %q: it has %s", e.Slug, path, cmp.Or(strings.Join(paths, ", "), "none"))
}

// diffFile is one changed file in hutch diff --json; Binary files count no lines.
type diffFile struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
	Binary  bool   `json:"binary,omitempty"`
}

type diffJSON struct {
	Box       string     `json:"box"`
	Base      string     `json:"base"` // the branch it's compared with, from its merge base
	Files     []diffFile `json:"files"`
	Untracked []string   `json:"untracked"`
	Patch     string     `json:"patch,omitempty"`
}

// boxDiff is hutch diff as data: the box's changes since its merge base with
// origin's base branch, committed or not, and its untracked files.
func boxDiff(ctx context.Context, sess *yamux.Session, b api.Box, patch bool) (diffJSON, error) {
	d := diffJSON{Box: b.ID, Base: b.Base, Files: []diffFile{}, Untracked: []string{}}
	run := func(script string) (string, error) {
		var out, errOut bytes.Buffer
		code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: b.ID, Dir: "/workspace",
			Argv: []string{"sh", "-c", boxgit.ReadOnlyShell + `base=$(git merge-base HEAD "origin/$1") && ` + script, "sh", b.Base}}, &out, &errOut)
		if err == nil && code != 0 {
			err = fmt.Errorf("git in %s: exit %d: %s", b.ID, code, strings.TrimSpace(errOut.String()))
		}
		return out.String(), err
	}
	numstat, err := run(`git -c core.quotepath=off diff --no-renames --numstat -z "$base"`)
	if err != nil {
		return d, err
	}
	if d.Files, err = parseNumstat(numstat); err != nil {
		return d, err
	}
	untracked, err := run(`git ls-files -z --others --exclude-standard`)
	if err != nil {
		return d, err
	}
	for _, f := range strings.Split(untracked, "\x00") {
		if f != "" {
			d.Untracked = append(d.Untracked, f)
		}
	}
	if patch {
		if d.Patch, err = run(`git diff "$base"`); err != nil {
			return d, err
		}
	}
	return d, nil
}

// parseNumstat reads git diff --numstat -z without renames: "added\tremoved\tpath\0"
// per file, with "-" for both counts of a binary file.
func parseNumstat(out string) ([]diffFile, error) {
	files := []diffFile{}
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("git numstat: %q", rec)
		}
		f := diffFile{Path: parts[2]}
		if parts[0] == "-" && parts[1] == "-" {
			f.Binary = true
		} else {
			var err error
			if f.Added, err = strconv.Atoi(parts[0]); err != nil {
				return nil, fmt.Errorf("git numstat: %q", rec)
			}
			if f.Removed, err = strconv.Atoi(parts[1]); err != nil {
				return nil, fmt.Errorf("git numstat: %q", rec)
			}
		}
		files = append(files, f)
	}
	return files, nil
}
