package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The console's Git panel: structured status, per-file diffs, and the manual
// actions (stage, unstage, discard, commit, branch, switch, fetch, pull, push)
// on the box's /workspace checkout, as dev. Paths and names are passed to git as
// arguments, never spliced into shell; paths are literal pathspecs after "--".
// Nothing here forces, rewrites history or contacts a remote unless asked.
const (
	maxGitFiles      = 2000
	maxGitDiffBytes  = 2 << 20
	maxCommitMessage = 64 << 10
)

// gitCd goes to /workspace, or to the worktree $HUTCH_WT or else the repository
// $HUTCH_REPO names, a folder within it; one that resolves outside /workspace,
// or isn't a checkout's top, is refused. $ws is /workspace itself.
const gitCd = `cd /workspace 2>/dev/null || { echo "this box has no /workspace" >&2; exit 44; }
ws=$(pwd -P)
at=${HUTCH_WT:-${HUTCH_REPO-}}
if [ -n "$at" ]; then
  what=worktree; [ -n "${HUTCH_WT-}" ] || what=repository
  cd -- "$at" 2>/dev/null || { echo "no $what at $at" >&2; exit 44; }
  case "$(pwd -P)/" in "$ws"/?*) ;; *) echo "$at is outside /workspace" >&2; exit 2 ;; esac
  [ "$(git rev-parse --show-toplevel 2>/dev/null)" = "$(pwd -P)" ] || { echo "$at is not a $what" >&2; exit 44; }
fi
`

// gitPrefix runs git in /workspace (or the request's worktree) without
// prompts, optional index locks, or pathspec magic; the arguments follow.
const gitPrefix = gitCd + `export GIT_TERMINAL_PROMPT=0 GIT_OPTIONAL_LOCKS=0 GIT_LITERAL_PATHSPECS=1 GIT_EDITOR=true
`

const (
	gitPlainScript = gitPrefix + `exec git "$@"`
	// Unstaging before the first commit has no HEAD to reset to.
	gitUnstageScript = gitPrefix + `if git rev-parse -q --verify HEAD >/dev/null; then exec git reset -q -- "$@"; else exec git rm -q --cached -r -- "$@"; fi`
	// A branch name is checked by git itself before it's used.
	// A new branch at HEAD, or at commit $2.
	gitBranchScript = gitPrefix + `git check-ref-format --branch "$1" >/dev/null 2>&1 || { echo "invalid branch name: $1" >&2; exit 2; }
if [ -n "$2" ]; then exec git switch -c "$1" "$2"; fi
exec git switch -c "$1"`
	// Revert commit $1; a merge commit is reverted against its first parent.
	gitRevertScript = gitPrefix + `git cat-file -e "$1^{commit}" 2>/dev/null || { echo "no commit $1" >&2; exit 2; }
if git rev-parse -q --verify "$1^2" >/dev/null; then exec git revert --no-edit -m 1 "$1"; fi
exec git revert --no-edit "$1"`
	// Apply commit $1's change on top of the current branch; a merge commit's
	// change is taken against its first parent.
	gitCherryPickScript = gitPrefix + `git cat-file -e "$1^{commit}" 2>/dev/null || { echo "no commit $1" >&2; exit 2; }
if git rev-parse -q --verify "$1^2" >/dev/null; then exec git cherry-pick -m 1 "$1"; fi
exec git cherry-pick "$1"`
	// Everything that changed between two commits.
	gitCompareScript = gitPrefix + `for c in "$1" "$2"; do git cat-file -e "$c^{commit}" 2>/dev/null || { echo "no commit $c" >&2; exit 2; }; done
git diff --no-ext-diff --no-textconv -M --stat --patch "$1" "$2" | head -c 2097152`
	gitSwitchScript = gitPrefix + `git show-ref -q --verify "refs/heads/$1" || { echo "no local branch $1" >&2; exit 2; }
exec git switch -q "$1"`
	// A diff of one file, staged or not; an untracked file is shown as added.
	gitDiffScript1 = gitPrefix + `mode=$1; shift
case $mode in
staged) git diff --cached --no-ext-diff --no-textconv -M -- "$@" ;;
untracked) git diff --no-index --no-ext-diff --no-textconv -- /dev/null "$@"; [ $? -le 1 ] ;;
all) if git rev-parse -q --verify HEAD >/dev/null; then git diff HEAD --no-ext-diff --no-textconv -M; else git diff --cached --no-ext-diff --no-textconv; fi ;;
*) git diff --no-ext-diff --no-textconv -- "$@" ;;
esac | head -c ` + "2097152"
	// History from HEAD, newest first, then a line of the commits no remote
	// branch has (not pushed). $1 is how many, $2 how many to skip.
	// $4 is the branch to list (default HEAD): a local or remote-tracking branch.
	gitLogScript = gitPrefix + `ref=${4:-HEAD}
case $ref in -*) echo "invalid branch" >&2; exit 2;; esac
if [ "$ref" != HEAD ]; then git show-ref -q --verify "refs/heads/$ref" || git show-ref -q --verify "refs/remotes/$ref" || { echo "no branch $ref" >&2; exit 2; }; fi
git rev-parse -q --verify "$ref^{commit}" >/dev/null || exit 0
fmt='%H%x1f%h%x1f%an%x1f%ae%x1f%at%x1f%D%x1f%s%x1e'
if [ -n "$3" ]; then git log -n "$1" --skip="$2" --format="$fmt" --follow "$ref" -- "$3" || exit $?
else git log -n "$1" --skip="$2" --format="$fmt" "$ref" -- || exit $?; fi
printf '\035'
git rev-list -n 1000 "$ref" --not --remotes --`
	// One commit: its header, a group separator, then its patch.
	gitShowScript = gitPrefix + `git cat-file -e "$1^{commit}" 2>/dev/null || { echo "no commit $1" >&2; exit 2; }
git show -s --format='%H%x1f%an%x1f%ae%x1f%at%x1f%P%x1f%B' "$1"
printf '\035'
if [ -n "$2" ]; then git show --format= --no-ext-diff --no-textconv -M --patch "$1" -- "$2"
else git show --format= --no-ext-diff --no-textconv -M --stat --patch "$1"; fi | head -c 2097152`
	// Who last changed each line, as git blame's porcelain output; $1 is a
	// commit, or empty for the working tree.
	gitBlameScript = gitPrefix + `git rev-parse -q --verify HEAD >/dev/null || { echo "no commits yet" >&2; exit 2; }
if [ -n "$1" ]; then git blame --porcelain "$1" -- "$2"; else git blame --porcelain -- "$2"; fi | head -c 8388608`
	// Fetch the base, then merge it or rebase onto it. A rebase is refused when
	// any of this branch's commits is on a remote: it would need a force push.
	gitUpdateScript = gitPrefix + `base=$1; how=$2
[ -z "$(git status --porcelain --untracked-files=no)" ] || { echo "commit or stash your changes first" >&2; exit 2; }
git fetch -q origin "$base" || exit $?
if [ "$how" = rebase ]; then
  mine=$(git rev-list "origin/$base..HEAD" | wc -l)
  local=$(git rev-list "origin/$base..HEAD" --not --remotes | wc -l)
  [ "$mine" = "$local" ] || { echo "some of this branch's commits are already pushed; rebasing them would need a force push, so merge instead" >&2; exit 2; }
  GIT_EDITOR=true exec git rebase -q "origin/$base"
fi
exec git merge -q --no-edit "origin/$base"`
	// Undo the last commit, keeping its changes staged; the first commit is
	// undone by deleting the branch's only ref.
	gitUndoScript = gitPrefix + `if git rev-parse -q --verify HEAD~1 >/dev/null; then exec git reset -q --soft HEAD~1; fi
exec git update-ref -d HEAD`
	// Local branches, then origin's (marked R), as name, upstream, track, and
	// the worktree that has it checked out.
	gitBranchesScript = gitPrefix + `git for-each-ref --format='L%09%(refname:short)%09%(upstream:short)%09%(upstream:track)%09%(worktreepath)' refs/heads || exit $?
exec git for-each-ref --format='R%09%(refname:short)%09%09' refs/remotes`
	// Stashes as index, message and time.
	// git stash uses pathspec magic itself (":/"), so it runs without literal
	// pathspecs; none of its arguments come from the browser as paths.
	gitStashScript     = gitPrefix + `unset GIT_LITERAL_PATHSPECS; exec git stash "$@"`
	gitStashListScript = gitPrefix + `exec git stash list --format='%gd%x1f%gs%x1f%ct'`
	// A stash's patch, untracked files included where git can.
	gitStashShowScript = gitPrefix + `unset GIT_LITERAL_PATHSPECS
{ git stash show -p --include-untracked --no-ext-diff --no-textconv "stash@{$1}" 2>/dev/null || git stash show -p --no-ext-diff --no-textconv "stash@{$1}"; } | head -c 2097152`
	gitRenameBranchScript = gitPrefix + `git check-ref-format --branch "$2" >/dev/null 2>&1 || { echo "invalid branch name: $2" >&2; exit 2; }
git show-ref -q --verify "refs/heads/$1" || { echo "no local branch $1" >&2; exit 2; }
exec git branch -m "$1" "$2"`
	gitDeleteBranchScript = gitPrefix + `git show-ref -q --verify "refs/heads/$1" || { echo "no local branch $1" >&2; exit 2; }
[ "$(git symbolic-ref -q --short HEAD)" != "$1" ] || { echo "$1 is the current branch; switch to another first" >&2; exit 2; }
exec git branch "$2" "$1"`
	// A local branch tracking a branch that exists only on origin.
	gitCheckoutRemoteScript = gitPrefix + `git show-ref -q --verify "refs/remotes/$1" || { echo "no remote branch $1" >&2; exit 2; }
local=${1#*/}
git show-ref -q --verify "refs/heads/$local" && { echo "a local branch $local already exists; switch to it instead" >&2; exit 2; }
exec git switch -q --track "$1"`
	// The commits a pull request from HEAD into $1 would hold, oldest first:
	// subject, unit separator, body, record separator. Against origin's copy of
	// the base when there is one.
	gitPRCommitsScript = gitPrefix + `ref=origin/$1
git rev-parse -q --verify "$ref^{commit}" >/dev/null || ref=$1
git rev-parse -q --verify "$ref^{commit}" >/dev/null || exit 0
exec git log --reverse --format='%s%x1f%b%x1e' "$ref..HEAD"`
)

func (s *Server) registerGitRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/boxes/{id}/git/status", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitStatus)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/diff", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitDiff)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/branches", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitBranches)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/pr-draft", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitPRDraft)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/log", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitLog)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/pr", s.gitAuth("boxes:read", s.httpGitPR))
	mux.HandleFunc("GET /v1/boxes/{id}/git/stashes", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitStashes)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/blob", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitBlob)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/blame", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitBlame)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/text", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitText)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/compare", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitCompare)))
	mux.HandleFunc("POST /v1/boxes/{id}/git/apply", s.gitAuth("exec", s.withRunningBox(s.httpGitApply)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/stashes/{n}", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitStashShow)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/commits/{sha}", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitShow)))
	mux.HandleFunc("GET /v1/boxes/{id}/git/worktrees", s.gitAuth("boxes:read", s.withRunningBox(s.httpGitWorktrees)))
	mux.HandleFunc("POST /v1/boxes/{id}/git/worktrees", s.gitAuth("exec", s.withRunningBox(s.httpGitWorktreeAdd)))
	mux.HandleFunc("POST /v1/boxes/{id}/git/worktrees/remove", s.gitAuth("exec", s.withRunningBox(s.httpGitWorktreeRemove)))
	mux.HandleFunc("POST /v1/boxes/{id}/git/{op}", s.gitAuth("exec", s.withRunningBox(s.httpGitAction)))
}

type gitFile struct {
	Path     string `json:"path"`
	OrigPath string `json:"orig_path,omitempty"`
	// Index and Worktree are git's X and Y status letters; "." is unchanged.
	Index    string `json:"index"`
	Worktree string `json:"worktree"`
	// Kind is changed, renamed, untracked or conflict.
	Kind string `json:"kind"`
}

// gitOperation is what git can stop in the middle of; it is also the
// subcommand that continues or aborts it.
type gitOperation string

const (
	gitMerge      gitOperation = "merge"
	gitRebase     gitOperation = "rebase"
	gitCherryPick gitOperation = "cherry-pick"
	gitRevert     gitOperation = "revert"
)

type gitStatus struct {
	// Operation is the one in progress, if any.
	Operation gitOperation `json:"operation,omitempty"`
	// HeadUnpushed: the last commit is on no remote branch, so it may be
	// undone or amended without ever needing a force push.
	HeadUnpushed bool   `json:"head_unpushed,omitempty"`
	HeadSubject  string `json:"head_subject,omitempty"`
	// BaseAhead and BaseBehind count commits against origin's base branch.
	BaseAhead  int       `json:"base_ahead"`
	BaseBehind int       `json:"base_behind"`
	Branch     string    `json:"branch,omitempty"`
	Detached   bool      `json:"detached,omitempty"`
	Unborn     bool      `json:"unborn,omitempty"`
	Commit     string    `json:"commit,omitempty"`
	Upstream   string    `json:"upstream,omitempty"`
	Ahead      int       `json:"ahead"`
	Behind     int       `json:"behind"`
	Base       string    `json:"base,omitempty"` // the default branch of the repository
	Files      []gitFile `json:"files"`
	Truncated  bool      `json:"truncated,omitempty"`
	// Repos is the box's Git checkouts, by path under /workspace.
	Repos []string `json:"repos,omitempty"`
}

// parseGitStatus reads git status --porcelain=v2 --branch -z.
func parseGitStatus(out string) gitStatus {
	st := gitStatus{Files: []gitFile{}}
	recs := strings.Split(out, "\x00")
	for i := 0; i < len(recs); i++ {
		r := recs[i]
		switch {
		case strings.HasPrefix(r, "# branch.oid "):
			oid := strings.TrimPrefix(r, "# branch.oid ")
			if oid == "(initial)" {
				st.Unborn = true
			} else {
				st.Commit = oid
			}
		case strings.HasPrefix(r, "# branch.head "):
			head := strings.TrimPrefix(r, "# branch.head ")
			if head == "(detached)" {
				st.Detached = true
			} else {
				st.Branch = head
			}
		case strings.HasPrefix(r, "# branch.upstream "):
			st.Upstream = strings.TrimPrefix(r, "# branch.upstream ")
		case strings.HasPrefix(r, "# branch.ab "):
			var a, b int
			if _, err := fmt.Sscanf(strings.TrimPrefix(r, "# branch.ab "), "+%d -%d", &a, &b); err == nil {
				st.Ahead, st.Behind = a, b
			}
		case strings.HasPrefix(r, "1 "):
			// 1 XY sub mH mI mW hH hI path
			if f := strings.SplitN(r, " ", 9); len(f) == 9 {
				st.Files = append(st.Files, gitFile{Path: f[8], Index: f[1][:1], Worktree: f[1][1:], Kind: "changed"})
			}
		case strings.HasPrefix(r, "2 "):
			// 2 XY sub mH mI mW hH hI Xscore path, then the original path
			if f := strings.SplitN(r, " ", 10); len(f) == 10 {
				g := gitFile{Path: f[9], Index: f[1][:1], Worktree: f[1][1:], Kind: "renamed"}
				if i+1 < len(recs) {
					g.OrigPath = recs[i+1]
					i++
				}
				st.Files = append(st.Files, g)
			}
		case strings.HasPrefix(r, "u "):
			// u XY sub m1 m2 m3 mW h1 h2 h3 path
			if f := strings.SplitN(r, " ", 11); len(f) == 11 {
				st.Files = append(st.Files, gitFile{Path: f[10], Index: f[1][:1], Worktree: f[1][1:], Kind: "conflict"})
			}
		case strings.HasPrefix(r, "? "):
			st.Files = append(st.Files, gitFile{Path: strings.TrimPrefix(r, "? "), Index: "?", Worktree: "?", Kind: "untracked"})
		}
	}
	if len(st.Files) > maxGitFiles {
		st.Files, st.Truncated = st.Files[:maxGitFiles], true
	}
	return st
}

// gitError is a git command's failure, shown to the user as git's own words.
type gitError struct {
	status int
	msg    string
}

func (e *gitError) Error() string { return e.msg }

func (s *Server) runGit(ctx context.Context, id, script string, stdin []byte, args ...string) (execHTTPResponse, error) {
	argv := worktreeArgv(ctx, append([]string{"sh", "-c", script, "sh"}, args...))
	var res execHTTPResponse
	var err error
	if stdin != nil {
		res, err = s.execWithStdin(ctx, id, argv, stdin)
	} else {
		res, err = s.execInBox(ctx, id, execHTTPRequest{Argv: argv, User: "dev"})
	}
	if err != nil {
		return res, err
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		if msg == "" {
			msg = fmt.Sprintf("git exited %d", res.ExitCode)
		}
		status := http.StatusUnprocessableEntity
		if res.ExitCode == wsExitNoWorkspace || strings.Contains(msg, "not a git repository") {
			status = http.StatusNotFound
		}
		return res, &gitError{status: status, msg: msg}
	}
	return res, nil
}

func writeGitErr(w http.ResponseWriter, err error) {
	var ge *gitError
	if errors.As(err, &ge) {
		writeJSONErrorCode(w, ge.status, "git_failed", ge.msg)
		return
	}
	writeErr(w, err)
}

// gitStatusScript prints, separated by GS: git status, the operation in
// progress, "unpushed" when HEAD is on no remote branch, HEAD's subject, and
// "behind ahead" against origin/$1 (the base branch), and which of the paths
// after $1 are checkouts.
const gitStatusScript = gitPrefix + `git status --porcelain=v2 --branch -z --untracked-files=all || exit $?
printf '\035'
g=$(git rev-parse --git-dir)
if [ -d "$g/rebase-merge" ] || [ -d "$g/rebase-apply" ]; then printf rebase
elif [ -f "$g/MERGE_HEAD" ]; then printf merge
elif [ -f "$g/CHERRY_PICK_HEAD" ]; then printf cherry-pick
elif [ -f "$g/REVERT_HEAD" ]; then printf revert; fi
printf '\035'
if head=$(git rev-parse -q --verify HEAD); then
  [ "$(git rev-list -n 1 HEAD --not --remotes)" = "$head" ] && printf unpushed
  printf '\035'
  git log -1 --format=%s HEAD
else printf '\035'; fi
printf '\035'
case $1 in -*|'') ;; *) git rev-parse -q --verify "refs/remotes/origin/$1" >/dev/null && git rev-list --left-right --count "origin/$1...HEAD" ;; esac
printf '\035'
shift
for r; do [ ! -e "$ws/$r/.git" ] || printf '%s\n' "$r"; done`

func (s *Server) gitStatusOf(ctx context.Context, id string) (gitStatus, error) {
	base := s.gitBase(ctx, id)
	paths := []string{api.RootPath}
	if e, err := s.boxEnvironment(id); err == nil && len(e.Repos) > 0 {
		paths = paths[:0]
		for _, r := range e.Repos {
			paths = append(paths, r.Path)
		}
	}
	res, err := s.runGit(ctx, id, gitStatusScript, nil, append([]string{base}, paths...)...)
	if err != nil {
		return gitStatus{}, err
	}
	parts := strings.SplitN(res.Stdout, "\x1d", 6)
	for len(parts) < 6 {
		parts = append(parts, "")
	}
	st := parseGitStatus(parts[0])
	st.Base = base
	// The box reports it, and it becomes a git subcommand: only the four
	// operations git can be in the middle of.
	switch op := gitOperation(strings.TrimSpace(parts[1])); op {
	case gitMerge, gitRebase, gitCherryPick, gitRevert:
		st.Operation = op
	}
	st.HeadUnpushed = strings.TrimSpace(parts[2]) == "unpushed"
	st.HeadSubject = strings.TrimSpace(parts[3])
	if f := strings.Fields(parts[4]); len(f) == 2 {
		st.BaseBehind, _ = strconv.Atoi(f[0])
		st.BaseAhead, _ = strconv.Atoi(f[1])
	}
	for _, p := range strings.Split(parts[5], "\n") {
		if p != "" {
			st.Repos = append(st.Repos, p)
		}
	}
	return st, nil
}

// boxEnvironment is the environment box id was made in.
func (s *Server) boxEnvironment(id string) (api.Environment, error) {
	m, err := s.store.meta(id)
	if err != nil {
		return api.Environment{}, err
	}
	return s.store.environment(m.environment)
}

// gitBase is the branch the request's repository is counted against: the box's
// for the root one, else its environment ref or origin's default branch.
func (s *Server) gitBase(ctx context.Context, id string) string {
	repo := repoOf(ctx)
	if repo == "" {
		b, err := s.store.box(id)
		if err != nil {
			return ""
		}
		return b.Base
	}
	if e, err := s.boxEnvironment(id); err == nil {
		for _, r := range e.Repos {
			if r.Path == repo && r.Ref != "" {
				return r.Ref
			}
		}
	}
	res, err := s.runGit(ctx, id, gitPlainScript, nil, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(res.Stdout), "origin/")
}

func (s *Server) httpGitStatus(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	st, err := s.gitStatusOf(r.Context(), id)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) httpGitDiff(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	q := r.URL.Query()
	mode := q.Get("mode") // staged, unstaged, untracked, all
	switch mode {
	case "", "unstaged":
		mode = "unstaged"
	case "staged", "untracked", "all":
	default:
		writeJSONError(w, http.StatusBadRequest, "mode is staged, unstaged, untracked or all")
		return
	}
	args := []string{mode}
	if mode != "all" {
		p, err := gitPath(q.Get("path"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		args = append(args, p)
	}
	res, err := s.runGit(r.Context(), id, gitDiffScript1, nil, args...)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, gitDiffHTTPResponse{Diff: res.Stdout, Truncated: len(res.Stdout) >= maxGitDiffBytes})
}

// gitDiffHTTPResponse is a unified diff, cut at maxGitDiffBytes when truncated.
type gitDiffHTTPResponse struct {
	Diff      string `json:"diff"`
	Truncated bool   `json:"truncated"`
}

type gitBranch struct {
	// Remote is a branch on origin with no local branch of the same name.
	Remote   bool   `json:"remote,omitempty"`
	Name     string `json:"name"`
	Upstream string `json:"upstream,omitempty"`
	Track    string `json:"track,omitempty"` // "[ahead 1, behind 2]", "[gone]"
	// Worktree is the absolute folder of the checkout it's checked out in.
	Worktree string `json:"worktree,omitempty"`
}

func (s *Server) httpGitBranches(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	res, err := s.runGit(r.Context(), id, gitBranchesScript, nil)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, parseBranches(res.Stdout))
}

// gitPath checks a repository-relative path from the browser.
func gitPath(p string) (string, error) {
	if p == "" {
		return "", rpc.Errorf(rpc.Invalid, "path is required")
	}
	if strings.ContainsRune(p, 0) {
		return "", errors.New("invalid path")
	}
	if _, _, err := workspacePath(p); err != nil {
		return "", err
	}
	return p, nil
}

// gitActionHTTPResponse is the status after a git action and what git printed.
// Conflicts is set when a merge, rebase or stash pop stopped on them.
type gitActionHTTPResponse struct {
	Status    gitStatus `json:"status"`
	Output    string    `json:"output"`
	Conflicts bool      `json:"conflicts,omitempty"`
}

type gitActionRequest struct {
	Repo    string   `json:"repo,omitempty"`
	Paths   []string `json:"paths"`
	All     bool     `json:"all"`
	Message string   `json:"message"`
	Branch  string   `json:"branch"`
	// To is a branch's new name (rename-branch).
	To string `json:"to"`
	// Strategy is merge or rebase (update).
	Strategy string `json:"strategy"`
	// Commit is a commit to revert, or (with branch) to start a branch at.
	Commit string `json:"commit"`
	// Side is ours or theirs (resolve).
	Side string `json:"side"`
	// Force deletes a branch that isn't merged (delete-branch).
	Force bool `json:"force"`
	// Index is a stash entry (stash-pop, stash-apply, stash-drop).
	Index int `json:"index"`
}

// paths are the request's paths, checked, or "." for all.
func (q gitActionRequest) paths() ([]string, error) {
	if q.All {
		return []string{"."}, nil
	}
	if len(q.Paths) == 0 {
		return nil, rpc.Errorf(rpc.Invalid, "paths or all is required")
	}
	out := make([]string, 0, len(q.Paths))
	for _, p := range q.Paths {
		c, err := gitPath(p)
		if err != nil {
			return nil, rpc.Errorf(rpc.Invalid, "%w", err)
		}
		out = append(out, c)
	}
	return out, nil
}

// branchName is a branch name from a request, refused when git could read it
// as a flag; what names it in the error.
func branchName(b, what string) (string, error) {
	b = strings.TrimSpace(b)
	if b == "" || strings.HasPrefix(b, "-") || strings.ContainsAny(b, " \t\n\x00") {
		return "", rpc.Errorf(rpc.Invalid, "invalid %s", what)
	}
	return b, nil
}

func commitArg(c string, optional bool) (string, error) {
	c = strings.TrimSpace(c)
	if (c != "" || !optional) && !isCommitHash(c) {
		return "", rpc.Errorf(rpc.Invalid, "commit is 4 to 64 lowercase hex digits")
	}
	return c, nil
}

// gitPlain are the actions that are one fixed git command.
var gitPlain = map[string][]string{
	"fetch": {"fetch", "-q", "--prune"},
	"pull":  {"pull", "-q", "--ff-only"},
	// Never forced: the current branch to its name on origin, tracked after.
	"push": {"push", "-u", "origin", "HEAD"},
}

// gitStops are the actions git can stop on conflicts. That isn't a failure:
// the reply is the status, which shows the operation and the conflicted files.
var gitStops = map[string]bool{"cherry-pick": true, "revert": true, "update": true, "continue": true, "stash-pop": true, "stash-apply": true}

func (s *Server) httpGitAction(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id, op := r.PathValue("id"), r.PathValue("op")
	req, err := decodeBody[gitActionRequest](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	res, err := s.gitAction(ctx, id, op, req)
	var ge *gitError
	if errors.As(err, &ge) && gitStops[op] {
		if st, serr := s.gitStatusOf(ctx, id); serr == nil && hasConflicts(st) {
			writeJSON(w, http.StatusOK, gitActionHTTPResponse{Status: st, Output: strings.TrimSpace(res.Stdout + res.Stderr), Conflicts: true})
			return
		}
	}
	if err != nil {
		writeGitErr(w, err)
		return
	}
	if op == "push" {
		s.forgetPR(id)
	}
	s.store.event(id, "git", op)
	st, err := s.gitStatusOf(ctx, id)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, gitActionHTTPResponse{Status: st, Output: strings.TrimSpace(res.Stdout + res.Stderr)})
}

// gitAction runs POST /git/{op}. A request it can't run is an rpc error of a
// kind; git's own failure is a *gitError.
func (s *Server) gitAction(ctx context.Context, id, op string, req gitActionRequest) (execHTTPResponse, error) {
	plain := func(stdin []byte, args ...string) (execHTTPResponse, error) {
		return s.runGit(ctx, id, gitPlainScript, stdin, args...)
	}
	// unpushedHead refuses to rewrite a commit a remote has.
	unpushedHead := func(verb string) error {
		st, err := s.gitStatusOf(ctx, id)
		if err == nil && (!st.HeadUnpushed || st.Operation != "") {
			err = rpc.Errorf(rpc.Conflict, "the last commit is already pushed (or an operation is in progress); %s it would rewrite shared history", verb)
		}
		return err
	}
	if args, ok := gitPlain[op]; ok {
		return plain(nil, args...)
	}
	var none execHTTPResponse
	switch op {
	case "stage", "unstage", "discard", "resolve":
		ps, err := req.paths()
		if err != nil {
			return none, err
		}
		return s.gitPathAction(ctx, id, op, req.Side, ps)
	case "commit":
		msg := strings.TrimSpace(req.Message)
		switch {
		case msg == "":
			return none, rpc.Errorf(rpc.Invalid, "a commit message is required")
		case len(msg) > maxCommitMessage:
			return none, rpc.Errorf(rpc.Invalid, "the commit message is too long")
		}
		return plain([]byte(msg+"\n"), "commit", "-q", "-F", "-")
	case "amend":
		if err := unpushedHead("amending"); err != nil {
			return none, err
		}
		if msg := strings.TrimSpace(req.Message); msg != "" {
			return plain([]byte(msg+"\n"), "commit", "-q", "--amend", "-F", "-")
		}
		return plain(nil, "commit", "-q", "--amend", "--no-edit")
	case "undo-commit":
		// Its changes go back to staged.
		if err := unpushedHead("undoing"); err != nil {
			return none, err
		}
		return s.runGit(ctx, id, gitUndoScript, nil)
	case "cherry-pick", "revert":
		// A copy of another commit's change, or one undoing it, as a new commit
		// here. Conflicts leave the operation in progress, like a merge.
		c, err := commitArg(req.Commit, false)
		if err != nil {
			return none, err
		}
		script, already := gitCherryPickScript, "that change is already on this branch; nothing to cherry-pick"
		if op == "revert" {
			script, already = gitRevertScript, "that change is already undone on this branch; nothing to revert"
		}
		res, err := s.runGit(ctx, id, script, nil, c)
		// Git stops on a change with nothing left to do as if on a conflict.
		if st, serr := s.gitStatusOf(ctx, id); err != nil && serr == nil && st.Operation == gitOperation(op) && len(st.Files) == 0 {
			_, _ = plain(nil, op, "--abort")
			err = &gitError{status: http.StatusUnprocessableEntity, msg: already}
		}
		return res, err
	case "update":
		// Bring origin's base branch into this one.
		strategy := gitOperation(req.Strategy)
		if strategy != gitMerge && strategy != gitRebase {
			return none, rpc.Errorf(rpc.Invalid, "strategy is merge or rebase")
		}
		base := s.gitBase(ctx, id)
		if base == "" || strings.HasPrefix(base, "-") {
			return none, rpc.Errorf(rpc.Invalid, "this box has no base branch to update from")
		}
		return s.runGit(ctx, id, gitUpdateScript, nil, base, string(strategy))
	case "continue", "abort":
		st, err := s.gitStatusOf(ctx, id)
		switch {
		case err != nil:
			return none, err
		case st.Operation == "":
			return none, rpc.Errorf(rpc.Conflict, "no merge, rebase, cherry-pick or revert is in progress")
		case op == "continue" && st.Operation == gitMerge:
			// Finishing a merge is a commit with git's prepared message.
			return plain(nil, "commit", "--no-edit", "-q")
		}
		return plain(nil, string(st.Operation), "--"+op)
	case "branch":
		b, err := branchName(req.Branch, "branch name")
		if err != nil {
			return none, err
		}
		from, err := commitArg(req.Commit, true)
		if err != nil {
			return none, err
		}
		return s.runGit(ctx, id, gitBranchScript, nil, b, from)
	case "switch", "checkout-remote", "delete-branch", "rename-branch":
		b, err := branchName(req.Branch, "branch name")
		if err != nil {
			return none, err
		}
		switch op {
		case "switch":
			return s.runGit(ctx, id, gitSwitchScript, nil, b)
		case "checkout-remote":
			return s.runGit(ctx, id, gitCheckoutRemoteScript, nil, b)
		case "delete-branch":
			// Local only; an unmerged branch needs force. Remote branches stay.
			flag := "-d"
			if req.Force {
				flag = "-D"
			}
			return s.runGit(ctx, id, gitDeleteBranchScript, nil, b, flag)
		}
		to, err := branchName(req.To, "new branch name")
		if err != nil {
			return none, err
		}
		return s.runGit(ctx, id, gitRenameBranchScript, nil, b, to)
	case "stash":
		args := []string{"push", "-q", "--include-untracked"}
		if msg := strings.TrimSpace(req.Message); msg != "" {
			args = append(args, "-m", msg)
		}
		return s.runGit(ctx, id, gitStashScript, nil, args...)
	case "stash-pop", "stash-apply", "stash-drop":
		// A conflicting pop keeps the stash and leaves the conflicts to resolve.
		if req.Index < 0 {
			return none, rpc.Errorf(rpc.Invalid, "invalid stash index")
		}
		return s.runGit(ctx, id, gitStashScript, nil, strings.TrimPrefix(op, "stash-"), "-q", fmt.Sprintf("stash@{%d}", req.Index))
	}
	return none, rpc.Errorf(rpc.NotFound, "unknown git action %q", op)
}

// gitPathAction stages, unstages, discards, or resolves (taking side whole)
// the paths.
func (s *Server) gitPathAction(ctx context.Context, id, op, side string, ps []string) (execHTTPResponse, error) {
	plain := func(args ...string) (execHTTPResponse, error) {
		return s.runGit(ctx, id, gitPlainScript, nil, append(args, ps...)...)
	}
	switch op {
	case "stage":
		return plain("add", "-A", "--")
	case "unstage":
		return s.runGit(ctx, id, gitUnstageScript, nil, ps...)
	case "resolve":
		if side != "ours" && side != "theirs" {
			return execHTTPResponse{}, rpc.Errorf(rpc.Invalid, "side is ours or theirs")
		}
		if res, err := plain("checkout", "--"+side, "--"); err != nil {
			return res, err
		}
		return plain("add", "--")
	}
	// Discard: unstaged edits to tracked files go back to the staged (or
	// committed) version; untracked files are deleted. The UI confirms both.
	st, err := s.gitStatusOf(ctx, id)
	if err != nil {
		return execHTTPResponse{}, err
	}
	untracked := map[string]bool{}
	for _, f := range st.Files {
		untracked[f.Path] = f.Kind == "untracked"
	}
	var tracked, fresh []string
	for _, p := range ps {
		if untracked[p] {
			fresh = append(fresh, p)
		} else {
			tracked = append(tracked, p)
		}
	}
	var res execHTTPResponse
	if len(tracked) > 0 {
		if res, err = s.runGit(ctx, id, gitPlainScript, nil, append([]string{"checkout", "--"}, tracked...)...); err != nil {
			return res, err
		}
	}
	if len(fresh) > 0 {
		res, err = s.runGit(ctx, id, gitPlainScript, nil, append([]string{"clean", "-f", "-q", "--"}, fresh...)...)
	}
	return res, err
}

type prDraft struct {
	Title   string   `json:"title"`
	Body    string   `json:"body"`
	Commits []string `json:"commits"`
}

// draftPR is what gh pr create --fill would write: one commit gives its subject
// and body; several give the first subject and a list of all of them.
func draftPR(log string) prDraft {
	d := prDraft{Commits: []string{}}
	var bodies []string
	for _, rec := range strings.Split(log, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		subject, body, _ := strings.Cut(rec, "\x1f")
		d.Commits = append(d.Commits, strings.TrimSpace(subject))
		bodies = append(bodies, strings.TrimSpace(body))
	}
	switch len(d.Commits) {
	case 0:
	case 1:
		d.Title, d.Body = d.Commits[0], bodies[0]
	default:
		d.Title = d.Commits[0]
		lines := make([]string, len(d.Commits))
		for i, c := range d.Commits {
			lines[i] = "- " + c
		}
		d.Body = strings.Join(lines, "\n")
	}
	return d
}

func (s *Server) httpGitPRDraft(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	base := strings.TrimSpace(r.URL.Query().Get("base"))
	if base == "" {
		base = s.gitBase(r.Context(), id)
	}
	if base == "" || strings.HasPrefix(base, "-") || strings.ContainsAny(base, " \t\n\x00") {
		writeJSONError(w, http.StatusBadRequest, "invalid base branch")
		return
	}
	res, err := s.runGit(r.Context(), id, gitPRCommitsScript, nil, base)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, draftPR(res.Stdout))
}

type gitCommit struct {
	SHA      string   `json:"sha"`
	Short    string   `json:"short"`
	Author   string   `json:"author"`
	Email    string   `json:"email"`
	Time     int64    `json:"time"` // Unix seconds, author date
	Refs     []string `json:"refs,omitempty"`
	Subject  string   `json:"subject"`
	Unpushed bool     `json:"unpushed,omitempty"` // on no remote branch
}

type gitLogHTTPResponse struct {
	Commits []gitCommit `json:"commits"`
	More    bool        `json:"more"`
}

// parseGitLog reads gitLogScript's output.
func parseGitLog(out string) []gitCommit {
	commits := []gitCommit{}
	log, rest, _ := strings.Cut(out, "\x1d")
	unpushed := map[string]bool{}
	for _, sha := range strings.Fields(rest) {
		unpushed[sha] = true
	}
	for _, rec := range strings.Split(log, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		f := strings.Split(rec, "\x1f")
		if len(f) != 7 {
			continue
		}
		c := gitCommit{SHA: f[0], Short: f[1], Author: f[2], Email: f[3], Subject: f[6], Unpushed: unpushed[f[0]]}
		c.Time, _ = strconv.ParseInt(f[4], 10, 64)
		for _, r := range strings.Split(f[5], ", ") {
			if r = strings.TrimSpace(r); r != "" {
				c.Refs = append(c.Refs, r)
			}
		}
		commits = append(commits, c)
	}
	return commits
}

func (s *Server) httpGitLog(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	q := r.URL.Query()
	limit := parseClampedInt(q.Get("limit"), 50, 1, 200)
	skip := parseClampedInt(q.Get("skip"), 0, 0, 1_000_000)
	// With a path, the history of that file, across renames.
	file := ""
	if q.Has("path") {
		p, perr := gitPath(q.Get("path"))
		if perr != nil {
			writeJSONError(w, http.StatusBadRequest, perr.Error())
			return
		}
		file = p
	}
	ref := strings.TrimSpace(q.Get("ref"))
	if strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " \t\n\x00") {
		writeJSONError(w, http.StatusBadRequest, "invalid branch")
		return
	}
	res, err := s.runGit(r.Context(), id, gitLogScript, nil, strconv.Itoa(limit+1), strconv.Itoa(skip), file, ref)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	commits := parseGitLog(res.Stdout)
	more := len(commits) > limit
	if more {
		commits = commits[:limit]
	}
	writeJSON(w, http.StatusOK, gitLogHTTPResponse{Commits: commits, More: more})
}

type gitCommitDetail struct {
	SHA       string   `json:"sha"`
	Author    string   `json:"author"`
	Email     string   `json:"email"`
	Time      int64    `json:"time"`
	Parents   []string `json:"parents"`
	Message   string   `json:"message"`
	Diff      string   `json:"diff"`
	Truncated bool     `json:"truncated,omitempty"`
}

func (s *Server) httpGitShow(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	sha := r.PathValue("sha")
	if len(sha) < 4 || len(sha) > 64 || strings.Trim(sha, "0123456789abcdef") != "" {
		writeJSONError(w, http.StatusBadRequest, "a commit is 4 to 64 lowercase hex digits")
		return
	}
	// With a path, only that file's change in the commit.
	file := ""
	if r.URL.Query().Has("path") {
		p, perr := gitPath(r.URL.Query().Get("path"))
		if perr != nil {
			writeJSONError(w, http.StatusBadRequest, perr.Error())
			return
		}
		file = p
	}
	res, err := s.runGit(r.Context(), id, gitShowScript, nil, sha, file)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	head, diff, _ := strings.Cut(res.Stdout, "\x1d")
	f := strings.SplitN(head, "\x1f", 6)
	if len(f) != 6 {
		writeJSONError(w, http.StatusInternalServerError, "unexpected git show output")
		return
	}
	d := gitCommitDetail{SHA: f[0], Author: f[1], Email: f[2], Parents: strings.Fields(f[4]), Message: strings.TrimRight(f[5], "\n"), Diff: strings.TrimLeft(diff, "\n")}
	d.Time, _ = strconv.ParseInt(f[3], 10, 64)
	d.Truncated = len(diff) >= maxGitDiffBytes
	if d.Parents == nil {
		d.Parents = []string{}
	}
	writeJSON(w, http.StatusOK, d)
}

func hasConflicts(st gitStatus) bool {
	for _, f := range st.Files {
		if f.Kind == "conflict" {
			return true
		}
	}
	return false
}

// gitPRScript asks gh about the pull request for the current branch.
const gitPRScript = gitPrefix + `export GH_PROMPT_DISABLED=1 NO_COLOR=1
command -v gh >/dev/null 2>&1 || { echo "gh is not installed in this box" >&2; exit 3; }
exec gh pr view --json number,url,state,title,isDraft,baseRefName,headRefName,reviewDecision,statusCheckRollup`

type ghCheck struct {
	Typename   string `json:"__typename"`
	Name       string `json:"name"`
	Context    string `json:"context"`
	Status     string `json:"status"`     // CheckRun: QUEUED, IN_PROGRESS, COMPLETED
	Conclusion string `json:"conclusion"` // CheckRun: SUCCESS, FAILURE, NEUTRAL, SKIPPED, ...
	State      string `json:"state"`      // StatusContext: SUCCESS, FAILURE, ERROR, PENDING
}

type ghPR struct {
	Number         int       `json:"number"`
	URL            string    `json:"url"`
	State          string    `json:"state"` // OPEN, CLOSED, MERGED
	Title          string    `json:"title"`
	IsDraft        bool      `json:"isDraft"`
	BaseRefName    string    `json:"baseRefName"`
	HeadRefName    string    `json:"headRefName"`
	ReviewDecision string    `json:"reviewDecision"`
	Checks         []ghCheck `json:"statusCheckRollup"`
}

type prChecks struct {
	Passed  int      `json:"passed"`
	Failed  int      `json:"failed"`
	Pending int      `json:"pending"`
	Failing []string `json:"failing,omitempty"`
}

type prStatus struct {
	Number int      `json:"number"`
	URL    string   `json:"url"`
	State  string   `json:"state"`
	Title  string   `json:"title"`
	Draft  bool     `json:"draft,omitempty"`
	Base   string   `json:"base"`
	Review string   `json:"review,omitempty"`
	Checks prChecks `json:"checks"`
}

func summarizeChecks(cs []ghCheck) prChecks {
	var c prChecks
	for _, k := range cs {
		name := k.Name
		if name == "" {
			name = k.Context
		}
		result := k.Conclusion
		if k.Typename == "StatusContext" || (k.Status == "" && k.State != "") {
			result = k.State
		} else if k.Status != "" && k.Status != "COMPLETED" {
			result = "PENDING"
		}
		switch result {
		case "SUCCESS", "NEUTRAL", "SKIPPED":
			c.Passed++
		case "PENDING", "EXPECTED", "":
			c.Pending++
		default:
			c.Failed++
			c.Failing = append(c.Failing, name)
		}
	}
	return c
}

// httpGitPR is the pull request for the current branch, or null. gh failing
// for any other reason (not installed, not logged in) is reported, not fatal.
// prAnswer is what the PR lookup says: the pull request, or none, and why not.
type prAnswer struct {
	PR    *prStatus `json:"pr"`
	Error string    `json:"error,omitempty"`
	// Cached: from memory, AgeSeconds old; the page asks again for a fresh one.
	Cached     bool  `json:"cached,omitempty"`
	AgeSeconds int64 `json:"age_seconds,omitempty"`
}

type cachedPR struct {
	answer prAnswer
	at     time.Time
}

// prCacheKey names a box's answer for a branch of the request's repository:
// repositories of one box have branches of the same names.
func prCacheKey(ctx context.Context, box, branch string) string {
	return box + "\x00" + cmp.Or(worktreeOf(ctx), repoOf(ctx)) + "\x00" + branch
}

// forgetPR drops a box's remembered PR answers (after a push or a new PR).
func (s *Server) forgetPR(box string) {
	s.prCache.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), box+"\x00") {
			s.prCache.Delete(k)
		}
		return true
	})
}

// lookupPR asks gh in the box about the current branch's pull request. gh
// starting and GitHub answering take a second or more, so the answer is
// remembered per box and branch.
func (s *Server) lookupPR(ctx context.Context, id, branch string) (prAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := s.runGit(ctx, id, gitPRScript, nil)
	var a prAnswer
	if err != nil {
		var ge *gitError
		if !errors.As(err, &ge) {
			return a, err
		}
		if !strings.Contains(ge.msg, "no pull requests found") && !strings.Contains(ge.msg, "no open pull requests") {
			a.Error = ge.msg
		}
	} else {
		var pr ghPR
		if err := json.Unmarshal([]byte(res.Stdout), &pr); err != nil {
			a.Error = "unexpected gh output"
		} else {
			a.PR = &prStatus{
				Number: pr.Number, URL: pr.URL, State: pr.State, Title: pr.Title, Draft: pr.IsDraft,
				Base: pr.BaseRefName, Review: pr.ReviewDecision, Checks: summarizeChecks(pr.Checks),
			}
		}
	}
	if branch != "" {
		s.prCache.Store(prCacheKey(ctx, id, branch), cachedPR{answer: a, at: time.Now()})
	}
	return a, nil
}

// httpGitPR is the pull request for the current branch, or null. gh failing
// for any other reason (not installed, not logged in) is reported, not fatal.
// With cached=1 and a remembered answer for ?branch, that answer comes back at
// once (marked cached) and the page asks again for a fresh one.
func (s *Server) httpGitPR(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	q := r.URL.Query()
	branch := strings.TrimSpace(q.Get("branch"))
	if q.Get("cached") == "1" && branch != "" {
		if v, ok := s.prCache.Load(prCacheKey(r.Context(), id, branch)); ok {
			c := v.(cachedPR)
			a := c.answer
			a.Cached, a.AgeSeconds = true, int64(time.Since(c.at).Seconds())
			writeJSON(w, http.StatusOK, a)
			return
		}
	}
	if !s.checkNoWake(w, r, id) {
		return
	}
	a, err := s.lookupPR(r.Context(), id, branch)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// parseBranches reads gitBranchesScript: local branches, then origin's that no
// local branch tracks or shares a name with.
func parseBranches(out string) []gitBranch {
	local := []gitBranch{}
	var remote []string
	have := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(line, "\t", 5)
		if len(f) < 2 || f[1] == "" {
			continue
		}
		switch f[0] {
		case "L":
			b := gitBranch{Name: f[1]}
			if len(f) > 2 {
				b.Upstream = f[2]
			}
			if len(f) > 3 {
				b.Track = f[3]
			}
			if len(f) > 4 {
				b.Worktree = f[4]
			}
			local = append(local, b)
			have[b.Name] = true
			if b.Upstream != "" {
				have[b.Upstream] = true
			}
		case "R":
			// origin/HEAD is an alias, and "origin" alone is how it's shortened.
			if strings.HasSuffix(f[1], "/HEAD") || !strings.Contains(f[1], "/") {
				continue
			}
			remote = append(remote, f[1])
		}
	}
	for _, r := range remote {
		_, short, _ := strings.Cut(r, "/")
		if have[r] || have[short] {
			continue
		}
		local = append(local, gitBranch{Name: r, Remote: true})
	}
	return local
}

type gitStash struct {
	Index   int    `json:"index"`
	Message string `json:"message"`
	Time    int64  `json:"time"`
}

func parseStashes(out string) []gitStash {
	stashes := []gitStash{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(line, "\x1f", 3)
		if len(f) != 3 {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(f[0], "stash@{"), "}"))
		if err != nil {
			continue
		}
		t, _ := strconv.ParseInt(f[2], 10, 64)
		stashes = append(stashes, gitStash{Index: n, Message: f[1], Time: t})
	}
	return stashes
}

func (s *Server) httpGitStashes(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	res, err := s.runGit(r.Context(), id, gitStashListScript, nil)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, parseStashes(res.Stdout))
}

func (s *Server) httpGitStashShow(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid stash index")
		return
	}
	res, err := s.runGit(r.Context(), id, gitStashShowScript, nil, strconv.Itoa(n))
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, gitDiffHTTPResponse{Diff: res.Stdout, Truncated: len(res.Stdout) >= maxGitDiffBytes})
}

// maxBlobBytes bounds an image shown in a diff.
const maxBlobBytes = 10 << 20

// gitBlobScript prints the blob $1 (rev:path) when it is no larger than $2.
const gitBlobScript = gitPrefix + `size=$(git cat-file -s "$1" 2>/dev/null) || { echo "not in that version" >&2; exit 2; }
[ "$size" -le "$2" ] || { echo "too large to preview" >&2; exit 2; }
exec git cat-file blob "$1"`

var imageTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".avif": "image/avif", ".bmp": "image/bmp", ".ico": "image/x-icon",
	".svg": "image/svg+xml",
}

// blobRev checks a version name from the browser: worktree, index, HEAD, a
// commit (optionally ^ or ^N for a parent), or a stash (optionally ^N).
func blobRev(rev string) bool {
	switch rev {
	case "worktree", "index", "HEAD":
		return true
	}
	base, parent, _ := strings.Cut(rev, "^")
	if parent != "" && strings.Trim(parent, "0123456789") != "" {
		return false
	}
	if strings.HasPrefix(base, "stash@{") && strings.HasSuffix(base, "}") {
		n := strings.TrimSuffix(strings.TrimPrefix(base, "stash@{"), "}")
		return n != "" && strings.Trim(n, "0123456789") == ""
	}
	return len(base) >= 4 && len(base) <= 64 && strings.Trim(base, "0123456789abcdef") == ""
}

// httpGitBlob is an image file as one version of the repository has it, for
// previews in diffs. Only image types; served so an SVG can't script the console.
func (s *Server) httpGitBlob(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	q := r.URL.Query()
	rev := q.Get("rev")
	p, err := gitPath(q.Get("path"))
	if err != nil || !blobRev(rev) {
		writeJSONError(w, http.StatusBadRequest, "invalid rev or path")
		return
	}
	ctype, ok := imageTypes[strings.ToLower(path.Ext(p))]
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "only images are previewed")
		return
	}
	var data []byte
	if rev == "worktree" {
		abs, rel, perr := workspacePath(path.Join(cmp.Or(worktreeOf(r.Context()), repoOf(r.Context())), p))
		if perr != nil {
			writeJSONError(w, http.StatusBadRequest, perr.Error())
			return
		}
		f, body, rerr := s.readWorkspaceFile(r.Context(), id, abs, rel, maxBlobBytes)
		if rerr != nil {
			writeWSError(w, rerr)
			return
		}
		if f.TooLarge {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "too large to preview")
			return
		}
		data = body
	} else {
		obj := rev + ":" + p
		if rev == "index" {
			obj = ":" + p
		}
		res, gerr := s.runGit(r.Context(), id, gitBlobScript, nil, obj, strconv.Itoa(maxBlobBytes))
		if gerr != nil {
			writeGitErr(w, gerr)
			return
		}
		data = []byte(res.Stdout)
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type blameLine struct {
	SHA  string `json:"sha"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type blameCommit struct {
	Author  string `json:"author"`
	Time    int64  `json:"time"`
	Summary string `json:"summary"`
}

type gitBlameHTTPResponse struct {
	Path    string                 `json:"path"`
	Rev     string                 `json:"rev"`
	Lines   []blameLine            `json:"lines"`
	Commits map[string]blameCommit `json:"commits"`
}

// parseBlame reads git blame --porcelain: a header per line ("sha orig final
// [count]"), the commit's details the first time it appears, then the line
// after a tab.
func parseBlame(out string) ([]blameLine, map[string]blameCommit) {
	lines := []blameLine{}
	commits := map[string]blameCommit{}
	var sha string
	var final int
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "\t") {
			lines = append(lines, blameLine{SHA: sha, Line: final, Text: l[1:]})
			continue
		}
		f := strings.Fields(l)
		if len(f) >= 3 && len(f[0]) == 40 && strings.Trim(f[0], "0123456789abcdef") == "" {
			sha = f[0]
			final, _ = strconv.Atoi(f[2])
			if _, ok := commits[sha]; !ok {
				commits[sha] = blameCommit{}
			}
			continue
		}
		key, val, _ := strings.Cut(l, " ")
		c := commits[sha]
		switch key {
		case "author":
			c.Author = val
		case "author-time":
			c.Time, _ = strconv.ParseInt(val, 10, 64)
		case "summary":
			c.Summary = val
		default:
			continue
		}
		commits[sha] = c
	}
	return lines, commits
}

func (s *Server) httpGitBlame(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	q := r.URL.Query()
	p, err := gitPath(q.Get("path"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// No rev: the file as it is now, uncommitted lines included.
	rev := q.Get("rev")
	if rev != "" && rev != "HEAD" && (len(rev) < 4 || len(rev) > 64 || strings.Trim(rev, "0123456789abcdef") != "") {
		writeJSONError(w, http.StatusBadRequest, "rev is empty, HEAD or a commit")
		return
	}
	res, err := s.runGit(r.Context(), id, gitBlameScript, nil, rev, p)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	lines, commits := parseBlame(res.Stdout)
	writeJSON(w, http.StatusOK, gitBlameHTTPResponse{Path: p, Rev: rev, Lines: lines, Commits: commits})
}

// gitTextHTTPResponse holds one of: the file's text, binary, or too_large.
type gitTextHTTPResponse struct {
	Content  *string `json:"content,omitempty"`
	Binary   bool    `json:"binary,omitempty"`
	TooLarge bool    `json:"too_large,omitempty"`
}

// maxTextVersion bounds a whole file fetched to colour a diff.
const maxTextVersion = 1 << 20

// httpGitText is a text file as one version of the repository has it, so the
// diff viewer can colour whole files (comments and strings across lines).
func (s *Server) httpGitText(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	q := r.URL.Query()
	rev := q.Get("rev")
	p, err := gitPath(q.Get("path"))
	if err != nil || !blobRev(rev) {
		writeJSONError(w, http.StatusBadRequest, "invalid rev or path")
		return
	}
	var data []byte
	if rev == "worktree" {
		abs, rel, perr := workspacePath(path.Join(cmp.Or(worktreeOf(r.Context()), repoOf(r.Context())), p))
		if perr != nil {
			writeJSONError(w, http.StatusBadRequest, perr.Error())
			return
		}
		f, body, rerr := s.readWorkspaceFile(r.Context(), id, abs, rel, maxTextVersion)
		if rerr != nil {
			writeWSError(w, rerr)
			return
		}
		if f.TooLarge {
			writeJSON(w, http.StatusOK, gitTextHTTPResponse{TooLarge: true})
			return
		}
		data = body
	} else {
		obj := rev + ":" + p
		if rev == "index" {
			obj = ":" + p
		}
		res, gerr := s.runGit(r.Context(), id, gitBlobScript, nil, obj, strconv.Itoa(maxTextVersion))
		if gerr != nil {
			var ge *gitError
			if errors.As(gerr, &ge) && strings.Contains(ge.msg, "too large") {
				writeJSON(w, http.StatusOK, gitTextHTTPResponse{TooLarge: true})
				return
			}
			writeGitErr(w, gerr)
			return
		}
		data = []byte(res.Stdout)
	}
	if looksBinary(data) {
		writeJSON(w, http.StatusOK, gitTextHTTPResponse{Binary: true})
		return
	}
	text := string(data)
	writeJSON(w, http.StatusOK, gitTextHTTPResponse{Content: &text})
}

const maxApplyPatch = 2 << 20

type gitApplyHTTPResponse struct {
	Status gitStatus `json:"status"`
}

type gitApplyRequest struct {
	Repo  string `json:"repo,omitempty"`
	Patch string `json:"patch"`
	// Target is "index" (stage or unstage) or "worktree" (discard).
	Target  string `json:"target"`
	Reverse bool   `json:"reverse"`
}

// gitApplyScript applies the patch on stdin to the index ($1 = "--cached") or
// the working tree, reversed when $2 = "-R". git apply checks every context
// line, so a patch made from a diff that's since gone stale is refused whole.
const gitApplyScript = gitPrefix + `exec git apply $1 $2 --recount --whitespace=nowarn -`

// httpGitApply stages, unstages or discards part of a file: the hunks or lines
// the browser picked, as a patch built from the diff it showed.
func (s *Server) httpGitApply(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	req, err := decodeBody[gitApplyRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Patch) > maxApplyPatch || !strings.HasPrefix(req.Patch, "diff --git ") {
		writeJSONError(w, http.StatusBadRequest, "not a patch")
		return
	}
	// Only content changes to existing files: no mode changes, renames, new or
	// deleted files, or binary patches, which whole-file actions cover.
	for _, l := range strings.Split(req.Patch, "\n") {
		for _, bad := range []string{"new file mode", "deleted file mode", "old mode", "new mode", "rename from", "rename to", "copy from", "copy to", "GIT binary patch", "Binary files"} {
			if strings.HasPrefix(l, bad) {
				writeJSONError(w, http.StatusBadRequest, "partial staging is for changed lines in existing files")
				return
			}
		}
	}
	cached := ""
	switch req.Target {
	case "index":
		cached = "--cached"
	case "worktree":
		if !req.Reverse {
			writeJSONError(w, http.StatusBadRequest, "the working tree only takes reversed patches (discard)")
			return
		}
	default:
		writeJSONError(w, http.StatusBadRequest, "target is index or worktree")
		return
	}
	reverse := ""
	if req.Reverse {
		reverse = "-R"
	}
	if _, err := s.runGit(r.Context(), id, gitApplyScript, []byte(req.Patch), cached, reverse); err != nil {
		var ge *gitError
		if errors.As(err, &ge) {
			writeJSONErrorCode(w, http.StatusConflict, "stale",
				"the file changed since this diff was loaded; refresh and try again ("+firstLine(ge.msg)+")")
			return
		}
		writeErr(w, err)
		return
	}
	s.store.event(id, "git", "apply")
	st, err := s.gitStatusOf(r.Context(), id)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, gitApplyHTTPResponse{Status: st})
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

func isCommitHash(s string) bool {
	return len(s) >= 4 && len(s) <= 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// httpGitCompare is the diff between two commits, from (older) to to.
func (s *Server) httpGitCompare(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	from, to := r.URL.Query().Get("from"), r.URL.Query().Get("to")
	if !isCommitHash(from) || !isCommitHash(to) {
		writeJSONError(w, http.StatusBadRequest, "from and to are commits (4 to 64 lowercase hex digits)")
		return
	}
	res, err := s.runGit(r.Context(), id, gitCompareScript, nil, from, to)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, gitDiffHTTPResponse{Diff: res.Stdout, Truncated: len(res.Stdout) >= maxGitDiffBytes})
}
