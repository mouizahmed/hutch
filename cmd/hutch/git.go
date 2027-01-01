package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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

// boxRepository is the checkout at path in a box, where "" is the one at
// /workspace or else its first, and the branch its changes are counted against.
func boxRepository(ctx context.Context, sess *yamux.Session, id, path string) (b api.Box, dir, base string, err error) {
	if b, err = findBox(ctx, sess, id); err != nil {
		return b, "", "", err
	}
	if path != "" {
		path = filepath.ToSlash(filepath.Clean(path))
	}
	if b.Base != "" && (path == "" || path == api.RootPath) {
		return b, boxRepoDir(api.RootPath), b.Base, nil
	}
	var st struct {
		Base  string   `json:"base"`
		Repos []string `json:"repos"`
	}
	if err := v1Do(ctx, sess, http.MethodGet, v1Path("boxes", id, "git", "status")+"?repo="+url.QueryEscape(path), nil, &st); err != nil {
		return b, "", "", fmt.Errorf("%s has no repository at %q: %w", id, cmp.Or(path, api.RootPath), err)
	}
	if path == "" && len(st.Repos) > 0 {
		path = st.Repos[0]
	}
	return b, boxRepoDir(path), st.Base, nil
}

const repoFlagHelp = "path of the repository under /workspace, in a box with several (default: the one at /workspace, else the first)"

func gitCommands() []*cobra.Command {
	var stat, asJSON bool
	var diffRepo string
	diff := &cobra.Command{
		Use:     "diff <box>",
		Short:   "Show a box's changes against its base, committed or not",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			b, dir, base, err := boxRepository(ctx, sess, args[0], diffRepo)
			if err != nil {
				return err
			}
			if base == "" {
				return fmt.Errorf("the repository at %s in %s has no base branch on origin to compare with", dir, b.ID)
			}
			if asJSON {
				d, err := boxDiff(ctx, sess, b.ID, dir, base, !stat)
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
			code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: b.ID, Dir: dir, Argv: []string{"sh", "-c", diffScript(flags), "sh", base}}, os.Stdout, os.Stderr)
			if err == nil && code != 0 {
				err = exitError(code)
			}
			return err
		}),
	}
	diff.Flags().BoolVar(&stat, "stat", false, "only a summary per file")
	diff.Flags().BoolVar(&asJSON, "json", false, "print as JSON: files with lines added and removed, untracked files, and the patch (not with --stat)")

	diff.Flags().StringVar(&diffRepo, "repo", "", repoFlagHelp)

	var prRepo string
	pr := &cobra.Command{
		Use:     "pr <box> [-- <gh pr create flags>]",
		Short:   "Push a box's branch and open a pull request from it",
		GroupID: "boxes",
		Args:    cobra.MinimumNArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			b, dir, base, err := boxRepository(ctx, sess, args[0], prRepo)
			if err != nil {
				return err
			}
			// Uncommitted work would be left out of the PR without a word, so it's
			// the agent's or your call what to commit.
			argv := append([]string{"bash", "-c", boxPRScript, "bash", base}, args[1:]...)
			code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: b.ID, Dir: dir, Argv: argv}, os.Stdout, os.Stderr)
			if err == nil && code != 0 {
				err = exitError(code)
			}
			return err
		}),
	}
	pr.Flags().StringVar(&prRepo, "repo", "", repoFlagHelp)
	return []*cobra.Command{diff, pr}
}

func diffScript(flags string) string {
	return boxgit.ReadOnlyShell + `base=$(git merge-base HEAD "origin/$1") && git diff` + flags + ` "$base" && git ls-files --others --exclude-standard | sed 's/^/untracked: /'`
}

// $1 is the base branch, empty for origin's default one; the rest are gh pr create flags.
const boxPRScript = boxgit.ReadOnlyShell + `[ -n "$1" ] || set -- "$(git symbolic-ref --short refs/remotes/origin/HEAD | sed 's,^origin/,,')" "${@:2}"
branch=$(git symbolic-ref --short -q HEAD) || { echo "HEAD is detached in the box; check out a branch first" >&2; exit 3; }
if [ "$branch" = "$1" ]; then echo "the box is on $1, the default branch; a pull request needs a branch of its own (git switch -c <name> in the box)" >&2; exit 3; fi
if [ -n "$(git status --porcelain)" ]; then
  echo "the box has uncommitted changes; commit them first (or ask the agent to):" >&2
  git status --short >&2
  exit 3
fi
git push -q -u origin "refs/heads/$branch:refs/heads/$branch" && gh pr create --head "$branch" --base "$1" --fill "${@:2}"`

// Binary files count no lines.
type diffFile struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
	Binary  bool   `json:"binary,omitempty"`
}

type diffJSON struct {
	Box       string     `json:"box"`
	Base      string     `json:"base"`
	Files     []diffFile `json:"files"`
	Untracked []string   `json:"untracked"`
	Patch     string     `json:"patch,omitempty"`
}

func boxDiff(ctx context.Context, sess *yamux.Session, box, dir, baseBranch string, patch bool) (diffJSON, error) {
	d := diffJSON{Box: box, Base: baseBranch, Files: []diffFile{}, Untracked: []string{}}
	run := func(script string) (string, error) {
		var out, errOut bytes.Buffer
		code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: box, Dir: dir,
			Argv: []string{"sh", "-c", boxgit.ReadOnlyShell + `base=$(git merge-base HEAD "origin/$1") && ` + script, "sh", baseBranch}}, &out, &errOut)
		if err == nil && code != 0 {
			err = fmt.Errorf("git in %s: exit %d: %s", box, code, strings.TrimSpace(errOut.String()))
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

// Input is git diff --numstat -z without renames: "added\tremoved\tpath\0"
// "-" for both counts of a binary file.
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
