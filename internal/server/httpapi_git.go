package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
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

// gitPrefix runs git in /workspace without prompts, optional index locks, or
// pathspec magic; the arguments follow.
const gitPrefix = `cd /workspace 2>/dev/null || { echo "this box has no /workspace" >&2; exit 44; }
export GIT_TERMINAL_PROMPT=0 GIT_OPTIONAL_LOCKS=0 GIT_LITERAL_PATHSPECS=1
`

const (
	gitPlainScript = gitPrefix + `exec git "$@"`
	// Unstaging before the first commit has no HEAD to reset to.
	gitUnstageScript = gitPrefix + `if git rev-parse -q --verify HEAD >/dev/null; then exec git reset -q -- "$@"; else exec git rm -q --cached -r -- "$@"; fi`
	// A branch name is checked by git itself before it's used.
	gitBranchScript = gitPrefix + `git check-ref-format --branch "$1" >/dev/null 2>&1 || { echo "invalid branch name: $1" >&2; exit 2; }
exec git switch -c "$1"`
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
	gitLogScript = gitPrefix + `git rev-parse -q --verify HEAD >/dev/null || exit 0
git log -n "$1" --skip="$2" --format='%H%x1f%h%x1f%an%x1f%ae%x1f%at%x1f%D%x1f%s%x1e' HEAD
printf '\035'
git rev-list -n 1000 HEAD --not --remotes`
	// One commit: its header, a group separator, then its patch.
	gitShowScript = gitPrefix + `git cat-file -e "$1^{commit}" 2>/dev/null || { echo "no commit $1" >&2; exit 2; }
git show -s --format='%H%x1f%an%x1f%ae%x1f%at%x1f%P%x1f%B' "$1"
printf '\035'
git show --format= --no-ext-diff --no-textconv -M --stat --patch "$1" | head -c 2097152`
	gitBranchesScript = gitPrefix + `exec git for-each-ref --format='%(refname:short)%09%(upstream:short)%09%(upstream:track)' refs/heads`
	// The commits a pull request from HEAD into $1 would hold, oldest first:
	// subject, unit separator, body, record separator. Against origin's copy of
	// the base when there is one.
	gitPRCommitsScript = gitPrefix + `ref=origin/$1
git rev-parse -q --verify "$ref^{commit}" >/dev/null || ref=$1
git rev-parse -q --verify "$ref^{commit}" >/dev/null || exit 0
exec git log --reverse --format='%s%x1f%b%x1e' "$ref..HEAD"`
)

func (s *Server) registerGitRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/boxes/{id}/git/status", s.withBoxAuth("boxes:read", s.httpGitStatus))
	mux.HandleFunc("GET /v1/boxes/{id}/git/diff", s.withBoxAuth("boxes:read", s.httpGitDiff))
	mux.HandleFunc("GET /v1/boxes/{id}/git/branches", s.withBoxAuth("boxes:read", s.httpGitBranches))
	mux.HandleFunc("GET /v1/boxes/{id}/git/pr-draft", s.withBoxAuth("boxes:read", s.httpGitPRDraft))
	mux.HandleFunc("GET /v1/boxes/{id}/git/log", s.withBoxAuth("boxes:read", s.httpGitLog))
	mux.HandleFunc("GET /v1/boxes/{id}/git/commits/{sha}", s.withBoxAuth("boxes:read", s.httpGitShow))
	mux.HandleFunc("POST /v1/boxes/{id}/git/{op}", s.withBoxAuth("exec", s.httpGitAction))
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

type gitStatus struct {
	Branch    string    `json:"branch,omitempty"`
	Detached  bool      `json:"detached,omitempty"`
	Unborn    bool      `json:"unborn,omitempty"`
	Commit    string    `json:"commit,omitempty"`
	Upstream  string    `json:"upstream,omitempty"`
	Ahead     int       `json:"ahead"`
	Behind    int       `json:"behind"`
	Base      string    `json:"base,omitempty"` // the box's default branch
	Files     []gitFile `json:"files"`
	Truncated bool      `json:"truncated,omitempty"`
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
	argv := append([]string{"sh", "-c", script, "sh"}, args...)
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

func (s *Server) gitStatusOf(ctx context.Context, id string) (gitStatus, error) {
	res, err := s.runGit(ctx, id, gitPlainScript, nil, "status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all")
	if err != nil {
		return gitStatus{}, err
	}
	st := parseGitStatus(res.Stdout)
	if b, err := s.store.box(id); err == nil {
		st.Base = b.Base
	}
	return st, nil
}

func (s *Server) httpGitStatus(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	st, err := s.gitStatusOf(r.Context(), id)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) httpGitDiff(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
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
	writeJSON(w, http.StatusOK, map[string]any{
		"diff":      res.Stdout,
		"truncated": len(res.Stdout) >= maxGitDiffBytes,
	})
}

type gitBranch struct {
	Name     string `json:"name"`
	Upstream string `json:"upstream,omitempty"`
	Track    string `json:"track,omitempty"` // "[ahead 1, behind 2]", "[gone]"
}

func (s *Server) httpGitBranches(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	res, err := s.runGit(r.Context(), id, gitBranchesScript, nil)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	out := []gitBranch{}
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 3)
		b := gitBranch{Name: f[0]}
		if len(f) > 1 {
			b.Upstream = f[1]
		}
		if len(f) > 2 {
			b.Track = f[2]
		}
		out = append(out, b)
	}
	writeJSON(w, http.StatusOK, out)
}

// gitPath checks a repository-relative path from the browser.
func gitPath(p string) (string, error) {
	if p == "" {
		return "", errors.New("path is required")
	}
	if strings.ContainsRune(p, 0) {
		return "", errors.New("invalid path")
	}
	if _, _, err := workspacePath(p); err != nil {
		return "", err
	}
	return p, nil
}

type gitActionRequest struct {
	Paths   []string `json:"paths"`
	All     bool     `json:"all"`
	Message string   `json:"message"`
	Branch  string   `json:"branch"`
}

func (s *Server) httpGitAction(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	op := r.PathValue("op")
	if !s.checkNoWake(w, r, id) {
		return
	}
	var req gitActionRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	paths := func() ([]string, bool) {
		if req.All {
			return []string{"."}, true
		}
		if len(req.Paths) == 0 {
			writeJSONError(w, http.StatusBadRequest, "paths or all is required")
			return nil, false
		}
		out := make([]string, 0, len(req.Paths))
		for _, p := range req.Paths {
			c, err := gitPath(p)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return nil, false
			}
			out = append(out, c)
		}
		return out, true
	}
	branchName := func() (string, bool) {
		b := strings.TrimSpace(req.Branch)
		if b == "" || strings.HasPrefix(b, "-") || strings.ContainsAny(b, " \t\n\x00") {
			writeJSONError(w, http.StatusBadRequest, "invalid branch name")
			return "", false
		}
		return b, true
	}

	ctx := r.Context()
	var (
		res execHTTPResponse
		err error
	)
	switch op {
	case "stage":
		ps, ok := paths()
		if !ok {
			return
		}
		res, err = s.runGit(ctx, id, gitPlainScript, nil, append([]string{"add", "-A", "--"}, ps...)...)
	case "unstage":
		ps, ok := paths()
		if !ok {
			return
		}
		res, err = s.runGit(ctx, id, gitUnstageScript, nil, ps...)
	case "discard":
		// Unstaged edits to tracked files go back to the staged (or committed)
		// version; untracked files are deleted. Both are confirmed in the UI.
		ps, ok := paths()
		if !ok {
			return
		}
		st, serr := s.gitStatusOf(ctx, id)
		if serr != nil {
			writeGitErr(w, serr)
			return
		}
		untracked := map[string]bool{}
		for _, f := range st.Files {
			if f.Kind == "untracked" {
				untracked[f.Path] = true
			}
		}
		var tracked, fresh []string
		for _, p := range ps {
			if p == "." {
				tracked = append(tracked, p)
			} else if untracked[p] {
				fresh = append(fresh, p)
			} else {
				tracked = append(tracked, p)
			}
		}
		if len(tracked) > 0 {
			if res, err = s.runGit(ctx, id, gitPlainScript, nil, append([]string{"checkout", "--"}, tracked...)...); err != nil {
				break
			}
		}
		if len(fresh) > 0 {
			res, err = s.runGit(ctx, id, gitPlainScript, nil, append([]string{"clean", "-f", "-q", "--"}, fresh...)...)
		}
	case "commit":
		msg := strings.TrimSpace(req.Message)
		if msg == "" {
			writeJSONError(w, http.StatusBadRequest, "a commit message is required")
			return
		}
		if len(msg) > maxCommitMessage {
			writeJSONError(w, http.StatusBadRequest, "the commit message is too long")
			return
		}
		res, err = s.runGit(ctx, id, gitPlainScript, []byte(msg+"\n"), "commit", "-q", "-F", "-")
	case "branch":
		b, ok := branchName()
		if !ok {
			return
		}
		res, err = s.runGit(ctx, id, gitBranchScript, nil, b)
	case "switch":
		b, ok := branchName()
		if !ok {
			return
		}
		res, err = s.runGit(ctx, id, gitSwitchScript, nil, b)
	case "fetch":
		res, err = s.runGit(ctx, id, gitPlainScript, nil, "fetch", "-q", "--prune")
	case "pull":
		res, err = s.runGit(ctx, id, gitPlainScript, nil, "pull", "-q", "--ff-only")
	case "push":
		// Never forced; the current branch to its name on origin, tracked after.
		res, err = s.runGit(ctx, id, gitPlainScript, nil, "push", "-u", "origin", "HEAD")
	default:
		writeJSONError(w, http.StatusNotFound, "unknown git action "+strconv.Quote(op))
		return
	}
	if err != nil {
		writeGitErr(w, err)
		return
	}
	s.store.event(id, "git", op)
	st, err := s.gitStatusOf(ctx, id)
	if err != nil {
		writeGitErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": st, "output": strings.TrimSpace(res.Stdout + res.Stderr)})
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
	if !s.checkNoWake(w, r, id) {
		return
	}
	base := strings.TrimSpace(r.URL.Query().Get("base"))
	if base == "" {
		if b, err := s.store.box(id); err == nil {
			base = b.Base
		}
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
	if !s.checkNoWake(w, r, id) {
		return
	}
	q := r.URL.Query()
	limit := parseClampedInt(q.Get("limit"), 50, 1, 200)
	skip := parseClampedInt(q.Get("skip"), 0, 0, 1_000_000)
	res, err := s.runGit(r.Context(), id, gitLogScript, nil, strconv.Itoa(limit+1), strconv.Itoa(skip))
	if err != nil {
		writeGitErr(w, err)
		return
	}
	commits := parseGitLog(res.Stdout)
	more := len(commits) > limit
	if more {
		commits = commits[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{"commits": commits, "more": more})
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
	if !s.checkNoWake(w, r, id) {
		return
	}
	sha := r.PathValue("sha")
	if len(sha) < 4 || len(sha) > 64 || strings.Trim(sha, "0123456789abcdef") != "" {
		writeJSONError(w, http.StatusBadRequest, "a commit is 4 to 64 lowercase hex digits")
		return
	}
	res, err := s.runGit(r.Context(), id, gitShowScript, nil, sha)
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
