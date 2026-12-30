package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestParseGitStatus(t *testing.T) {
	out := strings.Join([]string{
		"# branch.oid 1234abcd",
		"# branch.head hutch/b1",
		"# branch.upstream origin/hutch/b1",
		"# branch.ab +2 -1",
		"1 M. N... 100644 100644 100644 aaa bbb staged.go",
		"1 .M N... 100644 100644 100644 aaa aaa a file with spaces.go",
		"2 R. N... 100644 100644 100644 aaa aaa R100 new name.go", "old name.go",
		"u UU N... 100644 100644 100644 100644 a b c both.go",
		"? -leading-dash.txt",
		"",
	}, "\x00")
	st := parseGitStatus(out)
	if st.Branch != "hutch/b1" || st.Upstream != "origin/hutch/b1" || st.Ahead != 2 || st.Behind != 1 || st.Commit != "1234abcd" {
		t.Fatalf("branch = %+v", st)
	}
	want := []gitFile{
		{Path: "staged.go", Index: "M", Worktree: ".", Kind: "changed"},
		{Path: "a file with spaces.go", Index: ".", Worktree: "M", Kind: "changed"},
		{Path: "new name.go", OrigPath: "old name.go", Index: "R", Worktree: ".", Kind: "renamed"},
		{Path: "both.go", Index: "U", Worktree: "U", Kind: "conflict"},
		{Path: "-leading-dash.txt", Index: "?", Worktree: "?", Kind: "untracked"},
	}
	if len(st.Files) != len(want) {
		t.Fatalf("files = %+v", st.Files)
	}
	for i := range want {
		if st.Files[i] != want[i] {
			t.Errorf("file %d = %+v, want %+v", i, st.Files[i], want[i])
		}
	}
	if u := parseGitStatus("# branch.oid (initial)\x00# branch.head main\x00"); !u.Unborn || u.Branch != "main" {
		t.Fatalf("unborn = %+v", u)
	}
	if d := parseGitStatus("# branch.oid abc\x00# branch.head (detached)\x00"); !d.Detached || d.Branch != "" {
		t.Fatalf("detached = %+v", d)
	}
}

func TestDraftPR(t *testing.T) {
	if d := draftPR(""); d.Title != "" || len(d.Commits) != 0 {
		t.Fatalf("no commits = %+v", d)
	}
	one := draftPR("Fix the thing\x1fBecause it broke.\n\x1e\n")
	if one.Title != "Fix the thing" || one.Body != "Because it broke." {
		t.Fatalf("one commit = %+v", one)
	}
	two := draftPR("First\x1f\x1e\nSecond\x1fbody\x1e\n")
	if two.Title != "First" || two.Body != "- First\n- Second" {
		t.Fatalf("two commits = %+v", two)
	}
}

func TestHTTPGitPanel(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	root := filepath.Join(tmp, "ws")
	gitIn(t, tmp, "init", "-q", "--bare", "-b", "main", origin)
	gitIn(t, tmp, "clone", "-q", origin, root)
	gitIn(t, root, "config", "user.email", "dev@box")
	gitIn(t, root, "config", "user.name", "dev")
	gitIn(t, root, "switch", "-q", "-c", "main")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "add", "a.txt")
	gitIn(t, root, "commit", "-qm", "init")
	gitIn(t, root, "push", "-q", "-u", "origin", "main")

	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	local := &localBoxExec{root: root}
	mux, streams := local.mux()
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 4, MemMiB: 8192}, mux, streams)
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_ = s.store.setBoxGit("b1", "main", "main")
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	base := ts.URL + "/v1/boxes/b1/git"
	act := func(op string, body any) gitStatus {
		t.Helper()
		resp := doHTTPJSON(t, http.MethodPost, base+"/"+op, admin.Secret, body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %s", op, wantStatus(t, resp, http.StatusOK, op))
		}
		return readBody[struct {
			Status gitStatus `json:"status"`
		}](t, resp).Status
	}
	status := func() gitStatus {
		t.Helper()
		return readBody[gitStatus](t, doHTTPJSON(t, http.MethodGet, base+"/status", admin.Secret, nil))
	}
	byPath := func(st gitStatus) map[string]gitFile {
		m := map[string]gitFile{}
		for _, f := range st.Files {
			m[f.Path] = f
		}
		return m
	}

	// A modified file and an untracked one whose name looks like an option.
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("two\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "--force"), []byte("x\n"), 0o644)
	st := status()
	if st.Branch != "main" || st.Base != "main" || st.Upstream != "origin/main" {
		t.Fatalf("status = %+v", st)
	}
	files := byPath(st)
	if files["a.txt"].Worktree != "M" || files["--force"].Kind != "untracked" {
		t.Fatalf("files = %+v", st.Files)
	}

	// Per-file diffs.
	d := readBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, base+"/diff?path=a.txt", admin.Secret, nil))
	if !strings.Contains(d["diff"].(string), "+two") {
		t.Fatalf("unstaged diff = %v", d)
	}
	d = readBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, base+"/diff?mode=untracked&path=--force", admin.Secret, nil))
	if !strings.Contains(d["diff"].(string), "+x") {
		t.Fatalf("untracked diff = %v", d)
	}

	// Stage one file only; the other stays untracked. Then unstage and stage again.
	files = byPath(act("stage", map[string]any{"paths": []string{"a.txt"}}))
	if files["a.txt"].Index != "M" || files["a.txt"].Worktree != "." || files["--force"].Kind != "untracked" {
		t.Fatalf("after stage = %+v", files)
	}
	d = readBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, base+"/diff?mode=staged&path=a.txt", admin.Secret, nil))
	if !strings.Contains(d["diff"].(string), "+two") {
		t.Fatalf("staged diff = %v", d)
	}
	files = byPath(act("unstage", map[string]any{"paths": []string{"a.txt"}}))
	if files["a.txt"].Index != "." || files["a.txt"].Worktree != "M" {
		t.Fatalf("after unstage = %+v", files)
	}
	act("stage", map[string]any{"paths": []string{"a.txt"}})

	// Commit takes only what's staged; an empty message is refused.
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/commit", admin.Secret, map[string]any{"message": "  "}), http.StatusBadRequest, "empty message")
	st = act("commit", map[string]any{"message": "Change a.txt\n\nwith a body"})
	files = byPath(st)
	if _, ok := files["a.txt"]; ok || files["--force"].Kind != "untracked" || st.Ahead != 1 {
		t.Fatalf("after commit = %+v", st)
	}
	if msg := gitIn(t, root, "log", "-1", "--format=%B"); msg != "Change a.txt\n\nwith a body" {
		t.Fatalf("commit message = %q", msg)
	}
	// Not pushed yet: the new commit is marked, the pushed one isn't.
	type logResp0 struct {
		Commits []gitCommit `json:"commits"`
	}
	if lg := readBody[logResp0](t, doHTTPJSON(t, http.MethodGet, base+"/log", admin.Secret, nil)); len(lg.Commits) != 2 || !lg.Commits[0].Unpushed || lg.Commits[1].Unpushed {
		t.Fatalf("unpushed marks = %+v", lg.Commits)
	}
	resp := doHTTPJSON(t, http.MethodPost, base+"/commit", admin.Secret, map[string]any{"message": "nothing staged"})
	if body := wantStatus(t, resp, http.StatusUnprocessableEntity, "commit with nothing staged"); !strings.Contains(string(body), "git_failed") {
		t.Fatalf("empty commit body = %s", body)
	}

	// Discard: an untracked file is deleted, a tracked edit goes back.
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("scratch\n"), 0o644)
	files = byPath(act("discard", map[string]any{"paths": []string{"a.txt", "--force"}}))
	if len(files) != 0 {
		t.Fatalf("after discard = %+v", files)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "two\n" {
		t.Fatalf("a.txt after discard = %q", b)
	}

	// Branches: new, switch back, bad names refused.
	if st := act("branch", map[string]any{"branch": "feature/x"}); st.Branch != "feature/x" {
		t.Fatalf("after branch = %+v", st)
	}
	// The pull request draft: the one commit origin/main lacks.
	draft := readBody[prDraft](t, doHTTPJSON(t, http.MethodGet, base+"/pr-draft?base=main", admin.Secret, nil))
	if draft.Title != "Change a.txt" || draft.Body != "with a body" || len(draft.Commits) != 1 {
		t.Fatalf("pr draft = %+v", draft)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodGet, base+"/pr-draft?base=-x", admin.Secret, nil), http.StatusBadRequest, "pr draft base as a flag")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/branch", admin.Secret, map[string]any{"branch": "bad..name"}), http.StatusUnprocessableEntity, "bad branch name")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/branch", admin.Secret, map[string]any{"branch": "-f"}), http.StatusBadRequest, "option as a branch")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/switch", admin.Secret, map[string]any{"branch": "nope"}), http.StatusUnprocessableEntity, "switch to a missing branch")
	branches := readBody[[]gitBranch](t, doHTTPJSON(t, http.MethodGet, base+"/branches", admin.Secret, nil))
	if len(branches) != 2 {
		t.Fatalf("branches = %+v", branches)
	}

	// Push the new branch (tracked afterwards), then main; pull is fast-forward only.
	if st := act("push", nil); st.Upstream != "origin/feature/x" || st.Ahead != 0 {
		t.Fatalf("after push = %+v", st)
	}
	if st := act("switch", map[string]any{"branch": "main"}); st.Branch != "main" || st.Ahead != 1 {
		t.Fatalf("after switch = %+v", st)
	}
	// History marks the commit no remote has; its detail has the message and patch.
	type logResp struct {
		Commits []gitCommit `json:"commits"`
		More    bool        `json:"more"`
	}
	lg := readBody[logResp](t, doHTTPJSON(t, http.MethodGet, base+"/log?limit=1", admin.Secret, nil))
	if len(lg.Commits) != 1 || !lg.More || lg.Commits[0].Subject != "Change a.txt" || lg.Commits[0].Author != "dev" {
		t.Fatalf("log = %+v", lg)
	}
	// feature/x was pushed, so the commit is on a remote branch already.
	if lg.Commits[0].Unpushed {
		t.Fatalf("commit on origin/feature/x counted as unpushed: %+v", lg.Commits[0])
	}
	lg = readBody[logResp](t, doHTTPJSON(t, http.MethodGet, base+"/log?skip=1", admin.Secret, nil))
	if len(lg.Commits) != 1 || lg.Commits[0].Subject != "init" || lg.More || len(lg.Commits[0].Refs) == 0 {
		t.Fatalf("log skip = %+v", lg)
	}
	sha := gitIn(t, root, "rev-parse", "HEAD")
	cd := readBody[gitCommitDetail](t, doHTTPJSON(t, http.MethodGet, base+"/commits/"+sha[:7], admin.Secret, nil))
	if cd.SHA != sha || cd.Message != "Change a.txt\n\nwith a body" || !strings.Contains(cd.Diff, "+two") || len(cd.Parents) != 1 {
		t.Fatalf("commit detail = %+v", cd)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodGet, base+"/commits/HEAD", admin.Secret, nil), http.StatusBadRequest, "commit by name")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, base+"/commits/deadbeef", admin.Secret, nil), http.StatusUnprocessableEntity, "missing commit")
	act("push", nil)
	if got := gitIn(t, tmp, "--git-dir", origin, "log", "-1", "--format=%s", "main"); got != "Change a.txt" {
		t.Fatalf("origin main = %q", got)
	}
	act("fetch", nil)
	act("pull", nil)

	// Paths from the browser stay inside the repository.
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/stage", admin.Secret, map[string]any{"paths": []string{"../x"}}), http.StatusBadRequest, "stage outside")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, base+"/diff?path=/etc/passwd", admin.Secret, nil), http.StatusBadRequest, "diff absolute")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/rebase", admin.Secret, nil), http.StatusNotFound, "unknown action")

	// A read-only token sees status but can't act.
	ro, err := s.createToken(api.TokenCreateParams{Name: "ro", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodGet, base+"/status", ro.Secret, nil), http.StatusOK, "ro status")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/stage", ro.Secret, map[string]any{"all": true}), http.StatusForbidden, "ro stage")
}

// gitBox is a box whose /workspace is a real clone of a local bare origin.
type gitBox struct {
	tmp, origin, root, url, token string
}

func newGitBox(t *testing.T, branch string) gitBox {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	tmp := t.TempDir()
	g := gitBox{tmp: tmp, origin: filepath.Join(tmp, "origin.git"), root: filepath.Join(tmp, "ws")}
	gitIn(t, tmp, "init", "-q", "--bare", "-b", "main", g.origin)
	gitIn(t, tmp, "clone", "-q", g.origin, g.root)
	gitIn(t, g.root, "config", "user.email", "dev@box")
	gitIn(t, g.root, "config", "user.name", "dev")
	gitIn(t, g.root, "switch", "-q", "-c", "main")
	_ = os.WriteFile(filepath.Join(g.root, "a.txt"), []byte("one\n"), 0o644)
	gitIn(t, g.root, "add", "a.txt")
	gitIn(t, g.root, "commit", "-qm", "init")
	gitIn(t, g.root, "push", "-q", "-u", "origin", "main")
	gitIn(t, g.root, "switch", "-q", "-c", branch)

	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	local := &localBoxExec{root: g.root}
	mux, streams := local.mux()
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 4, MemMiB: 8192}, mux, streams)
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_ = s.store.setBoxGit("b1", branch, "main")
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	g.url, g.token = ts.URL+"/v1/boxes/b1/git", admin.Secret
	return g
}

// upstream commits to origin's main from another clone.
func (g gitBox) upstream(t *testing.T, file, content, msg string) {
	t.Helper()
	other := filepath.Join(g.tmp, "other")
	if _, err := os.Stat(other); err != nil {
		gitIn(t, g.tmp, "clone", "-q", g.origin, other)
		gitIn(t, other, "config", "user.email", "up@stream")
		gitIn(t, other, "config", "user.name", "up")
	}
	gitIn(t, other, "pull", "-q")
	_ = os.WriteFile(filepath.Join(other, file), []byte(content), 0o644)
	gitIn(t, other, "add", file)
	gitIn(t, other, "commit", "-qm", msg)
	gitIn(t, other, "push", "-q", "origin", "main")
}

type gitActResp struct {
	Status    gitStatus `json:"status"`
	Conflicts bool      `json:"conflicts"`
}

func (g gitBox) act(t *testing.T, op string, body any, want int) gitActResp {
	t.Helper()
	resp := doHTTPJSON(t, http.MethodPost, g.url+"/"+op, g.token, body)
	if resp.StatusCode != want {
		t.Fatalf("%s: %s", op, wantStatus(t, resp, want, op))
	}
	if want != http.StatusOK {
		resp.Body.Close()
		return gitActResp{}
	}
	return readBody[gitActResp](t, resp)
}

func (g gitBox) commit(t *testing.T, file, content, msg string) gitStatus {
	t.Helper()
	_ = os.WriteFile(filepath.Join(g.root, file), []byte(content), 0o644)
	g.act(t, "stage", map[string]any{"paths": []string{file}}, http.StatusOK)
	return g.act(t, "commit", map[string]any{"message": msg}, http.StatusOK).Status
}

func TestHTTPGitUndoAmendUpdateConflicts(t *testing.T) {
	g := newGitBox(t, "feature")

	// Amend and undo work only on a commit no remote has.
	st := g.commit(t, "a.txt", "feature\n", "feat")
	if !st.HeadUnpushed || st.HeadSubject != "feat" || st.BaseAhead != 1 {
		t.Fatalf("after commit = %+v", st)
	}
	if st = g.act(t, "amend", map[string]any{"message": "feat, amended"}, http.StatusOK).Status; st.HeadSubject != "feat, amended" {
		t.Fatalf("after amend = %+v", st)
	}
	st = g.act(t, "undo-commit", nil, http.StatusOK).Status
	if st.HeadSubject != "init" || st.HeadUnpushed || len(st.Files) != 1 || st.Files[0].Index != "M" {
		t.Fatalf("after undo = %+v", st)
	}
	g.act(t, "undo-commit", nil, http.StatusConflict) // init is on origin
	g.act(t, "amend", nil, http.StatusConflict)
	g.act(t, "commit", map[string]any{"message": "feat"}, http.StatusOK)

	// A conflicting merge from main: taking main's side, then continuing.
	g.upstream(t, "a.txt", "main\n", "main changes a")
	g.act(t, "continue", nil, http.StatusConflict) // nothing in progress
	up := g.act(t, "update", map[string]any{"strategy": "merge"}, http.StatusOK)
	if !up.Conflicts || up.Status.Operation != "merge" || !hasConflicts(up.Status) {
		t.Fatalf("merge = %+v", up)
	}
	st = g.act(t, "resolve", map[string]any{"paths": []string{"a.txt"}, "side": "theirs"}, http.StatusOK).Status
	if hasConflicts(st) || st.Operation != "merge" {
		t.Fatalf("after resolve = %+v", st)
	}
	if st = g.act(t, "continue", nil, http.StatusOK).Status; st.Operation != "" || st.BaseBehind != 0 {
		t.Fatalf("after continue = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(g.root, "a.txt")); string(b) != "main\n" {
		t.Fatalf("a.txt = %q", b)
	}
	if parents := gitIn(t, g.root, "log", "-1", "--format=%P"); len(strings.Fields(parents)) != 2 {
		t.Fatalf("merge commit parents = %q", parents)
	}

	// Once pushed, a rebase is refused (it would need a force push).
	g.act(t, "push", nil, http.StatusOK)
	g.upstream(t, "c.txt", "c\n", "main adds c")
	g.act(t, "update", map[string]any{"strategy": "rebase"}, http.StatusUnprocessableEntity)
	g.act(t, "update", map[string]any{"strategy": "squash"}, http.StatusBadRequest)

	// Unpushed work rebases cleanly; a conflicting rebase can be aborted.
	// (feature's commits are pushed, so start feature2 from main.)
	gitIn(t, g.root, "fetch", "-q", "origin")
	gitIn(t, g.root, "switch", "-q", "-c", "feature2", "origin/main~1")
	g.commit(t, "b.txt", "b\n", "add b")
	if st = g.act(t, "update", map[string]any{"strategy": "rebase"}, http.StatusOK).Status; st.Operation != "" || st.BaseBehind != 0 || st.BaseAhead != 1 {
		t.Fatalf("clean rebase = %+v", st)
	}
	g.commit(t, "a.txt", "mine\n", "mine")
	g.upstream(t, "a.txt", "theirs\n", "main changes a again")
	up = g.act(t, "update", map[string]any{"strategy": "rebase"}, http.StatusOK)
	if !up.Conflicts || up.Status.Operation != "rebase" {
		t.Fatalf("conflicting rebase = %+v", up)
	}
	if st = g.act(t, "abort", nil, http.StatusOK).Status; st.Operation != "" || st.Branch != "feature2" {
		t.Fatalf("after abort = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(g.root, "a.txt")); string(b) != "mine\n" {
		t.Fatalf("a.txt after abort = %q", b)
	}

	// Updating with uncommitted changes is refused before anything runs.
	_ = os.WriteFile(filepath.Join(g.root, "a.txt"), []byte("dirty\n"), 0o644)
	g.act(t, "update", map[string]any{"strategy": "merge"}, http.StatusUnprocessableEntity)

	// No GitHub remote here: the PR lookup says so instead of failing.
	pr := readBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, g.url+"/pr", g.token, nil))
	if pr["pr"] != nil {
		t.Fatalf("pr = %+v", pr)
	}
}

func TestSummarizeChecks(t *testing.T) {
	c := summarizeChecks([]ghCheck{
		{Typename: "CheckRun", Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"},
		{Typename: "CheckRun", Name: "lint", Status: "COMPLETED", Conclusion: "FAILURE"},
		{Typename: "CheckRun", Name: "build", Status: "IN_PROGRESS"},
		{Typename: "StatusContext", Context: "ci/legacy", State: "SUCCESS"},
		{Typename: "CheckRun", Name: "docs", Status: "COMPLETED", Conclusion: "SKIPPED"},
	})
	if c.Passed != 3 || c.Failed != 1 || c.Pending != 1 || len(c.Failing) != 1 || c.Failing[0] != "lint" {
		t.Fatalf("checks = %+v", c)
	}
}

func TestHTTPGitBranchesAndStash(t *testing.T) {
	g := newGitBox(t, "feature")
	branches := func() []gitBranch {
		t.Helper()
		return readBody[[]gitBranch](t, doHTTPJSON(t, http.MethodGet, g.url+"/branches", g.token, nil))
	}

	// A branch only on origin is listed as remote and checked out as a tracking branch.
	g.upstream(t, "a.txt", "x\n", "on main")
	other := filepath.Join(g.tmp, "other")
	gitIn(t, other, "switch", "-q", "-c", "theirs")
	gitIn(t, other, "push", "-q", "origin", "theirs")
	g.act(t, "fetch", nil, http.StatusOK)
	var remote []string
	for _, b := range branches() {
		if b.Remote {
			remote = append(remote, b.Name)
		}
	}
	if strings.Join(remote, ",") != "origin/theirs" {
		t.Fatalf("remote branches = %v (origin/main is tracked by main, origin/HEAD is an alias)", remote)
	}
	if st := g.act(t, "checkout-remote", map[string]any{"branch": "origin/theirs"}, http.StatusOK).Status; st.Branch != "theirs" || st.Upstream != "origin/theirs" {
		t.Fatalf("after checkout-remote = %+v", st)
	}
	g.act(t, "checkout-remote", map[string]any{"branch": "origin/theirs"}, http.StatusUnprocessableEntity) // exists locally now
	g.act(t, "checkout-remote", map[string]any{"branch": "origin/nope"}, http.StatusUnprocessableEntity)

	// Rename, and delete: never the current branch; unmerged needs force.
	g.act(t, "switch", map[string]any{"branch": "feature"}, http.StatusOK)
	g.commit(t, "f.txt", "f\n", "unmerged work")
	g.act(t, "switch", map[string]any{"branch": "main"}, http.StatusOK)
	g.act(t, "rename-branch", map[string]any{"branch": "feature", "to": "feature-renamed"}, http.StatusOK)
	g.act(t, "rename-branch", map[string]any{"branch": "feature-renamed", "to": "bad..name"}, http.StatusUnprocessableEntity)
	g.act(t, "delete-branch", map[string]any{"branch": "main"}, http.StatusUnprocessableEntity) // current
	g.act(t, "delete-branch", map[string]any{"branch": "feature-renamed"}, http.StatusUnprocessableEntity)
	g.act(t, "delete-branch", map[string]any{"branch": "feature-renamed", "force": true}, http.StatusOK)
	for _, b := range branches() {
		if strings.HasPrefix(b.Name, "feature") {
			t.Fatalf("feature branch still listed: %+v", b)
		}
	}

	// Stash: tracked and untracked changes, listed, shown, applied, popped, dropped.
	_ = os.WriteFile(filepath.Join(g.root, "a.txt"), []byte("stashed\n"), 0o644)
	_ = os.WriteFile(filepath.Join(g.root, "new.txt"), []byte("new\n"), 0o644)
	if st := g.act(t, "stash", map[string]any{"message": "wip one"}, http.StatusOK).Status; len(st.Files) != 0 {
		t.Fatalf("after stash = %+v", st.Files)
	}
	stashes := readBody[[]gitStash](t, doHTTPJSON(t, http.MethodGet, g.url+"/stashes", g.token, nil))
	if len(stashes) != 1 || stashes[0].Index != 0 || !strings.Contains(stashes[0].Message, "wip one") {
		t.Fatalf("stashes = %+v", stashes)
	}
	show := readBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, g.url+"/stashes/0", g.token, nil))
	if d := show["diff"].(string); !strings.Contains(d, "+stashed") {
		t.Fatalf("stash diff = %q", d)
	}
	if st := g.act(t, "stash-apply", map[string]any{"index": 0}, http.StatusOK).Status; len(st.Files) != 2 {
		t.Fatalf("after apply = %+v", st.Files)
	}
	g.act(t, "discard", map[string]any{"paths": []string{"a.txt", "new.txt"}}, http.StatusOK)
	if st := g.act(t, "stash-pop", map[string]any{"index": 0}, http.StatusOK).Status; len(st.Files) != 2 {
		t.Fatalf("after pop = %+v", st.Files)
	}
	if left := readBody[[]gitStash](t, doHTTPJSON(t, http.MethodGet, g.url+"/stashes", g.token, nil)); len(left) != 0 {
		t.Fatalf("stashes after pop = %+v", left)
	}

	// A pop that conflicts keeps the stash and reports the conflict.
	g.act(t, "stash", nil, http.StatusOK)
	g.commit(t, "a.txt", "committed meanwhile\n", "meanwhile")
	if pop := g.act(t, "stash-pop", map[string]any{"index": 0}, http.StatusOK); !pop.Conflicts || !hasConflicts(pop.Status) {
		t.Fatalf("conflicting pop = %+v", pop)
	}
	if left := readBody[[]gitStash](t, doHTTPJSON(t, http.MethodGet, g.url+"/stashes", g.token, nil)); len(left) != 1 {
		t.Fatalf("stash lost on a conflicting pop: %+v", left)
	}
	g.act(t, "stash-drop", map[string]any{"index": 0}, http.StatusOK)
	g.act(t, "stash-drop", map[string]any{"index": 0}, http.StatusUnprocessableEntity)
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/stashes/x", g.token, nil), http.StatusBadRequest, "stash index")
}

func TestParseBranches(t *testing.T) {
	out := "L\tmain\torigin/main\t[behind 2]\nL\tfeature\t\t\nR\torigin/HEAD\t\t\nR\torigin\t\t\nR\torigin/main\t\t\nR\torigin/feature\t\t\nR\torigin/theirs\t\t\n"
	var names []string
	for _, b := range parseBranches(out) {
		names = append(names, fmt.Sprintf("%s:%v", b.Name, b.Remote))
	}
	if got := strings.Join(names, ","); got != "main:false,feature:false,origin/theirs:true" {
		t.Fatalf("branches = %s", got)
	}
}

func TestHTTPGitBlob(t *testing.T) {
	g := newGitBox(t, "feature")
	old := []byte("\x89PNG\r\n\x1a\nold")
	g.commit(t, "img.png", string(old), "add image")
	_ = os.WriteFile(filepath.Join(g.root, "img.png"), []byte("\x89PNG\r\n\x1a\nnew"), 0o644)
	_ = os.WriteFile(filepath.Join(g.root, "x.svg"), []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), 0o644)
	get := func(q string) *http.Response {
		return doHTTPJSON(t, http.MethodGet, g.url+"/blob?"+q, g.token, nil)
	}
	sha := gitIn(t, g.root, "rev-parse", "HEAD")
	for _, c := range []struct{ q, want string }{
		{"rev=HEAD&path=img.png", string(old)},
		{"rev=" + sha[:8] + "&path=img.png", string(old)},
		{"rev=index&path=img.png", string(old)},
		{"rev=worktree&path=img.png", "\x89PNG\r\n\x1a\nnew"},
	} {
		resp := get(c.q)
		body := wantStatus(t, resp, http.StatusOK, c.q)
		if string(body) != c.want || resp.Header.Get("Content-Type") != "image/png" {
			t.Fatalf("%s = %q %s", c.q, body, resp.Header.Get("Content-Type"))
		}
	}
	resp := get("rev=worktree&path=x.svg")
	wantStatus(t, resp, http.StatusOK, "svg")
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("svg headers = %v", resp.Header)
	}
	wantStatus(t, get("rev=HEAD&path=a.txt"), http.StatusBadRequest, "not an image")
	wantStatus(t, get("rev=HEAD~1&path=img.png"), http.StatusBadRequest, "rev with ~")
	wantStatus(t, get("rev=--output=x&path=img.png"), http.StatusBadRequest, "rev as an option")
	wantStatus(t, get("rev=HEAD&path=../img.png"), http.StatusBadRequest, "path outside")
	wantStatus(t, get("rev="+sha[:8]+"^&path=img.png"), http.StatusUnprocessableEntity, "not in the parent")
}

func TestBlobRev(t *testing.T) {
	for _, ok := range []string{"worktree", "index", "HEAD", "abcd", "abcdef12^", "abcdef12^2", "stash@{0}", "stash@{3}^1", "stash@{3}^3"} {
		if !blobRev(ok) {
			t.Errorf("blobRev(%q) refused", ok)
		}
	}
	for _, bad := range []string{"", "HEAD~1", "main", "-x", "stash@{x}", "abc", "abcd^x", "ABCD", "abcd:path"} {
		if blobRev(bad) {
			t.Errorf("blobRev(%q) accepted", bad)
		}
	}
}

func TestHTTPGitBlameAndFileHistory(t *testing.T) {
	g := newGitBox(t, "feature")
	g.commit(t, "a.txt", "one\ntwo\n", "add two")
	g.act(t, "stage", map[string]any{"paths": []string{"a.txt"}}, http.StatusOK)
	gitIn(t, g.root, "mv", "a.txt", "b.txt")
	g.act(t, "commit", map[string]any{"message": "rename to b"}, http.StatusOK)
	_ = os.WriteFile(filepath.Join(g.root, "b.txt"), []byte("one\ntwo\nthree\n"), 0o644)
	g.commit(t, "other.txt", "x\n", "unrelated")
	_ = os.WriteFile(filepath.Join(g.root, "b.txt"), []byte("one\ntwo\nthree\n"), 0o644)

	type blameResp struct {
		Lines   []blameLine            `json:"lines"`
		Commits map[string]blameCommit `json:"commits"`
	}
	bl := readBody[blameResp](t, doHTTPJSON(t, http.MethodGet, g.url+"/blame?path=b.txt", g.token, nil))
	if len(bl.Lines) != 3 || bl.Lines[0].Text != "one" || bl.Lines[2].Line != 3 {
		t.Fatalf("blame lines = %+v", bl.Lines)
	}
	if c := bl.Commits[bl.Lines[0].SHA]; c.Summary != "init" || c.Author != "dev" {
		t.Fatalf("line 1 blamed on %+v", c)
	}
	if c := bl.Commits[bl.Lines[1].SHA]; c.Summary != "add two" {
		t.Fatalf("line 2 blamed on %+v", c)
	}
	if !strings.HasPrefix(bl.Lines[2].SHA, "0000000") {
		t.Fatalf("uncommitted line 3 blamed on %s", bl.Lines[2].SHA)
	}
	head := readBody[blameResp](t, doHTTPJSON(t, http.MethodGet, g.url+"/blame?path=b.txt&rev=HEAD", g.token, nil))
	if len(head.Lines) != 2 {
		t.Fatalf("blame at HEAD = %+v", head.Lines)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/blame?path=b.txt&rev=--reverse", g.token, nil), http.StatusBadRequest, "rev as option")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/blame?path=../x", g.token, nil), http.StatusBadRequest, "path outside")

	// History of b.txt follows the rename and leaves out the unrelated commit.
	type logResp struct {
		Commits []gitCommit `json:"commits"`
	}
	lg := readBody[logResp](t, doHTTPJSON(t, http.MethodGet, g.url+"/log?path=b.txt", g.token, nil))
	var subjects []string
	for _, c := range lg.Commits {
		subjects = append(subjects, c.Subject)
	}
	if got := strings.Join(subjects, ","); got != "rename to b,add two,init" {
		t.Fatalf("file history = %s", got)
	}
	// One commit, one file.
	cd := readBody[gitCommitDetail](t, doHTTPJSON(t, http.MethodGet, g.url+"/commits/"+lg.Commits[1].SHA+"?path=a.txt", g.token, nil))
	if !strings.Contains(cd.Diff, "+two") || strings.Contains(cd.Diff, "other.txt") || strings.Contains(cd.Diff, "file changed") {
		t.Fatalf("per-file commit diff = %q", cd.Diff)
	}
}

func TestParseBlame(t *testing.T) {
	sha := strings.Repeat("a", 40)
	out := sha + " 1 1 2\nauthor Ann\nauthor-time 100\nsummary first\nfilename x\n\tline one\n" + sha + " 2 2\n\tline two\n"
	lines, commits := parseBlame(out)
	if len(lines) != 2 || lines[1].Line != 2 || lines[1].Text != "line two" || commits[sha].Author != "Ann" || commits[sha].Time != 100 {
		t.Fatalf("blame = %+v %+v", lines, commits)
	}
}

func TestHTTPGitApplyPartial(t *testing.T) {
	g := newGitBox(t, "feature")
	var orig []string
	for i := 1; i <= 30; i++ {
		orig = append(orig, fmt.Sprintf("line %d", i))
	}
	g.commit(t, "f.txt", strings.Join(orig, "\n")+"\n", "thirty lines")
	edited := append([]string(nil), orig...)
	edited[1] = "line 2 changed"   // hunk 1
	edited[14] = "line 15 changed" // hunk 2
	edited[27] = "line 28 changed" // hunk 3
	_ = os.WriteFile(filepath.Join(g.root, "f.txt"), []byte(strings.Join(edited, "\n")+"\n"), 0o644)

	diff := readBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, g.url+"/diff?path=f.txt", g.token, nil))["diff"].(string)
	// The patch for hunk 2 only: the file header and that hunk.
	header, rest, _ := strings.Cut(diff, "@@")
	hunks := strings.Split("@@"+rest, "\n@@")
	if len(hunks) != 3 {
		t.Fatalf("hunks = %d in %q", len(hunks), diff)
	}
	hunk2 := header + "@@" + strings.TrimPrefix(hunks[1], "@@")
	if !strings.HasSuffix(hunk2, "\n") {
		hunk2 += "\n"
	}
	apply := func(patch, target string, reverse bool, want int) {
		t.Helper()
		resp := doHTTPJSON(t, http.MethodPost, g.url+"/apply", g.token, map[string]any{"patch": patch, "target": target, "reverse": reverse})
		wantStatus(t, resp, want, "apply "+target)
	}
	apply(hunk2, "index", false, http.StatusOK)
	if cached := gitIn(t, g.root, "diff", "--cached"); !strings.Contains(cached, "+line 15 changed") || strings.Contains(cached, "line 2 changed") || strings.Contains(cached, "line 28") {
		t.Fatalf("index after staging hunk 2 = %q", cached)
	}
	apply(hunk2, "index", false, http.StatusConflict) // already staged: stale
	apply(hunk2, "index", true, http.StatusOK)        // unstage it again
	if cached := gitIn(t, g.root, "diff", "--cached"); cached != "" {
		t.Fatalf("index after unstaging = %q", cached)
	}
	apply(hunk2, "worktree", true, http.StatusOK) // discard hunk 2 in the file
	b, _ := os.ReadFile(filepath.Join(g.root, "f.txt"))
	if strings.Contains(string(b), "line 15 changed") || !strings.Contains(string(b), "line 2 changed") || !strings.Contains(string(b), "line 28 changed") {
		t.Fatalf("file after discarding hunk 2 = %q", b)
	}
	apply(hunk2, "worktree", false, http.StatusBadRequest)
	apply(hunk2, "elsewhere", false, http.StatusBadRequest)
	apply("not a patch", "index", false, http.StatusBadRequest)
	apply("diff --git a/n.txt b/n.txt\nnew file mode 100644\n--- /dev/null\n+++ b/n.txt\n@@ -0,0 +1 @@\n+x\n", "index", false, http.StatusBadRequest)

	// Whole file versions for colouring.
	txt := readBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, g.url+"/text?rev=HEAD&path=f.txt", g.token, nil))
	if c, _ := txt["content"].(string); !strings.HasPrefix(c, "line 1\nline 2\n") {
		t.Fatalf("text at HEAD = %v", txt)
	}
	txt = readBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, g.url+"/text?rev=worktree&path=f.txt", g.token, nil))
	if c, _ := txt["content"].(string); !strings.Contains(c, "line 2 changed") {
		t.Fatalf("text in worktree = %v", txt)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/text?rev=main..HEAD&path=f.txt", g.token, nil), http.StatusBadRequest, "range rev")
}

func TestHTTPGitHistoryActions(t *testing.T) {
	g := newGitBox(t, "feature")
	g.commit(t, "a.txt", "two\n", "a to two")
	first := gitIn(t, g.root, "rev-parse", "HEAD")
	g.commit(t, "b.txt", "b\n", "add b")
	second := gitIn(t, g.root, "rev-parse", "HEAD")

	// Revert makes a new commit; history isn't rewritten.
	st := g.act(t, "revert", map[string]any{"commit": second[:8]}, http.StatusOK).Status
	if !strings.HasPrefix(st.HeadSubject, `Revert "add b"`) || st.Operation != "" {
		t.Fatalf("after revert = %+v", st)
	}
	if _, err := os.Stat(filepath.Join(g.root, "b.txt")); err == nil {
		t.Fatal("b.txt still there after reverting the commit that added it")
	}
	g.act(t, "revert", map[string]any{"commit": "HEAD~1"}, http.StatusBadRequest)

	// A conflicting revert stops with a revert in progress, and aborts cleanly.
	g.commit(t, "a.txt", "three\n", "a to three")
	up := g.act(t, "revert", map[string]any{"commit": first}, http.StatusOK)
	if !up.Conflicts || up.Status.Operation != "revert" {
		t.Fatalf("conflicting revert = %+v", up)
	}
	if st = g.act(t, "abort", nil, http.StatusOK).Status; st.Operation != "" || st.HeadSubject != "a to three" {
		t.Fatalf("after abort = %+v", st)
	}

	// A branch from an older commit.
	if st = g.act(t, "branch", map[string]any{"branch": "from-first", "commit": first[:10]}, http.StatusOK).Status; st.Branch != "from-first" || st.HeadSubject != "a to two" {
		t.Fatalf("branch from commit = %+v", st)
	}
	g.act(t, "branch", map[string]any{"branch": "x", "commit": "main"}, http.StatusBadRequest)

	// Compare two commits.
	cmp := readBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, g.url+"/compare?from="+first+"&to="+second, g.token, nil))
	if d := cmp["diff"].(string); !strings.Contains(d, "+b") || !strings.Contains(d, "b.txt") || strings.Contains(d, "a.txt") {
		t.Fatalf("compare = %q", d)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/compare?from=main&to="+second, g.token, nil), http.StatusBadRequest, "compare by name")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/compare?from=deadbeef&to="+second, g.token, nil), http.StatusUnprocessableEntity, "compare missing")
}

func TestHTTPGitCherryPick(t *testing.T) {
	g := newGitBox(t, "feature")
	g.commit(t, "fix.txt", "fix\n", "the fix")
	fix := gitIn(t, g.root, "rev-parse", "HEAD")
	g.commit(t, "a.txt", "feature\n", "feature a")
	clash := gitIn(t, g.root, "rev-parse", "HEAD")

	// Onto another branch: a new commit with the same change.
	g.act(t, "branch", map[string]any{"branch": "release", "commit": gitIn(t, g.root, "rev-parse", "main")}, http.StatusOK)
	// History of another branch, to pick from while on this one.
	type logResp struct {
		Commits []gitCommit `json:"commits"`
	}
	if lg := readBody[logResp](t, doHTTPJSON(t, http.MethodGet, g.url+"/log?ref=feature", g.token, nil)); len(lg.Commits) != 3 || lg.Commits[1].SHA != fix {
		t.Fatalf("feature's history from release = %+v", lg.Commits)
	}
	if lg := readBody[logResp](t, doHTTPJSON(t, http.MethodGet, g.url+"/log?ref=origin/main", g.token, nil)); len(lg.Commits) != 1 {
		t.Fatalf("origin/main history = %+v", lg.Commits)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/log?ref=--all", g.token, nil), http.StatusBadRequest, "ref as option")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/log?ref=nope", g.token, nil), http.StatusUnprocessableEntity, "unknown ref")
	st := g.act(t, "cherry-pick", map[string]any{"commit": fix[:8]}, http.StatusOK).Status
	if st.Branch != "release" || st.HeadSubject != "the fix" || st.Operation != "" {
		t.Fatalf("after cherry-pick = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(g.root, "fix.txt")); string(b) != "fix\n" {
		t.Fatalf("fix.txt = %q", b)
	}
	// Picking it again has nothing to apply: git refuses and nothing is left in progress.
	g.act(t, "cherry-pick", map[string]any{"commit": fix}, http.StatusUnprocessableEntity)
	if st := readBody[gitStatus](t, doHTTPJSON(t, http.MethodGet, g.url+"/status", g.token, nil)); st.Operation != "" {
		t.Fatalf("an empty cherry-pick was left in progress: %+v", st)
	}

	// A conflicting pick stops with a cherry-pick in progress; take theirs and continue.
	g.commit(t, "a.txt", "release\n", "release a")
	up := g.act(t, "cherry-pick", map[string]any{"commit": clash}, http.StatusOK)
	if !up.Conflicts || up.Status.Operation != "cherry-pick" {
		t.Fatalf("conflicting cherry-pick = %+v", up)
	}
	g.act(t, "resolve", map[string]any{"paths": []string{"a.txt"}, "side": "theirs"}, http.StatusOK)
	if st = g.act(t, "continue", nil, http.StatusOK).Status; st.Operation != "" || st.HeadSubject != "feature a" {
		t.Fatalf("after continue = %+v", st)
	}
	g.act(t, "cherry-pick", map[string]any{"commit": "main"}, http.StatusBadRequest)
}

func TestHTTPGitPRCache(t *testing.T) {
	// A fake gh that counts its runs and reports PR #7.
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	script := "#!/bin/sh\necho x >> " + calls + "\n" +
		`echo '{"number":7,"url":"https://github.com/o/r/pull/7","state":"OPEN","title":"T","isDraft":false,"baseRefName":"main","headRefName":"feature","reviewDecision":"","statusCheckRollup":[{"__typename":"CheckRun","name":"ci","status":"COMPLETED","conclusion":"SUCCESS"}]}'` + "\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	runs := func() int {
		b, _ := os.ReadFile(calls)
		return strings.Count(string(b), "x")
	}
	g := newGitBox(t, "feature")
	get := func(q string) prAnswer {
		t.Helper()
		return readBody[prAnswer](t, doHTTPJSON(t, http.MethodGet, g.url+"/pr?"+q, g.token, nil))
	}

	if a := get("cached=1&branch=feature"); a.PR == nil || a.PR.Number != 7 || a.Cached || a.PR.Checks.Passed != 1 || runs() != 1 {
		t.Fatalf("first lookup = %+v, gh runs %d", a, runs())
	}
	if a := get("cached=1&branch=feature"); !a.Cached || a.PR == nil || a.PR.Number != 7 || runs() != 1 {
		t.Fatalf("cached lookup = %+v, gh runs %d", a, runs())
	}
	if a := get("branch=feature"); a.Cached || runs() != 2 {
		t.Fatalf("fresh lookup = %+v, gh runs %d", a, runs())
	}
	// Another branch has its own answer.
	if a := get("cached=1&branch=other"); a.Cached || runs() != 3 {
		t.Fatalf("other branch = %+v, gh runs %d", a, runs())
	}
	// A push forgets the box's answers.
	g.commit(t, "x.txt", "x\n", "x")
	g.act(t, "push", nil, http.StatusOK)
	if a := get("cached=1&branch=feature"); a.Cached || runs() != 4 {
		t.Fatalf("after push = %+v, gh runs %d", a, runs())
	}
}

// gh runs in the box, so what it says of a pull request is the box's to choose.
func TestHTTPGitPRLinksOnlyToTheWeb(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\n" + `echo '{"number":7,"url":"vscode://anything","state":"OPEN"}'` + "\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	g := newGitBox(t, "feature")
	if a := readBody[prAnswer](t, doHTTPJSON(t, http.MethodGet, g.url+"/pr", g.token, nil)); a.PR == nil || a.PR.URL != "" {
		t.Fatalf("pull request = %+v", a.PR)
	}
}

func TestHTTPGitWorktrees(t *testing.T) {
	g := newGitBox(t, "feature")
	list := func() []gitWorktree {
		t.Helper()
		return readBody[[]gitWorktree](t, doHTTPJSON(t, http.MethodGet, g.url+"/worktrees", g.token, nil))
	}
	if l := list(); len(l) != 1 || !l[0].Main || l[0].Branch != "feature" || l[0].Changes != 0 {
		t.Fatalf("worktrees = %+v", l)
	}

	// A new branch from main in its own worktree, kept out of the main checkout's status.
	added := readBody[struct {
		Path      string        `json:"path"`
		Worktrees []gitWorktree `json:"worktrees"`
	}](t, doHTTPJSON(t, http.MethodPost, g.url+"/worktrees", g.token, map[string]any{"branch": "feat/two", "create": true, "from": "main"}))
	wt := ".hutch/worktrees/feat-two"
	if added.Path != wt || len(added.Worktrees) != 2 || added.Worktrees[1].Path != wt || added.Worktrees[1].Branch != "feat/two" || added.Worktrees[1].Outside {
		t.Fatalf("added = %+v", added)
	}
	if st := readBody[gitStatus](t, doHTTPJSON(t, http.MethodGet, g.url+"/status", g.token, nil)); len(st.Files) != 0 {
		t.Fatalf("main status lists the worktree: %+v", st.Files)
	}

	// Every route works in it with ?wt=.
	q := "?wt=" + wt
	_ = os.WriteFile(filepath.Join(g.root, wt, "b.txt"), []byte("two\n"), 0o644)
	st := readBody[gitStatus](t, doHTTPJSON(t, http.MethodGet, g.url+"/status"+q, g.token, nil))
	if st.Branch != "feat/two" || len(st.Files) != 1 || st.Files[0].Path != "b.txt" {
		t.Fatalf("worktree status = %+v", st)
	}
	if l := list(); l[1].Changes != 1 || l[0].Changes != 0 {
		t.Fatalf("change counts = %+v", l)
	}
	g.act(t, "stage"+q, map[string]any{"paths": []string{"b.txt"}}, http.StatusOK)
	if st = g.act(t, "commit"+q, map[string]any{"message": "two"}, http.StatusOK).Status; st.HeadSubject != "two" || len(st.Files) != 0 {
		t.Fatalf("worktree commit = %+v", st)
	}
	if got := gitIn(t, g.root, "log", "-1", "--format=%s", "feature"); got != "init" {
		t.Fatalf("main checkout's branch moved: %q", got)
	}
	log := readBody[struct{ Commits []gitCommit }](t, doHTTPJSON(t, http.MethodGet, g.url+"/log"+q, g.token, nil))
	if len(log.Commits) == 0 || log.Commits[0].Subject != "two" {
		t.Fatalf("worktree log = %+v", log)
	}

	// Branches say where they're checked out; git refuses a second checkout.
	for _, b := range readBody[[]gitBranch](t, doHTTPJSON(t, http.MethodGet, g.url+"/branches", g.token, nil)) {
		if b.Name == "feat/two" && !strings.HasSuffix(b.Worktree, "/"+wt) {
			t.Fatalf("feat/two checked out in %q", b.Worktree)
		}
	}
	g.act(t, "switch", map[string]any{"branch": "feat/two"}, http.StatusUnprocessableEntity)

	// An existing branch, one only on origin, and names already taken.
	gitIn(t, g.root, "branch", "side", "main")
	if p := readBody[map[string]any](t, doHTTPJSON(t, http.MethodPost, g.url+"/worktrees", g.token, map[string]any{"branch": "side"}))["path"]; p != ".hutch/worktrees/side" {
		t.Fatalf("existing branch at %v", p)
	}
	g.upstream(t, "c.txt", "c\n", "c")
	other := filepath.Join(g.tmp, "other")
	gitIn(t, other, "push", "-q", "origin", "main:only-remote")
	g.act(t, "fetch", nil, http.StatusOK)
	if p := readBody[map[string]any](t, doHTTPJSON(t, http.MethodPost, g.url+"/worktrees", g.token, map[string]any{"branch": "only-remote"}))["path"]; p != ".hutch/worktrees/only-remote" {
		t.Fatalf("remote branch at %v", p)
	}
	if up := gitIn(t, g.root, "rev-parse", "--abbrev-ref", "only-remote@{upstream}"); up != "origin/only-remote" {
		t.Fatalf("only-remote tracks %q", up)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodPost, g.url+"/worktrees", g.token, map[string]any{"branch": "side", "create": true}), http.StatusUnprocessableEntity, "create existing")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, g.url+"/worktrees", g.token, map[string]any{"branch": "nope"}), http.StatusUnprocessableEntity, "no such branch")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, g.url+"/worktrees", g.token, map[string]any{"branch": "--x"}), http.StatusBadRequest, "branch as a flag")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, g.url+"/worktrees", g.token, map[string]any{"branch": "x", "create": true, "from": "-x"}), http.StatusBadRequest, "from as a flag")

	// ?wt= stays inside /workspace and names a worktree.
	_ = os.MkdirAll(filepath.Join(g.root, "plain"), 0o755)
	_ = os.Symlink(g.tmp, filepath.Join(g.root, "out"))
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/status?wt=../x", g.token, nil), http.StatusBadRequest, "wt up")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/status?wt=/etc", g.token, nil), http.StatusBadRequest, "wt absolute")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/status?wt=plain", g.token, nil), http.StatusNotFound, "wt not a worktree")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/status?wt=missing", g.token, nil), http.StatusNotFound, "wt missing")
	wantStatus(t, doHTTPJSON(t, http.MethodGet, g.url+"/status?wt=out/other", g.token, nil), http.StatusUnprocessableEntity, "wt through a symlink")

	// One outside /workspace is listed but not opened.
	gitIn(t, g.root, "worktree", "add", "-q", filepath.Join(g.tmp, "elsewhere"), "-b", "elsewhere", "main")
	l := list()
	found := false
	for _, w := range l {
		if w.Branch == "elsewhere" {
			found = w.Outside && w.Path == ""
		}
	}
	if len(l) != 5 || !found {
		t.Fatalf("outside worktree = %+v", l)
	}

	// Removing one with changes needs force; a deleted folder is pruned.
	remove := func(p string, force bool, want int) {
		t.Helper()
		wantStatus(t, doHTTPJSON(t, http.MethodPost, g.url+"/worktrees/remove", g.token, map[string]any{"path": p, "force": force}), want, "remove "+p)
	}
	_ = os.WriteFile(filepath.Join(g.root, wt, "dirty.txt"), []byte("x"), 0o644)
	remove(wt, false, http.StatusUnprocessableEntity)
	remove(wt, true, http.StatusOK)
	_ = os.RemoveAll(filepath.Join(g.root, ".hutch/worktrees/side"))
	remove(".hutch/worktrees/side", false, http.StatusOK)
	remove("", false, http.StatusBadRequest)
	remove(".", false, http.StatusBadRequest)
	if l := list(); len(l) != 3 || l[2].Path != ".hutch/worktrees/only-remote" {
		t.Fatalf("after removing = %+v", l)
	}
	if got := gitIn(t, g.root, "log", "-1", "--format=%s", "feat/two"); got != "two" {
		t.Fatalf("removing the worktree lost its branch: %q", got)
	}
}

func TestThreadDirWorkspaceAlias(t *testing.T) {
	b := api.Box{Path: "/home/me/app"}
	for in, want := range map[string]string{
		"":                                "/home/me/app",
		"/workspace":                      "/home/me/app",
		"/workspace/.hutch/worktrees/x":   "/home/me/app/.hutch/worktrees/x",
		"/home/me/app/.hutch/worktrees/x": "/home/me/app/.hutch/worktrees/x",
	} {
		if got, err := threadDir(b, in); err != nil || got != want {
			t.Fatalf("threadDir(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := threadDir(b, "/workspace2"); err == nil {
		t.Fatal("/workspace2 accepted")
	}
}
