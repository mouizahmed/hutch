package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
)

// Worktrees: more checkouts of the box's repository, each on its own branch,
// under /workspace/.hutch/worktrees (kept out of the main checkout's status by
// .git/info/exclude). Every Git route takes ?wt=<folder relative to /workspace>
// to work in one; the default is the main checkout. Threads can start in one
// too, so two agents in one box can work on two branches with one set of
// services and caches.
//
// A box with several repositories takes ?repo=<path> (or "repo" in a POST
// body) for which one; without it, the one at /workspace, else the first.

const worktreesDir = ".hutch/worktrees"

type worktreeKey struct{}

// worktreeOf is the worktree a Git request works in: "" for the main checkout.
func worktreeOf(ctx context.Context) string {
	wt, _ := ctx.Value(worktreeKey{}).(string)
	return wt
}

type repoKey struct{}

// repoOf is the repository a Git request works in: "" for /workspace itself.
func repoOf(ctx context.Context) string {
	repo, _ := ctx.Value(repoKey{}).(string)
	return repo
}

// worktreeArgv runs argv with $HUTCH_WT and $HUTCH_REPO set as the request
// names them; gitCd reads them.
func worktreeArgv(ctx context.Context, argv []string) []string {
	var env []string
	if wt := worktreeOf(ctx); wt != "" {
		env = append(env, "HUTCH_WT="+wt)
	}
	if repo := repoOf(ctx); repo != "" {
		env = append(env, "HUTCH_REPO="+repo)
	}
	if env == nil {
		return argv
	}
	return append(append([]string{"env"}, env...), argv...)
}

// folderParam checks a folder from the browser, named what: relative to
// /workspace and within it as written (gitCd checks where it resolves). "" is
// /workspace itself.
func folderParam(what, v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	if strings.HasPrefix(v, "/") || strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\x00\n\r") {
		return "", errors.New(what + " is a folder relative to /workspace")
	}
	c := path.Clean(v)
	if c == "." {
		return "", nil
	}
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", errors.New(what + " is outside /workspace")
	}
	return c, nil
}

// gitAuth is withBoxAuth plus the request's worktree (?wt=) and repository
// (?repo=).
func (s *Server) gitAuth(scope string, fn authedHandler) http.HandlerFunc {
	return s.withBoxAuth(scope, func(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
		wt, err := folderParam("wt", r.URL.Query().Get("wt"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		raw := r.URL.Query().Get("repo")
		if raw == "" && r.Method == http.MethodPost {
			raw = bodyRepo(r)
		}
		repo, err := folderParam("repo", raw)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		// A box without a repository at /workspace works in its first.
		if raw == "" && wt == "" {
			if m, err := s.store.meta(r.PathValue("id")); err == nil && m.environment != "" {
				if repos, _, err := s.checkoutRepos(m.environment, m.commits); err == nil && len(repos) > 0 && repos[0].Path != api.RootPath {
					repo = repos[0].Path
				}
			}
		}
		ctx := context.WithValue(r.Context(), worktreeKey{}, wt)
		fn(w, r.WithContext(context.WithValue(ctx, repoKey{}, repo)), tok)
	})
}

// bodyRepo is the "repo" of a JSON request body, which is left to be read again.
func bodyRepo(r *http.Request) string {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxHTTPJSONBodyBytes+1))
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(data))
	var v struct {
		Repo string `json:"repo"`
	}
	if err != nil || json.Unmarshal(data, &v) != nil {
		return ""
	}
	return v.Repo
}

type gitWorktree struct {
	// Path is the folder relative to /workspace; "" for the main checkout.
	Path string `json:"path"`
	Abs  string `json:"abs"`
	Main bool   `json:"main,omitempty"`
	// Outside: not within /workspace (an agent app's own worktree folder, say),
	// so listed but not opened here.
	Outside  bool   `json:"outside,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Head     string `json:"head,omitempty"`
	Detached bool   `json:"detached,omitempty"`
	Locked   bool   `json:"locked,omitempty"`
	// Prunable: its folder is gone; removing it forgets it.
	Prunable bool `json:"prunable,omitempty"`
	// Changes counts changed and untracked files; -1 when its folder is missing.
	Changes int `json:"changes"`
}

const (
	// /workspace's real path, git's list, then each one's change count.
	gitWorktreesScript = gitPrefix + `printf '%s\n' "$ws"
printf '\035'
git worktree list --porcelain || exit $?
printf '\035'
git worktree list --porcelain | sed -n 's/^worktree //p' | while IFS= read -r p; do
  if [ -d "$p" ]; then git -C "$p" status --porcelain 2>/dev/null | wc -l; else echo -1; fi
done`
	// $1 branch, $2 "new" to create it (from $3, default HEAD), $4 folder name.
	// An existing local branch is checked out; one only on origin gets a local
	// branch tracking it. Prints the folder.
	gitWorktreeAddScript = gitPrefix + `git check-ref-format --branch "$1" >/dev/null 2>&1 || { echo "invalid branch name: $1" >&2; exit 2; }
d=` + worktreesDir + `/$4; n=2
while [ -e "$d" ]; do d=` + worktreesDir + `/$4-$n; n=$((n+1)); done
ex=$(git rev-parse --git-path info/exclude) && mkdir -p "$(dirname "$ex")" && { grep -qxF /` + worktreesDir + `/ "$ex" 2>/dev/null || echo /` + worktreesDir + `/ >>"$ex"; }
if git show-ref -q --verify "refs/heads/$1"; then
  [ "$2" = new ] && { echo "a branch named $1 already exists; open it in a worktree instead" >&2; exit 2; }
  git worktree add -q "$d" "$1" || exit $?
elif [ "$2" = new ]; then
  start=${3:-HEAD}
  git rev-parse -q --verify "$start^{commit}" >/dev/null || { echo "no commit or branch $start" >&2; exit 2; }
  git worktree add -q --no-track -b "$1" "$d" "$start" || exit $?
elif git show-ref -q --verify "refs/remotes/origin/$1"; then
  git worktree add -q --track -b "$1" "$d" "origin/$1" || exit $?
else
  echo "no branch $1" >&2; exit 2
fi
printf '%s' "${HUTCH_REPO:+$HUTCH_REPO/}$d"`
	// $1 the folder, under /workspace; $2 non-empty to remove it with uncommitted work. A folder
	// that's already gone is pruned from git's list.
	gitWorktreeRemoveScript = gitPrefix + `if [ ! -e "$ws/$1" ]; then exec git worktree prune; fi
exec git worktree remove ${2:+--force} "$ws/$1"`
)

// parseWorktrees reads git worktree list --porcelain, with each one's change
// count, naming folders relative to the roots /workspace goes by.
func parseWorktrees(list, counts string, roots []string) []gitWorktree {
	var out []gitWorktree
	var cur *gitWorktree
	for _, line := range strings.Split(list, "\n") {
		key, val, _ := strings.Cut(line, " ")
		switch key {
		case "worktree":
			out = append(out, gitWorktree{Abs: val, Changes: -1})
			cur = &out[len(out)-1]
		case "HEAD":
			if cur != nil {
				cur.Head = val
			}
		case "branch":
			if cur != nil {
				cur.Branch = strings.TrimPrefix(val, "refs/heads/")
			}
		case "detached":
			if cur != nil {
				cur.Detached = true
			}
		case "locked":
			if cur != nil {
				cur.Locked = true
			}
		case "prunable":
			if cur != nil {
				cur.Prunable = true
			}
		}
	}
	ns := strings.Fields(counts)
	for i := range out {
		if i < len(ns) {
			if n, err := strconv.Atoi(ns[i]); err == nil {
				out[i].Changes = n
			}
		}
		if i == 0 {
			out[i].Main = true
			continue
		}
		out[i].Outside = true
		for _, root := range roots {
			if root != "" && root != "/" && strings.HasPrefix(out[i].Abs, root+"/") {
				out[i].Path, out[i].Outside = strings.TrimPrefix(out[i].Abs, root+"/"), false
				break
			}
		}
	}
	return out
}

func (s *Server) gitWorktrees(ctx context.Context, id string) ([]gitWorktree, error) {
	res, err := s.runGit(ctx, id, gitWorktreesScript, nil)
	if err != nil {
		return nil, err
	}
	parts := strings.SplitN(res.Stdout, "\x1d", 3)
	for len(parts) < 3 {
		parts = append(parts, "")
	}
	roots := []string{strings.TrimSpace(parts[0]), workspace}
	if b, err := s.store.box(id); err == nil && b.Path != "" {
		roots = append(roots, b.Path)
	}
	return parseWorktrees(parts[1], parts[2], roots), nil
}

// mainCheckout runs a request's git in the main checkout, whatever ?wt= says:
// worktrees are listed, added and removed from there.
func mainCheckout(ctx context.Context) context.Context {
	return context.WithValue(ctx, worktreeKey{}, "")
}

func (s *Server) httpGitWorktrees(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	list, err := s.gitWorktrees(mainCheckout(r.Context()), id)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// worktreeFolder names a worktree's folder after its branch.
func worktreeFolder(branch string) string {
	var b strings.Builder
	for _, r := range branch {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	n := strings.Trim(b.String(), ".-")
	if len(n) > 60 {
		n = strings.Trim(n[:60], ".-")
	}
	if n == "" {
		n = "worktree"
	}
	return n
}

type gitWorktreeAddHTTPResponse struct {
	Path      string        `json:"path"`
	Worktrees []gitWorktree `json:"worktrees"`
}

type gitWorktreesHTTPResponse struct {
	Worktrees []gitWorktree `json:"worktrees"`
}

type worktreeAddRequest struct {
	Repo   string `json:"repo,omitempty"`
	Branch string `json:"branch"`
	// Create makes Branch, starting at From (a branch or commit; default HEAD).
	Create bool   `json:"create"`
	From   string `json:"from"`
}

func (s *Server) httpGitWorktreeAdd(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	req, err := decodeBody[worktreeAddRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	branch, from := strings.TrimSpace(req.Branch), strings.TrimSpace(req.From)
	bad := func(v string) bool { return strings.HasPrefix(v, "-") || strings.ContainsAny(v, " \t\n\r\x00") }
	if branch == "" || bad(branch) {
		writeJSONError(w, http.StatusBadRequest, "invalid branch name")
		return
	}
	if bad(from) {
		writeJSONError(w, http.StatusBadRequest, "invalid starting point")
		return
	}
	mode := ""
	if req.Create {
		mode = "new"
	}
	ctx := mainCheckout(r.Context())
	res, err := s.runGit(ctx, id, gitWorktreeAddScript, nil, branch, mode, from, worktreeFolder(branch))
	if err != nil {
		writeGitErr(w, err)
		return
	}
	list, err := s.gitWorktrees(ctx, id)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, gitWorktreeAddHTTPResponse{Path: strings.TrimSpace(res.Stdout), Worktrees: list})
}

type worktreeRemoveRequest struct {
	Repo string `json:"repo,omitempty"`
	Path string `json:"path"`
	// Force removes it even with uncommitted changes, which are lost.
	Force bool `json:"force"`
}

func (s *Server) httpGitWorktreeRemove(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	req, err := decodeBody[worktreeRemoveRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := folderParam("wt", req.Path)
	if err != nil || p == "" {
		writeJSONError(w, http.StatusBadRequest, "path is a worktree's folder relative to /workspace, not the main checkout")
		return
	}
	force := ""
	if req.Force {
		force = "1"
	}
	ctx := mainCheckout(r.Context())
	if _, err := s.runGit(ctx, id, gitWorktreeRemoveScript, nil, p, force); err != nil {
		writeGitErr(w, err)
		return
	}
	list, err := s.gitWorktrees(ctx, id)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, gitWorktreesHTTPResponse{Worktrees: list})
}
