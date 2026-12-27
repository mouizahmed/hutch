package server

import (
	"context"
	"encoding/base64"
	"encoding/hex"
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
	mu     sync.Mutex
	recipe map[string]string // .hutch/, path to content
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
	switch {
	case r.Method == http.MethodGet && path == "":
		fmt.Fprintf(w, `{"default_branch":"main","permissions":{"push":%v}}`, bob)
	case path == "/tags":
		fmt.Fprint(w, `[{"name":"v2"},{"name":"v1"}]`)
	case path == "/branches":
		fmt.Fprint(w, `[{"name":"dev"},{"name":"feature/x"},{"name":"main"}]`)
	case strings.HasPrefix(path, "/contents/.hutch"):
		dir, seen := strings.TrimPrefix(strings.TrimPrefix(path, "/contents/.hutch"), "/"), map[string]bool{}
		var entries []map[string]any
		for name, text := range g.recipe {
			rel, ok := strings.CutPrefix("/"+name, strings.TrimSuffix("/"+dir, "/")+"/")
			first, _, nested := strings.Cut(rel, "/")
			if !ok || seen[first] {
				continue
			}
			seen[first] = true
			if nested {
				entries = append(entries, map[string]any{"name": first, "type": "dir"})
			} else {
				entries = append(entries, map[string]any{"name": first, "type": "file", "size": len(text), "sha": hex.EncodeToString([]byte(name))})
			}
		}
		if entries == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(entries)
	case strings.HasPrefix(path, "/git/blobs/"):
		name, _ := hex.DecodeString(strings.TrimPrefix(path, "/git/blobs/"))
		fmt.Fprintf(w, `{"content":%q}`, base64.StdEncoding.EncodeToString([]byte(g.recipe[string(name)]))+"\n")
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func recipeServer(t *testing.T) (*Server, *fakeRepo) {
	t.Helper()
	s, _, _ := githubServer(t)
	g := &fakeRepo{}
	srv := httptest.NewServer(g)
	old := githubAPIBase
	githubAPIBase = srv.URL
	t.Cleanup(func() { srv.Close(); githubAPIBase = old })
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	return s, g
}

func TestRecipeImportFromGitHub(t *testing.T) {
	s, g := recipeServer(t)
	e, err := s.addEnvironment(t.Context(), api.EnvironmentParams{Slug: "bob", GitHub: "bob", Repos: []api.EnvironmentRepo{{Repo: "github.com/bob/app"}}})
	if err != nil {
		t.Fatal(err)
	}
	admin := &api.APIToken{Scopes: []string{"admin"}}
	args := map[string]any{"environment": "bob", "repo": "https://github.com/bob/app.git"}
	imported := func() error {
		_, err := mcpTool(t, s, admin, "hutch_import_recipe", args)
		return err
	}
	if err := imported(); err == nil || !strings.Contains(err.Error(), ".hutch") {
		t.Fatalf("without a .hutch/ = %v", err)
	}
	g.mu.Lock()
	g.recipe = map[string]string{"on-create.sh": "make\n", "conf/x": "\xff"}
	g.mu.Unlock()
	if err := imported(); err != nil {
		t.Fatal(err)
	}
	r, err := s.store.recipe(e.ID, 0)
	if err != nil || r.revision != 1 || len(r.files) != 2 || string(r.files["on-create.sh"]) != "make\n" || string(r.files["conf/x"]) != "\xff" {
		t.Fatalf("recipe = %+v, %v", r, err)
	}
	args["ref"] = "gone"
	if err := imported(); err == nil || !strings.Contains(err.Error(), "no branch, tag or commit") {
		t.Fatalf("at a ref that isn't there = %v", err)
	}
	args["repo"] = "gitlab.com/bob/app"
	if err := imported(); err == nil || !strings.Contains(err.Error(), "github.com") {
		t.Fatalf("another host = %v", err)
	}
	if history, err := mcpTool(t, s, admin, "hutch_restore_recipe", map[string]any{"environment": "bob"}); err != nil || !strings.Contains(history, "Imported from bob/app") {
		t.Fatalf("history = %s, %v", history, err)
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
		base, err := s.templateBranch(t.Context(), w, "app-template", workspace, tc.ref, io.Discard)
		if err != nil || base != tc.base {
			t.Errorf("%q: from %s, %v; want from %s", tc.ref, base, err, tc.base)
		}
		if got, want := git(box, "rev-parse", "HEAD"), git(origin, "rev-parse", tc.at); got != want || git(box, "branch", "--show-current") != "hutch/template" {
			t.Errorf("%q is at %s, want %s", tc.ref, got, want)
		}
	}
	if _, err := s.templateBranch(t.Context(), w, "app-template", workspace, "gone", io.Discard); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Errorf("a ref that isn't there: %v", err)
	}
}
