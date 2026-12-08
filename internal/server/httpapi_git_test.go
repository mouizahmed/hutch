package server

import (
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
		return decodeBody[struct {
			Status gitStatus `json:"status"`
		}](t, resp).Status
	}
	status := func() gitStatus {
		t.Helper()
		return decodeBody[gitStatus](t, doHTTPJSON(t, http.MethodGet, base+"/status", admin.Secret, nil))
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
	d := decodeBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, base+"/diff?path=a.txt", admin.Secret, nil))
	if !strings.Contains(d["diff"].(string), "+two") {
		t.Fatalf("unstaged diff = %v", d)
	}
	d = decodeBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, base+"/diff?mode=untracked&path=--force", admin.Secret, nil))
	if !strings.Contains(d["diff"].(string), "+x") {
		t.Fatalf("untracked diff = %v", d)
	}

	// Stage one file only; the other stays untracked. Then unstage and stage again.
	files = byPath(act("stage", map[string]any{"paths": []string{"a.txt"}}))
	if files["a.txt"].Index != "M" || files["a.txt"].Worktree != "." || files["--force"].Kind != "untracked" {
		t.Fatalf("after stage = %+v", files)
	}
	d = decodeBody[map[string]any](t, doHTTPJSON(t, http.MethodGet, base+"/diff?mode=staged&path=a.txt", admin.Secret, nil))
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
	if lg := decodeBody[logResp0](t, doHTTPJSON(t, http.MethodGet, base+"/log", admin.Secret, nil)); len(lg.Commits) != 2 || !lg.Commits[0].Unpushed || lg.Commits[1].Unpushed {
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
	draft := decodeBody[prDraft](t, doHTTPJSON(t, http.MethodGet, base+"/pr-draft?base=main", admin.Secret, nil))
	if draft.Title != "Change a.txt" || draft.Body != "with a body" || len(draft.Commits) != 1 {
		t.Fatalf("pr draft = %+v", draft)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodGet, base+"/pr-draft?base=-x", admin.Secret, nil), http.StatusBadRequest, "pr draft base as a flag")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/branch", admin.Secret, map[string]any{"branch": "bad..name"}), http.StatusUnprocessableEntity, "bad branch name")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/branch", admin.Secret, map[string]any{"branch": "-f"}), http.StatusBadRequest, "option as a branch")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, base+"/switch", admin.Secret, map[string]any{"branch": "nope"}), http.StatusUnprocessableEntity, "switch to a missing branch")
	branches := decodeBody[[]gitBranch](t, doHTTPJSON(t, http.MethodGet, base+"/branches", admin.Secret, nil))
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
	lg := decodeBody[logResp](t, doHTTPJSON(t, http.MethodGet, base+"/log?limit=1", admin.Secret, nil))
	if len(lg.Commits) != 1 || !lg.More || lg.Commits[0].Subject != "Change a.txt" || lg.Commits[0].Author != "dev" {
		t.Fatalf("log = %+v", lg)
	}
	// feature/x was pushed, so the commit is on a remote branch already.
	if lg.Commits[0].Unpushed {
		t.Fatalf("commit on origin/feature/x counted as unpushed: %+v", lg.Commits[0])
	}
	lg = decodeBody[logResp](t, doHTTPJSON(t, http.MethodGet, base+"/log?skip=1", admin.Secret, nil))
	if len(lg.Commits) != 1 || lg.Commits[0].Subject != "init" || lg.More || len(lg.Commits[0].Refs) == 0 {
		t.Fatalf("log skip = %+v", lg)
	}
	sha := gitIn(t, root, "rev-parse", "HEAD")
	cd := decodeBody[gitCommitDetail](t, doHTTPJSON(t, http.MethodGet, base+"/commits/"+sha[:7], admin.Secret, nil))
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
