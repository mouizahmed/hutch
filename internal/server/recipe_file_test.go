package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// fakeRepo answers for one repository, bob/app, that alice can read and bob push to.
type fakeRepo struct {
	mu       sync.Mutex
	branches map[string]string // branch → on-create.sh, "" for none
	pulls    []string
	failPut  bool
	failPull bool
}

func (g *fakeRepo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("X-OAuth-Scopes", "repo")
	bob := strings.HasSuffix(r.Header.Get("Authorization"), bobToken)
	if r.URL.Path == "/user" {
		login := "alice"
		if bob {
			login = "bob"
		}
		fmt.Fprintf(w, `{"id":1,"login":%q}`, login)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/repos/bob/app")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	sha := func(text string) string { return fmt.Sprintf("sha-%x", text) }
	switch {
	case r.Method == http.MethodGet && path == "":
		fmt.Fprintf(w, `{"default_branch":"main","permissions":{"push":%v}}`, bob)
	case path == "/tags":
		fmt.Fprint(w, `[{"name":"v2"},{"name":"v1"}]`)
	case path == "/branches":
		fmt.Fprint(w, `[{"name":"dev"},{"name":"feature/x"},{"name":"main"}]`)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/git/ref/heads/"):
		if _, ok := g.branches[strings.TrimPrefix(path, "/git/ref/heads/")]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"object":{"sha":"c1"}}`)
	case r.Method == http.MethodPost && path == "/git/refs":
		g.branches[strings.TrimPrefix(body["ref"].(string), "refs/heads/")] = g.branches["main"]
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodDelete:
		delete(g.branches, strings.TrimPrefix(path, "/git/refs/heads/"))
		w.WriteHeader(http.StatusNoContent)
	case path == "/contents/.hutch/on-create.sh" && r.Method == http.MethodGet:
		text := g.branches[r.URL.Query().Get("ref")]
		if text == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"type":"file","sha":%q,"size":%d,"content":%q}`, sha(text), len(text), base64.StdEncoding.EncodeToString([]byte(text))+"\n")
	case path == "/contents/.hutch/on-create.sh" && r.Method == http.MethodPut:
		if g.failPut {
			w.WriteHeader(http.StatusUnprocessableEntity)
			fmt.Fprint(w, `{"message":"no thanks"}`)
			return
		}
		text, _ := base64.StdEncoding.DecodeString(body["content"].(string))
		g.branches[body["branch"].(string)] = string(text)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"commit":{"sha":"c2"}}`)
	case r.Method == http.MethodPost && path == "/pulls":
		if g.failPull {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"pull requests are off"}`)
			return
		}
		g.pulls = append(g.pulls, fmt.Sprint(body["title"], " ", body["head"], "→", body["base"]))
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"html_url":"https://github.com/bob/app/pull/1"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func recipeServer(t *testing.T) (*Server, *fakeRepo) {
	t.Helper()
	s, _, _ := githubServer(t)
	g := &fakeRepo{branches: map[string]string{"main": ""}}
	srv := httptest.NewServer(g)
	old := githubAPIBase
	githubAPIBase = srv.URL
	t.Cleanup(func() { srv.Close(); githubAPIBase = old })
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	return s, g
}

func TestRecipeFileSave(t *testing.T) {
	s, g := recipeServer(t)
	ctx := t.Context()
	const repo = "https://github.com/bob/app.git"

	f, err := s.readRecipeFile(ctx, repo, "on-create.sh", "", "")
	if err != nil || f.SHA != "" || f.Text != "" || f.Branch != "main" || !f.CanPush || f.Account != "bob" {
		t.Fatalf("a missing file = %+v, %v; want none, on main, as bob", f, err)
	}

	// A new file goes on its own branch with a pull request; main is untouched.
	got, err := s.saveRecipeFile(ctx, recipeFileHTTPRequest{Repo: repo, Path: "on-create.sh", Text: "npm ci\n"})
	if err != nil || got.PullRequest == "" || got.Commit != "c2" || g.branches[got.Branch] != "npm ci\n" || g.branches["main"] != "" {
		t.Fatalf("save = %+v, %v; branches %v", got, err, g.branches)
	}
	if want := "Add .hutch/on-create.sh " + got.Branch + "→main"; len(g.pulls) != 1 || g.pulls[0] != want {
		t.Errorf("pull requests %q, want %q", g.pulls, want)
	}

	// Direct commits go to the branch itself.
	got, err = s.saveRecipeFile(ctx, recipeFileHTTPRequest{Repo: repo, Path: "on-create.sh", Text: "npm ci\n", Direct: true})
	if err != nil || got.Branch != "main" || got.PullRequest != "" || g.branches["main"] != "npm ci\n" {
		t.Fatalf("direct save = %+v, %v; branches %v", got, err, g.branches)
	}

	// An edit from before that commit is refused.
	_, err = s.saveRecipeFile(ctx, recipeFileHTTPRequest{Repo: repo, Path: "on-create.sh", Text: "pnpm i\n", Direct: true})
	if rpc.KindOf(err) != rpc.Conflict || g.branches["main"] != "npm ci\n" {
		t.Errorf("stale save: %v; main %q", err, g.branches["main"])
	}

	f, err = s.readRecipeFile(ctx, repo, "on-create.sh", "", "")
	if err != nil || f.Text != "npm ci\n" {
		t.Fatalf("read back %+v, %v", f, err)
	}
	// A commit GitHub refuses leaves no branch behind.
	n := len(g.branches)
	g.failPut = true
	if _, err = s.saveRecipeFile(ctx, recipeFileHTTPRequest{Repo: repo, Path: "on-create.sh", Text: "pnpm i\n", SHA: f.SHA}); err == nil || !strings.Contains(err.Error(), "no thanks") {
		t.Errorf("refused commit: %v, want GitHub's message", err)
	}
	if len(g.branches) != n {
		t.Errorf("a refused commit left a branch: %v", g.branches)
	}
	// One whose pull request fails is still a pushed commit.
	g.failPut, g.failPull = false, true
	got, err = s.saveRecipeFile(ctx, recipeFileHTTPRequest{Repo: repo, Path: "on-create.sh", Text: "pnpm i\n", SHA: f.SHA})
	if err != nil || !strings.Contains(got.Note, "pull requests are off") || g.branches[got.Branch] != "pnpm i\n" {
		t.Errorf("failed pull request = %+v, %v", got, err)
	}
}

func TestRecipeFileRefusals(t *testing.T) {
	s, _ := recipeServer(t)
	for _, tc := range []struct {
		name string
		req  recipeFileHTTPRequest
		kind rpc.Kind
	}{
		{"not a recipe file", recipeFileHTTPRequest{Repo: "github.com/bob/app", Path: "../.github/workflows/ci.yml", Text: "x"}, rpc.Invalid},
		{"empty", recipeFileHTTPRequest{Repo: "github.com/bob/app", Path: "on-create.sh", Text: " \n"}, rpc.Invalid},
		{"another host", recipeFileHTTPRequest{Repo: "gitlab.com/bob/app", Path: "on-create.sh", Text: "x"}, rpc.Invalid},
		{"no such branch", recipeFileHTTPRequest{Repo: "github.com/bob/app", Path: "on-create.sh", Text: "x", Branch: "gone"}, rpc.Invalid},
		{"an account that only reads", recipeFileHTTPRequest{Repo: "github.com/bob/app", Path: "on-create.sh", Text: "x", GitHub: "alice"}, rpc.Forbidden},
		{"unseen repository", recipeFileHTTPRequest{Repo: "github.com/bob/other", Path: "on-create.sh", Text: "x"}, rpc.NotFound},
	} {
		if _, err := s.saveRecipeFile(t.Context(), tc.req); rpc.KindOf(err) != tc.kind {
			t.Errorf("%s: %v (kind %q), want %q", tc.name, err, rpc.KindOf(err), tc.kind)
		}
	}
	// An environment is reached as its own account, never another that could push.
	if _, err := s.store.addTestEnvironment("github.com/bob/app", "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.linkEnvironment("github.com/bob/app", "alice"); err != nil {
		t.Fatal(err)
	}
	if f, err := s.readRecipeFile(t.Context(), "github.com/bob/app", "on-create.sh", "", ""); err != nil || f.Account != "alice" || f.CanPush {
		t.Errorf("an environment linked to alice was read as %+v, %v", f, err)
	}
}

func TestBranchesOnGitHub(t *testing.T) {
	s, _ := recipeServer(t)
	got, err := s.branchesOnGitHub(t.Context(), "github.com/bob/app", "")
	if err != nil || got.Default != "main" || !slices.Equal(got.Branches, []string{"main", "dev", "feature/x"}) || !slices.Equal(got.Tags, []string{"v2", "v1"}) {
		t.Errorf("branches = %+v, %v; want main first, and the tags", got, err)
	}
	if _, err := s.branchesOnGitHub(t.Context(), "gitlab.com/bob/app", ""); rpc.KindOf(err) != rpc.Invalid {
		t.Errorf("another host: %v", err)
	}
}

// A template box starts from the ref it was asked for, on its own branch.
func TestTemplateBranch(t *testing.T) {
	root := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "init.defaultBranch=main"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	origin, box := filepath.Join(root, "origin"), filepath.Join(root, "box")
	git(root, "init", "-q", origin)
	git(origin, "commit", "-q", "--allow-empty", "-m", "one")
	git(origin, "tag", "v1")
	git(origin, "commit", "-q", "--allow-empty", "-m", "two")
	git(origin, "checkout", "-q", "-b", "feature/x")
	git(origin, "commit", "-q", "--allow-empty", "-m", "three")
	git(origin, "checkout", "-q", "main")

	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 8192}, rpc.Mux{
		api.BoxExec: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			_ = json.Unmarshal(raw, &p)
			cmd := exec.Command(p.Argv[0], p.Argv[1:]...)
			cmd.Dir = box
			cmd.Stdout, cmd.Stderr = out.Writers()
			_ = cmd.Run()
			return rpc.ExitCode(cmd.ProcessState.ExitCode()), nil
		},
	}, nil)
	githubBox(t, s, "app-template", "github.com/bob/app", api.BoxRunning)
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ ref, at, base string }{
		{"", "main", "main"},
		{"feature/x", "feature/x", "feature/x"},
		{"v1", "v1", "main"},
	} {
		if err := os.RemoveAll(box); err != nil {
			t.Fatal(err)
		}
		git(root, "clone", "-q", origin, box)
		branch, base, err := s.templateBranch(t.Context(), w, "app-template", tc.ref, io.Discard)
		if err != nil || branch != "hutch/template" || base != tc.base {
			t.Errorf("%q: %s from %s, %v; want hutch/template from %s", tc.ref, branch, base, err, tc.base)
		}
		if got, want := git(box, "rev-parse", "HEAD"), git(origin, "rev-parse", tc.at); got != want || git(box, "branch", "--show-current") != "hutch/template" {
			t.Errorf("%q is at %s, want %s", tc.ref, got, want)
		}
	}
	if _, _, err := s.templateBranch(t.Context(), w, "app-template", "gone", io.Discard); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Errorf("a ref that isn't there: %v", err)
	}
}
