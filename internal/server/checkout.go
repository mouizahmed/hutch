package server

// The Git that Hutch runs in a box it's setting up, as shell. It runs no
// repository hooks: a failing one would fail the checkout it follows, and
// nothing of the repository's is meant to run here.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// gitShell makes git in a script leave hooks alone, and submodules to
// submodulesShell.
const gitShell = `git() { command git -c core.hooksPath=/dev/null -c submodule.recurse=false "$@"; }
`

// endOperationsShell ends a rebase or patch series a build left the checkout in
// the middle of, which a forced checkout leaves standing.
const endOperationsShell = `end_operations() {
  if [ -d .git/rebase-merge ] || [ -d .git/rebase-apply ]; then
    git rebase --quit 2>/dev/null || git am --quit
  fi
}
`

// freshShell is "fresh <branch> <start>", the checkout of a new box. It holds
// nobody's work yet, so what a build left in the way goes. Files Git was told
// to leave out though it tracks them, such as a secret file written over one,
// are kept. Only a box that was just made may run it, at the top of a clone.
const freshShell = endOperationsShell + `fresh() {
  kept=
  if [ -f .git/info/exclude ] && [ -n "$(git ls-files -ci --exclude-from=.git/info/exclude)" ]; then
    kept=$(mktemp -d)
    git ls-files -ciz --exclude-from=.git/info/exclude >"$kept/names"
    tar --ignore-failed-read --null -cf "$kept/files" -T "$kept/names"
  fi
  git checkout -q --force --no-track -B "$1" "$2"
  if [ -n "$kept" ]; then tar -xf "$kept/files" && rm -rf "$kept"; fi
  end_operations
}
`

// notBranchShell is "not_branch <name>": name is a tag or a commit, and not a
// branch that origin no longer has, which the checkout still knows about.
const notBranchShell = `not_branch() {
  git show-ref -q --verify "refs/tags/$1" ||
    { ! git show-ref -q --verify "refs/heads/$1" && git rev-parse -q --verify "$1^{commit}" >/dev/null 2>&1; }
}
`

// submoduleProtocols is how a submodule may be fetched, which tests change. Its
// address is whatever the repository says, so nothing local.
var submoduleProtocols = "https:ssh"

// submodulesShell is "submodules": every submodule of the checkout it's run in
// is initialised, with the box's own network and Git login. A box signs in to
// GitHub over HTTPS, so its SSH addresses are read as that.
func submodulesShell() string {
	return `submodules() {
  [ -f .gitmodules ] || return 0
  ( export GIT_ALLOW_PROTOCOL=` + submoduleProtocols + `
    set -- -c http.lowSpeedLimit=1000 -c http.lowSpeedTime=` + fmt.Sprint(leadStall) + ` -c url.https://github.com/.insteadOf=git@github.com: -c url.https://github.com/.insteadOf=ssh://git@github.com/
    git "$@" submodule sync -q --recursive && git "$@" submodule update -q --init --recursive --force ) >&2 ||
    { echo "couldn't fetch a submodule of $PWD" >&2; exit 4; }
}
`
}

// The exit codes of these scripts that say what failed.
const (
	exitNoBase     = 3
	exitSubmodules = 4
)

// gitSetup runs script in the checkout at dir and returns what it prints.
func (s *Server) gitSetup(ctx context.Context, w *workerConn, box, dir, script string, stdin io.Reader, stderr io.Writer, args ...string) (string, error) {
	var out bytes.Buffer
	said := &capped{max: maxMessage}
	p := api.ExecParams{ID: box, Dir: dir, Argv: append([]string{"sh", "-ec", script, "sh"}, args...)}
	code, err := s.exec(ctx, w, p, stdin, &out, io.MultiWriter(stderr, said))
	msg := strings.TrimSpace(said.String())
	switch {
	case err != nil:
		return "", err
	case code == 0:
		return strings.TrimSpace(out.String()), nil
	case code == exitNoBase:
		return "", rpc.Errorf(rpc.Invalid, "%s", msg)
	}
	err = fmt.Errorf("exit %d: %s", code, msg)
	if code == exitSubmodules {
		if egress, _, _ := s.store.boxNetwork(box); egress.Restricted() {
			err = fmt.Errorf("%w%s", err, limitNote(egress))
		}
		err = refused(err, msg)
	}
	return "", err
}

// checkoutBranch puts a box's /workspace on its own branch as checkoutDir does
// and records it. It returns the branch and base.
func (s *Server) checkoutBranch(ctx context.Context, w *workerConn, box, branch, base string, stderr io.Writer) (string, string, error) {
	base, err := s.checkoutDir(ctx, w, box, workspace, branch, base, true, stderr)
	if err != nil {
		return "", "", err
	}
	return branch, base, s.store.setBoxGit(box, branch, base)
}

// checkoutDir puts a new box's checkout at dir on branch, continuing it if it is
// already on origin, else starting it from base: a branch, tag or commit (empty:
// the default branch). It returns the branch its changes are counted against,
// which is the default one for a base that is no branch. A box whose network is
// still open leaves submodules for initSubmodules.
func (s *Server) checkoutDir(ctx context.Context, w *workerConn, box, dir, branch, base string, submodules bool, stderr io.Writer) (string, error) {
	with := ""
	if submodules {
		with = "1"
	}
	out, err := s.gitSetup(ctx, w, box, dir, gitShell+freshShell+notBranchShell+submodulesShell()+`default=$(git symbolic-ref --short refs/remotes/origin/HEAD | sed 's,^origin/,,')
base=${2:-$default}
[ -n "$base" ] || { echo "origin has no default branch: is the repository empty, with no commit yet?" >&2; exit 3; }
from="origin/$base"
if ! git rev-parse -q --verify "refs/remotes/$from" >/dev/null; then
  not_branch "$base" || { echo "the base branch $base isn't on origin" >&2; exit 3; }
  from=$base base=$default
fi
git rev-parse -q --verify "refs/remotes/origin/$1" >/dev/null && from="origin/$1"
fresh "$1" "$from"
[ -z "$3" ] || submodules
echo "$base"`, nil, stderr, branch, base, with)
	if err != nil {
		return "", fmt.Errorf("checkout: %w", err)
	}
	return out, nil
}

// initSubmodules initialises the submodules of each of repos, under whatever
// limit the box's network has by now.
func (s *Server) initSubmodules(ctx context.Context, w *workerConn, box string, repos []api.EnvironmentRepo, stderr io.Writer) error {
	var dirs []string
	for _, r := range repos {
		dirs = append(dirs, repoDir(r.Path))
	}
	if len(dirs) == 0 {
		return nil
	}
	_, err := s.gitSetup(ctx, w, box, workspace, gitShell+submodulesShell()+`for d; do cd "$d"; submodules; done`, nil, stderr, dirs...)
	if err != nil {
		return fmt.Errorf("submodules: %w", err)
	}
	return nil
}
