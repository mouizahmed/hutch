package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (s *Server) liveBoxSource(id string) (api.Box, error) {
	box, err := s.store.box(id)
	if err != nil {
		return api.Box{}, err
	}
	if box.Kind != api.BoxWork || box.Environment == "" {
		return api.Box{}, rpc.Errorf(rpc.Invalid, "%s is not an environment box", id)
	}
	if box.State != api.BoxRunning {
		return api.Box{}, rpc.Errorf(rpc.Conflict, "%s must be running to copy its Git work", id)
	}
	return box, nil
}

// Git's optional locks are off so reading the workspace doesn't refresh its
// index on disk. The destination starts with the template commit, so the
// bundle only needs objects it can't already get from that commit.
// $1 is that commit, $2 the branch of the worktree to read, empty for the main
// checkout.
const captureBoxWorkScript = `export GIT_OPTIONAL_LOCKS=0
if [ -n "$2" ]; then
  wt=$(git worktree list --porcelain | while IFS= read -r l; do
    case $l in "worktree "*) p=${l#worktree } ;; "branch refs/heads/$2") printf '%s' "$p" ;; esac
  done)
  [ -d "$wt" ] || { echo "no worktree has the branch $2 checked out" >&2; exit 2; }
  cd "$wt"
fi
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
ref=$(git symbolic-ref -q HEAD) || { echo "check out a branch first (HEAD is detached)" >&2; exit 2; }
commit=$(git rev-parse --verify HEAD)
printf '%s\n' "${ref#refs/heads/}" > "$d/branch"
printf '%s\n' "$commit" > "$d/commit"
unmerged=$(git ls-files --unmerged)
[ -z "$unmerged" ] || { echo "resolve the Git conflicts first" >&2; exit 2; }
: > "$d/bundle"
if ! git merge-base --is-ancestor "$commit" "$1" 2>/dev/null; then
  if git cat-file -e "$1^{commit}" 2>/dev/null; then set -- "^$1"; else set --; fi
  git bundle create -q "$d/bundle" HEAD "$@"
fi
git diff --cached --binary --no-color --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/ "$commit" > "$d/staged"
git diff --binary --no-color --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/ > "$d/unstaged"
git ls-files --others --exclude-standard -z > "$d/untracked"
tar --null --no-recursion -cf "$d/files" -T "$d/untracked"
if [ "$(git symbolic-ref -q HEAD)" != "$ref" ] || [ "$(git rev-parse --verify HEAD)" != "$commit" ]; then
  echo "the source branch moved while it was being read; retry the create" >&2
  exit 2
fi
tar -cf - -C "$d" branch commit bundle staged unstaged files
`

// captureBoxWork spools the stream before scheduling the destination, so a
// failed capture leaves no new box and a queued create holds no source open.
func (s *Server) captureBoxWork(ctx context.Context, source api.Box, worktree, templateCommit string) (*os.File, error) {
	w, err := s.worker(source.Worker)
	if err != nil {
		return nil, err
	}
	work, err := os.CreateTemp("", "hutch-box-work-*.tar")
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	p := api.ExecParams{ID: source.ID, Dir: workspace, Argv: []string{"sh", "-ec", captureBoxWorkScript, "sh", templateCommit, worktree}}
	var code int
	err = bounded(ctx, stepStall, work, &stderr, func(ctx context.Context, stdout, stderr io.Writer) (err error) {
		code, err = s.exec(ctx, w, p, nil, stdout, stderr)
		return err
	})
	msg := strings.TrimSpace(stderr.String())
	switch {
	case err != nil:
		err = fmt.Errorf("read Git work from %s: %w", source.ID, err)
	case code == 2: // the script's own refusals
		err = rpc.Errorf(rpc.Conflict, "%s: %s", source.ID, msg)
	case code != 0:
		err = fmt.Errorf("read Git work from %s: exit %d: %s", source.ID, code, msg)
	default:
		_, err = work.Seek(0, io.SeekStart)
	}
	if err != nil {
		work.Close()
		os.Remove(work.Name())
		return nil, err
	}
	return work, nil
}

const applyBoxWorkScript = `d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
cat > "$d/work.tar"
tar -xf "$d/work.tar" -C "$d" branch commit bundle staged unstaged files
branch=$(cat "$d/branch")
commit=$(cat "$d/commit")
git check-ref-format "refs/heads/$branch"
if [ -s "$d/bundle" ]; then git fetch -q --no-tags "$d/bundle" HEAD; fi
test "$(git rev-parse --verify --end-of-options "$commit^{commit}")" = "$commit"
git checkout -q --force --no-track -B "$branch" "$commit"
if [ -s "$d/staged" ]; then git apply --index "$d/staged"; fi
if [ -s "$d/unstaged" ]; then git apply "$d/unstaged"; fi
tar -xf "$d/files"
base=${1:-$(git symbolic-ref --short refs/remotes/origin/HEAD | sed 's,^origin/,,')}
printf '%s\n' "$branch" "$base"
`

func (s *Server) applyBoxWork(ctx context.Context, w *workerConn, id, base string, work io.Reader) (string, string, error) {
	var stdout, stderr bytes.Buffer
	p := api.ExecParams{ID: id, Dir: workspace, Argv: []string{"sh", "-ec", applyBoxWorkScript, "sh", base}}
	code, err := s.exec(ctx, w, p, work, &stdout, &stderr)
	if err != nil {
		return "", "", fmt.Errorf("apply source box's Git work: %w", err)
	}
	if code != 0 {
		return "", "", fmt.Errorf("apply source box's Git work: exit %d: %s", code, strings.TrimSpace(stderr.String()))
	}
	branch, base, _ := strings.Cut(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	return branch, base, s.store.setBoxGit(id, branch, base)
}
