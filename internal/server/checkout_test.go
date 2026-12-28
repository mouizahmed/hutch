package server

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

// fails is the answer to a create of box that must fail and leave no box.
func (v *repoVM) fails(environment, box string) string {
	v.t.Helper()
	resp := doHTTPJSON(v.t, http.MethodPost, v.url+"/v1/boxes", v.token, map[string]any{"id": box, "environment": environment})
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if _, err := v.s.store.box(box); err == nil || resp.StatusCode < 400 {
		v.t.Errorf("%s was made: %d %s", box, resp.StatusCode, raw)
	}
	return string(raw)
}

// write puts content in file of the checkout at dir.
func write(t *testing.T, dir, file, content string) {
	t.Helper()
	to := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func contents(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// renameDefault makes origin's default branch name, at the commit main was.
func (v *repoVM) renameDefault(repo, name string) {
	v.t.Helper()
	gitIn(v.t, v.origin(repo), "branch", "-m", "main", name)
	gitIn(v.t, v.origin(repo), "symbolic-ref", "HEAD", "refs/heads/"+name)
}

// A new box starts on origin's newest commit whatever the template's build left
// in its checkout and whatever changed on origin since, whether it fetches for
// itself or the lead does, in the root repository and a nested one, and with a
// laptop's work (HUTCH-310).
func TestNewBoxesStartOnTheLatestBase(t *testing.T) {
	// left is what the build left in the checkout at dir, and then what origin
	// did; it returns the commit the box must start on.
	cases := map[string]func(v *repoVM, repo, dir string) string{
		"changed file": func(v *repoVM, repo, dir string) string {
			write(v.t, dir, "README", "build\n")
			return v.push(repo, "README", "new\n")
		},
		"untracked file origin added": func(v *repoVM, repo, dir string) string {
			write(v.t, dir, "added", "build\n")
			return v.push(repo, "added", "new\n")
		},
		"merge in progress": func(v *repoVM, repo, dir string) string {
			gitIn(v.t, dir, "checkout", "-q", "-b", "theirs")
			write(v.t, dir, "README", "theirs\n")
			gitIn(v.t, dir, "commit", "-qam", "theirs")
			gitIn(v.t, dir, "checkout", "-q", "-b", "ours", "HEAD~1")
			write(v.t, dir, "README", "ours\n")
			gitIn(v.t, dir, "commit", "-qam", "ours")
			// It stops at the conflict.
			_ = exec.Command("git", "-C", dir, "merge", "-q", "theirs").Run()
			return v.push(repo, "NEW", "new\n")
		},
		"rebase in progress": func(v *repoVM, repo, dir string) string {
			gitIn(v.t, dir, "checkout", "-q", "-b", "theirs")
			write(v.t, dir, "README", "theirs\n")
			gitIn(v.t, dir, "commit", "-qam", "theirs")
			gitIn(v.t, dir, "checkout", "-q", "-b", "ours", "HEAD~1")
			write(v.t, dir, "README", "ours\n")
			gitIn(v.t, dir, "commit", "-qam", "ours")
			_ = exec.Command("git", "-C", dir, "rebase", "-q", "theirs").Run()
			return v.push(repo, "NEW", "new\n")
		},
		"branch replaced by one under it": func(v *repoVM, repo, _ string) string {
			want := v.push(repo, "NEW", "new\n")
			gitIn(v.t, v.origin(repo), "branch", "-m", "other", "other/sub")
			return want
		},
		"force-pushed branch": func(v *repoVM, repo, _ string) string {
			dir := filepath.Join(v.tmp, "work", repo)
			gitIn(v.t, dir, "commit", "-q", "--amend", "-m", "rewritten")
			gitIn(v.t, dir, "push", "-q", "--force", "origin", "HEAD:main")
			return gitIn(v.t, dir, "rev-parse", "HEAD")
		},
		"failing hook": func(v *repoVM, repo, dir string) string {
			write(v.t, dir, ".git/hooks/post-checkout", "#!/bin/sh\nexit 1\n")
			write(v.t, dir, ".git/hooks/reference-transaction", "#!/bin/sh\nexit 1\n")
			return v.push(repo, "NEW", "new\n")
		},
		"renamed default branch": func(v *repoVM, repo, _ string) string {
			v.renameDefault(repo, "trunk")
			dir := filepath.Join(v.tmp, "work", repo)
			write(v.t, dir, "NEW", "new\n")
			gitIn(v.t, dir, "add", "-A")
			gitIn(v.t, dir, "commit", "-qm", "new")
			gitIn(v.t, dir, "push", "-q", "origin", "HEAD:trunk")
			return gitIn(v.t, dir, "rev-parse", "HEAD")
		},
	}
	// "lead" is a box without a network, which the lead fetches for.
	for path, toml := range map[string]string{"itself": "", "lead": "network.egress = \"deny\"\n"} {
		for name, change := range cases {
			t.Run(path+"/"+name, func(t *testing.T) {
				v := newRepoVM(t, "app", "lib")
				for _, repo := range []string{"app", "lib"} {
					gitIn(t, v.origin(repo), "branch", "other", "main")
				}
				v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "e",
					"repos":  []map[string]any{{"repo": "github.com/acme/app", "path": "."}, {"repo": "github.com/acme/lib", "path": "lib"}},
					"recipe": map[string]string{"hutch.toml": toml}}, http.StatusCreated)
				version := v.template("e", map[string]any{})
				built := v.ws(version.Box)
				want := map[string]string{".": change(v, "app", built), "lib": change(v, "lib", built+"/lib")}
				check := func(way, id string) {
					t.Helper()
					for repo, commit := range want {
						dir := filepath.Join(v.ws(id), repo)
						if got := gitIn(t, dir, "rev-parse", "HEAD"); got != commit {
							t.Errorf("%s: %s is at %s, want %s", way, repo, got, commit)
						}
						if got := gitIn(t, dir, "status", "--porcelain", "--untracked-files=no"); got != "" {
							t.Errorf("%s: %s: %q", way, repo, got)
						}
						for _, state := range []string{"MERGE_HEAD", "rebase-merge"} {
							if _, err := os.Stat(filepath.Join(dir, ".git", state)); err == nil {
								t.Errorf("%s: %s still has %s", way, repo, state)
							}
						}
					}
				}
				v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "work", "environment": "e"}, http.StatusCreated)
				check("new box", "work")
				env := v.detail("e").Environment.ID
				if _, err := v.s.boxFork(t.Context(), mustJSON(api.ForkParams{ID: "cloud", Environment: env, Credentials: []string{"*"},
					Branch: "mine", Commit: version.Commits["."], Delta: &api.Delta{}}), nil); err != nil {
					t.Fatalf("cloud: %v", err)
				}
				// The root is the laptop's commit.
				want["."] = version.Commits["."]
				check("cloud", "cloud")
			})
		}
	}
}

// A base branch that origin no longer has fails the create by name, though the
// template's checkout still knows it.
func TestNewBoxRefusesADeletedBase(t *testing.T) {
	for path, toml := range map[string]string{"itself": "", "lead": "network.egress = \"deny\"\n"} {
		for where, repos := range map[string][]map[string]any{
			"root":   {{"repo": "github.com/acme/app", "path": ".", "ref": "gone"}},
			"nested": {{"repo": "github.com/acme/app", "path": "."}, {"repo": "github.com/acme/lib", "path": "lib", "ref": "gone"}},
		} {
			t.Run(path+"/"+where, func(t *testing.T) {
				v := newRepoVM(t, "app", "lib")
				for _, repo := range []string{"app", "lib"} {
					gitIn(t, v.origin(repo), "branch", "gone", "main")
				}
				v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "e", "repos": repos,
					"recipe": map[string]string{"hutch.toml": toml}}, http.StatusCreated)
				version := v.template("e", map[string]any{})
				// As a build that had it checked out.
				for _, dir := range []string{v.ws(version.Box), v.ws(version.Box) + "/lib"} {
					if _, err := os.Stat(dir); err == nil {
						gitIn(t, dir, "branch", "-f", "gone", "origin/gone")
					}
				}
				for _, repo := range []string{"app", "lib"} {
					gitIn(t, v.origin(repo), "branch", "-D", "gone")
				}
				if body := v.fails("e", "work"); !strings.Contains(body, "gone") || !strings.Contains(body, "origin") {
					t.Errorf("refused with %s", body)
				}
				// A build of it says so too, rather than take the old commit.
				resp := doHTTPJSON(t, http.MethodPost, v.url+"/v1/environments/e/template-publish", v.token, map[string]any{})
				defer resp.Body.Close()
				done := readBody[opDoneHTTPResponse](t, resp)
				if done.Template != nil {
					t.Errorf("built %v from a deleted branch", done.Template.Commits)
				}
			})
		}
	}
}

// A secret file written over one Git tracks stays in a new box.
func TestNewBoxKeepsASecretOverATrackedFile(t *testing.T) {
	v := newRepoVM(t, "app")
	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "e",
		"repos": []map[string]any{{"repo": "github.com/acme/app", "path": "."}}}, http.StatusCreated)
	v.call(http.MethodPost, "/v1/environments/e/secrets/file", map[string]any{"path": "README", "text": "secret\n"}, http.StatusOK)
	v.template("e", map[string]any{})
	v.push("app", "README", "new\n")
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "work", "environment": "e"}, http.StatusCreated)
	if got := contents(v.ws("work") + "/README"); got != "secret\n" {
		t.Errorf("README is %q", got)
	}
}

// Submodules are there in a template and in each new box, at what the new base
// records, and one that may not be fetched fails the create.
func TestSubmodules(t *testing.T) {
	old := submoduleProtocols
	submoduleProtocols = "https:file"
	t.Cleanup(func() { submoduleProtocols = old })
	for path, toml := range map[string]string{"itself": "", "lead": "network.egress = \"deny\"\n"} {
		t.Run(path, func(t *testing.T) {
			v := newRepoVM(t, "app", "sub")
			app := filepath.Join(v.tmp, "work", "app")
			gitIn(t, app, "-c", "protocol.file.allow=always", "submodule", "add", "-q", v.origin("sub"), "mod")
			gitIn(t, app, "config", "-f", ".gitmodules", "submodule.mod.url", "https://github.com/acme/sub.git")
			v.push("app", "NEW", "x\n")
			v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "e",
				"repos": []map[string]any{{"repo": "github.com/acme/app", "path": "."}}, "recipe": map[string]string{"hutch.toml": toml}}, http.StatusCreated)
			version := v.template("e", map[string]any{})
			if got := contents(v.ws(version.Box) + "/mod/README"); got != "sub\n" {
				t.Errorf("template: %q", got)
			}
			// What a build does to it goes in a new box.
			write(t, v.ws(version.Box), "mod/README", "build\n")
			v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "work", "environment": "e"}, http.StatusCreated)
			if got := contents(v.ws("work") + "/mod/README"); got != "sub\n" {
				t.Errorf("new box: %q", got)
			}
			// Work in a submodule isn't copied from the box, which says so; the
			// box made from its work has the submodule as recorded.
			write(t, v.ws("work"), "mod/README", "mine\n")
			capture := exec.Command("sh", "-ec", captureBoxWorkScript, "sh", version.Commits["."])
			var warned strings.Builder
			capture.Dir, capture.Stderr = v.ws("work"), &warned
			if err := capture.Run(); err != nil || !strings.Contains(warned.String(), "warning: the submodule mod") {
				t.Errorf("capture: %v %q", err, warned.String())
			}
			if _, err := v.s.boxFork(t.Context(), mustJSON(api.ForkParams{ID: "moved", WorkFrom: "work", Credentials: []string{"*"}}), nil); err != nil {
				t.Fatalf("work from a box: %v", err)
			}
			if got := contents(v.ws("moved") + "/mod/README"); got != "sub\n" {
				t.Errorf("work from a box: %q", got)
			}
			// A secret file in a submodule is as hidden from Git as any other.
			v.call(http.MethodPost, "/v1/environments/e/secrets/file", map[string]any{"path": "mod/.env", "text": "A=1"}, http.StatusOK)
			t2 := v.template("e", map[string]any{})
			if got := gitIn(t, v.ws(t2.Box)+"/mod", "status", "--porcelain"); got != "" {
				t.Errorf("secret in a submodule shows: %q", got)
			}
			v.call(http.MethodPost, "/v1/environments/e/template-box", map[string]any{}, http.StatusOK)
			if got := contents(v.ws("e-template") + "/mod/README"); got != "sub\n" {
				t.Errorf("template box: %q", got)
			}
		})
	}
	for name, url := range map[string]string{"a path": "/etc", "a file URL": "file:///etc", "a helper": "ext::sh -c true", "a missing one": "https://github.com/acme/none.git"} {
		t.Run("refused: "+name, func(t *testing.T) {
			if name != "a missing one" {
				submoduleProtocols = old
				defer func() { submoduleProtocols = "https:file" }()
			}
			v := newRepoVM(t, "app")
			v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "e",
				"repos": []map[string]any{{"repo": "github.com/acme/app", "path": "."}}}, http.StatusCreated)
			v.template("e", map[string]any{})
			app := filepath.Join(v.tmp, "work", "app")
			write(t, app, ".gitmodules", "[submodule \"mod\"]\n\tpath = mod\n\turl = "+url+"\n")
			gitIn(t, app, "add", ".gitmodules")
			gitIn(t, app, "update-index", "--add", "--cacheinfo", "160000,"+gitIn(t, app, "rev-parse", "HEAD")+",mod")
			gitIn(t, app, "commit", "-qm", "submodule")
			gitIn(t, app, "push", "-q", "origin", "HEAD:main")
			// The template has no submodule yet, so the box has to fetch it.
			if body := v.fails("e", "work"); !strings.Contains(body, "submodule") {
				t.Errorf("refused with %s", body)
			}
		})
	}
}
