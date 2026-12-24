package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/setupprompt"
)

// The file hutch init leaves in .hutch/ is the prompt the server writes into the
// template box it boots: both are setupprompt.Render of the environment's slug.
func TestWriteSetupPromptMatchesServerRender(t *testing.T) {
	dir := t.TempDir()
	if err := writeSetupPrompt(dir, "demo"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "SETUP_PROMPT.md"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := setupprompt.Render("demo", false)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("init's file differs from the rendered prompt:\n%s", got)
	}
}

func TestFindEnvironment(t *testing.T) {
	root := func(repo string) []api.EnvironmentRepo {
		return []api.EnvironmentRepo{{Repo: repo, Path: api.RootPath}}
	}
	ps := []api.Environment{
		{ID: "env_000000000001", Slug: "app", Repos: root("github.com/acme/app")},
		{ID: "env_000000000002", Slug: "app-2", Repos: root("github.com/acme/other")},
		{ID: "env_000000000003", Slug: "sandbox", Repos: root("github.com/acme/other")},
	}
	for ref, want := range map[string]string{
		"env_000000000002":    "app-2",
		"sandbox":             "sandbox",
		"github.com/acme/app": "app",
	} {
		if got, err := findEnvironment(ps, ref); err != nil || got.Slug != want {
			t.Errorf("findEnvironment(%q) = %q, %v, want %q", ref, got.Slug, err, want)
		}
	}
	for _, ref := range []string{"nope", "github.com/acme/other"} {
		if got, err := findEnvironment(ps, ref); err == nil {
			t.Errorf("findEnvironment(%q) = %q, want an error", ref, got.Slug)
		}
	}
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// quietGitMaintenance stops git from starting background maintenance (auto
// gc, repacks, commit-graph writes) in a test repo after a fetch or commit. A
// detached one can still be writing .git when the test ends, and then
// t.TempDir's cleanup fails with "directory not empty".
func quietGitMaintenance(t *testing.T, repo string) {
	t.Helper()
	for _, kv := range [][2]string{{"maintenance.auto", "false"}, {"gc.auto", "0"}, {"gc.autoDetach", "false"}, {"fetch.writeCommitGraph", "false"}} {
		runGitTest(t, repo, "config", kv[0], kv[1])
	}
}

func initTemplateTestRepos(t *testing.T, initialFiles map[string]string) (remote, local, box string) {
	t.Helper()
	remote = filepath.Join(t.TempDir(), "remote.git")
	runGitTest(t, ".", "init", "--bare", "--initial-branch=main", remote)

	local = filepath.Join(t.TempDir(), "local")
	runGitTest(t, ".", "clone", "-q", remote, local)
	runGitTest(t, local, "config", "user.name", "Test User")
	quietGitMaintenance(t, local)
	runGitTest(t, local, "config", "user.email", "test@example.com")
	for rel, content := range initialFiles {
		p := filepath.Join(local, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGitTest(t, local, "add", "-A")
	runGitTest(t, local, "commit", "-q", "-m", "initial commit")
	runGitTest(t, local, "push", "-q", "-u", "origin", "main")

	box = filepath.Join(t.TempDir(), "box")
	runGitTest(t, ".", "clone", "-q", remote, box)
	runGitTest(t, box, "config", "user.name", "Box User")
	quietGitMaintenance(t, box)
	runGitTest(t, box, "config", "user.email", "box@example.com")
	return remote, local, box
}

func templateBoxSession(t *testing.T, environment, boxID, boxDir string) *yamux.Session {
	t.Helper()
	mux := rpc.Mux{
		api.EnvironmentList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return []api.Environment{}, nil
		},
		api.BoxList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return []api.Box{{
				ID:          boxID,
				Environment: environment,
				Kind:        api.BoxTemplate,
				State:       api.BoxRunning,
			}}, nil
		},
		api.BoxExec: func(ctx context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var e api.ExecParams
			if err := rpc.Decode(raw, &e); err != nil {
				return nil, err
			}
			if e.ID != boxID {
				return nil, rpc.Errorf(rpc.NotFound, "unknown box %s", e.ID)
			}
			dir := boxDir
			if e.Dir != "" && e.Dir != "/workspace" {
				dir = e.Dir
			}
			cmd := exec.CommandContext(ctx, e.Argv[0], e.Argv[1:]...)
			cmd.Dir = dir
			stdout, stderr := out.Writers()
			cmd.Stdout = stdout
			cmd.Stderr = stderr
			err := cmd.Run()
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return rpc.ExitCode(ee.ExitCode()), nil
			}
			if err != nil {
				return nil, err
			}
			return rpc.ExitCode(0), nil
		},
	}

	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = nil
	cfg.Logger = log.New(io.Discard, "", 0)
	srv, err := yamux.Server(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	go rpc.Serve(context.Background(), srv, mux, nil)
	t.Cleanup(func() {
		cli.Close()
		srv.Close()
	})
	return cli
}

func TestTemplateWork(t *testing.T) {
	const environment = "github.com/acme/demo"
	const boxID = "demo-template"

	t.Run("no .hutch on disk and untracked", func(t *testing.T) {
		_, local, box := initTemplateTestRepos(t, map[string]string{"README.md": "hello\n"})
		headBefore := runGitTest(t, box, "rev-parse", "HEAD")

		sess := templateBoxSession(t, environment, boxID, box)
		commits, err := templateWork(context.Background(), sess, environment, local)
		if err != nil {
			t.Fatalf("templateWork: %v", err)
		}
		if len(commits) != 0 {
			t.Fatalf("commits = %v, want none", commits)
		}
		if headAfter := runGitTest(t, box, "rev-parse", "HEAD"); headAfter != headBefore {
			t.Fatalf("box HEAD changed: %s -> %s", headBefore, headAfter)
		}
		if got := runGitTest(t, local, "rev-parse", templateBranch); got != headBefore {
			t.Fatalf("%s = %s, want %s", templateBranch, got, headBefore)
		}
	})

	t.Run("empty .hutch directory on disk and untracked", func(t *testing.T) {
		_, local, box := initTemplateTestRepos(t, map[string]string{"README.md": "hello\n"})
		if err := os.MkdirAll(filepath.Join(box, ".hutch"), 0o755); err != nil {
			t.Fatal(err)
		}
		headBefore := runGitTest(t, box, "rev-parse", "HEAD")

		sess := templateBoxSession(t, environment, boxID, box)
		commits, err := templateWork(context.Background(), sess, environment, local)
		if err != nil {
			t.Fatalf("templateWork: %v", err)
		}
		if len(commits) != 0 {
			t.Fatalf("commits = %v, want none", commits)
		}
		if headAfter := runGitTest(t, box, "rev-parse", "HEAD"); headAfter != headBefore {
			t.Fatalf("box HEAD changed: %s -> %s", headBefore, headAfter)
		}
	})

	t.Run("tracked .hutch deleted on disk", func(t *testing.T) {
		_, local, box := initTemplateTestRepos(t, map[string]string{
			"README.md":         "hello\n",
			".hutch/Dockerfile": "FROM scratch\n",
		})
		headBefore := runGitTest(t, box, "rev-parse", "HEAD")
		if err := os.RemoveAll(filepath.Join(box, ".hutch")); err != nil {
			t.Fatal(err)
		}

		sess := templateBoxSession(t, environment, boxID, box)
		commits, err := templateWork(context.Background(), sess, environment, local)
		if err != nil {
			t.Fatalf("templateWork: %v", err)
		}
		if len(commits) != 1 {
			t.Fatalf("commits = %v, want 1 commit", commits)
		}
		headAfter := runGitTest(t, box, "rev-parse", "HEAD")
		if headAfter == headBefore {
			t.Fatal("expected a commit deleting tracked .hutch")
		}
		if tree := runGitTest(t, box, "ls-tree", "-r", "--name-only", headAfter, "--", ".hutch"); tree != "" {
			t.Fatalf("expected .hutch to be removed at %s, got %q", headAfter, tree)
		}
		if got := runGitTest(t, local, "rev-parse", templateBranch); got != headAfter {
			t.Fatalf("%s = %s, want %s", templateBranch, got, headAfter)
		}
	})

	t.Run("tracked .hutch already staged for deletion with git rm", func(t *testing.T) {
		_, local, box := initTemplateTestRepos(t, map[string]string{
			"README.md":         "hello\n",
			".hutch/Dockerfile": "FROM scratch\n",
		})
		headBefore := runGitTest(t, box, "rev-parse", "HEAD")
		runGitTest(t, box, "rm", "-rq", ".hutch")

		sess := templateBoxSession(t, environment, boxID, box)
		commits, err := templateWork(context.Background(), sess, environment, local)
		if err != nil {
			t.Fatalf("templateWork: %v", err)
		}
		if len(commits) != 1 {
			t.Fatalf("commits = %v, want 1 commit", commits)
		}
		headAfter := runGitTest(t, box, "rev-parse", "HEAD")
		if headAfter == headBefore {
			t.Fatal("expected a commit for staged .hutch deletion")
		}
		if tree := runGitTest(t, box, "ls-tree", "-r", "--name-only", headAfter, "--", ".hutch"); tree != "" {
			t.Fatalf("expected .hutch to be removed at %s, got %q", headAfter, tree)
		}
	})

	t.Run(".hutch added and modified on disk", func(t *testing.T) {
		_, local, box := initTemplateTestRepos(t, map[string]string{"README.md": "hello\n"})
		if err := os.MkdirAll(filepath.Join(box, ".hutch"), 0o755); err != nil {
			t.Fatal(err)
		}
		dockerfile := filepath.Join(box, ".hutch", "Dockerfile")
		if err := os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		sess := templateBoxSession(t, environment, boxID, box)
		commits, err := templateWork(context.Background(), sess, environment, local)
		if err != nil {
			t.Fatalf("templateWork add: %v", err)
		}
		if len(commits) != 1 {
			t.Fatalf("commits = %v, want 1 commit", commits)
		}
		addHead := runGitTest(t, box, "rev-parse", "HEAD")
		if got := runGitTest(t, box, "show", addHead+":.hutch/Dockerfile"); got != "FROM scratch" {
			t.Fatalf("added Dockerfile = %q", got)
		}

		if err := os.WriteFile(dockerfile, []byte("FROM alpine:3.20\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		commits, err = templateWork(context.Background(), sess, environment, local)
		if err != nil {
			t.Fatalf("templateWork modify: %v", err)
		}
		if len(commits) != 2 {
			t.Fatalf("commits = %v, want 2 commits ahead of local HEAD", commits)
		}
		modHead := runGitTest(t, box, "rev-parse", "HEAD")
		if got := runGitTest(t, box, "show", modHead+":.hutch/Dockerfile"); got != "FROM alpine:3.20" {
			t.Fatalf("modified Dockerfile = %q", got)
		}
	})
}

func TestReadRecipeAndTemplateParamsWithoutRecipeDir(t *testing.T) {
	const environment = "github.com/acme/demo"
	const boxID = "demo-template"
	_, local, box := initTemplateTestRepos(t, map[string]string{"README.md": "hello\n"})

	// Writing only .hutch/hutch.toml locally (as confirmSettings does) should
	// still leave the recipe clean and produce empty recipe files at HEAD.
	if err := os.MkdirAll(filepath.Join(local, ".hutch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, ".hutch", "hutch.toml"), []byte("version = 1\n[size]\ncpu = 1\nmemory = \"1G\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess := templateBoxSession(t, environment, boxID, box)
	r, err := readRecipe(context.Background(), sess, environment, local)
	if err != nil {
		t.Fatalf("readRecipe: %v", err)
	}
	if !r.ready() {
		t.Fatalf("expected recipe to be ready, got changed=%v commits=%v unpushed=%v", r.changed, r.commits, r.unpushed)
	}

	cfg := config.New()
	tp, err := templateParams(&config.Repo{ID: environment, Root: local}, cfg, true)
	if err != nil {
		t.Fatalf("templateParams: %v", err)
	}
	if len(tp.Recipe) != 0 {
		t.Fatalf("tp.Recipe = %v, want empty", tp.Recipe)
	}
}
