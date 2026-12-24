package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSandboxWithoutRepositories(t *testing.T) {
	v := newRepoVM(t)
	call := func(method, p string, body any, want int) []byte {
		t.Helper()
		return wantStatus(t, doHTTPJSON(t, method, v.url+p, v.token, body), want, method+" "+p)
	}
	recipe := map[string]string{
		"on-create.sh": "echo run >> runs\n",
		"verify.sh":    "test -s runs\n",
		"services":     "web: true\n",
		"Dockerfile":   "FROM ubuntu\n",
	}
	var done opDoneHTTPResponse
	body := call(http.MethodPost, "/v1/environments", map[string]any{"name": "sand", "mode": "build_snapshot", "recipe": recipe}, http.StatusCreated)
	if err := json.Unmarshal(body, &done); err != nil || done.Template == nil {
		t.Fatalf("create: %s, %v", body, err)
	}
	t1, e := *done.Template, *done.Environment
	files, digest, err := v.s.store.allRecipeFiles(e.ID)
	if err != nil || len(files) != 4 {
		t.Fatalf("stored recipe = %v, %v", files, err)
	}
	if e.RecipeSource != api.RecipeHutch || t1.Version != 1 || t1.RecipeDigest != digest || t1.Commits == nil || len(t1.Commits) != 0 {
		t.Fatalf("environment %+v, template %+v", e, t1)
	}
	if !slices.ContainsFunc(v.services, func(s string) bool { return strings.Contains(s, recipeDir+"/services ") }) {
		t.Errorf("services installed by %q", v.services)
	}
	for _, name := range []string{".git", ".hutch"} {
		if _, err := os.Stat(filepath.Join(v.ws(t1.Box), name)); err == nil {
			t.Errorf("/workspace has %s", name)
		}
	}
	if got := readFile(t, filepath.Join(v.recipeDir(t1.Box), "on-create.sh")); got != recipe["on-create.sh"] {
		t.Errorf("on-create.sh = %q", got)
	}
	if _, err := os.Stat(filepath.Join(v.recipeDir(t1.Box), "Dockerfile")); err == nil {
		t.Error("the Dockerfile went into the box")
	}
	if got := readFile(t, filepath.Join(v.ws(t1.Box), "runs")); got != "run\n" {
		t.Fatalf("build ran on-create %q", got)
	}

	v.fork(e.ID, "work")
	if got := readFile(t, filepath.Join(v.ws("work"), "runs")); got != "run\nrun\n" {
		t.Fatalf("fork ran on-create %q", got)
	}
	w, err := v.s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	src, err := v.s.store.box("work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.s.forkEnvironmentBox(t.Context(), w, src, api.ForkParams{Source: "work", ID: "disk"}, io.Discard); err != nil {
		t.Fatal(err)
	}

	// Unchanged, the template box is reused; a recipe edit rebuilds it.
	marker := func() { _ = os.WriteFile(filepath.Join(v.ws(e.Slug+"-template"), "marker"), nil, 0o644) }
	reused := func(tmpl api.Template) bool {
		_, err := os.Stat(filepath.Join(v.ws(tmpl.Box), "marker"))
		return err == nil
	}
	call(http.MethodPost, "/v1/environments/sand/template-build", map[string]any{}, http.StatusOK)
	marker()
	if t2 := v.snapshot("sand", map[string]any{}); !reused(t2) || t2.RecipeDigest != digest {
		t.Fatalf("unchanged recipe rebuilt: %+v", t2)
	}
	call(http.MethodPost, "/v1/environments/sand/template-build", map[string]any{}, http.StatusOK)
	marker()
	_, sha, err := v.s.store.getRecipeFile(e.ID, "on-create.sh")
	if err != nil {
		t.Fatal(err)
	}
	call(http.MethodPut, "/v1/environments/sand/recipe/file", map[string]any{"path": "on-create.sh", "text": "echo new >> runs\n", "sha": sha}, http.StatusOK)
	t3 := v.snapshot("sand", map[string]any{})
	if reused(t3) || t3.Version != 3 || t3.RecipeDigest == digest || readFile(t, filepath.Join(v.ws(t3.Box), "runs")) != "new\n" {
		t.Fatalf("edited recipe: %+v", t3)
	}

	// Old versions are pruned but for the one boxes came from.
	if _, _, err := v.s.store.putConfig("machine", 0, "version = 1\nretention.template_versions = 1\n"); err != nil {
		t.Fatal(err)
	}
	v.s.pruneVersions(t.Context(), e.ID)
	left := func() (out []int) {
		versions, err := v.s.store.templates(e.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range versions {
			out = append(out, x.Version)
		}
		return out
	}
	if got := left(); !slices.Equal(got, []int{3, 1}) {
		t.Fatalf("versions = %v, want v1 kept for its boxes", got)
	}
	for _, id := range []string{"work", "disk"} {
		if err := v.s.removeBox(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	v.s.pruneVersions(t.Context(), e.ID)
	if got := left(); !slices.Equal(got, []int{3}) {
		t.Fatalf("versions = %v", got)
	}
}

func TestHutchRecipeFiles(t *testing.T) {
	v := newRepoVM(t)
	e := v.environment("sand", nil)
	base := "/v1/environments/sand/recipe"
	call := func(method, p string, body any, want int) []byte {
		t.Helper()
		return wantStatus(t, doHTTPJSON(t, method, v.url+base+p, v.token, body), want, method+" "+p)
	}
	get := func(name string) recipeFileHTTPResponse {
		t.Helper()
		var f recipeFileHTTPResponse
		_ = json.Unmarshal(call(http.MethodGet, "/file?path="+name, nil, http.StatusOK), &f)
		return f
	}
	version := func() int {
		t.Helper()
		got, err := v.s.store.environment(e.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.ConfigVersion
	}
	if f := get("on-create.sh"); f.Source != "hutch" || f.Text != "" || f.SHA != "" || !f.CanPush {
		t.Fatalf("missing file = %+v", f)
	}
	var saved recipeSavedHTTPResponse
	_ = json.Unmarshal(call(http.MethodPut, "/file", map[string]any{"path": "on-create.sh", "text": "a\n"}, http.StatusOK), &saved)
	if f := get("on-create.sh"); saved.Source != "hutch" || f.Text != "a\n" || f.SHA != saved.SHA || len(f.SHA) != 64 || version() != 2 {
		t.Fatalf("saved %+v, read %+v, version %d", saved, f, version())
	}
	call(http.MethodPut, "/file", map[string]any{"path": "on-create.sh", "text": "b\n"}, http.StatusConflict)
	call(http.MethodPut, "/file", map[string]any{"path": "on-create.sh", "text": "b\n", "sha": "stale"}, http.StatusConflict)
	call(http.MethodPut, "/file", map[string]any{"path": "hutch.toml", "text": "nope ="}, http.StatusBadRequest)
	call(http.MethodPut, "/file", map[string]any{"path": "../x", "text": "x"}, http.StatusBadRequest)
	call(http.MethodPut, "/file", map[string]any{"path": "verify.sh", "text": strings.Repeat("x", maxRecipeFileBytes+1)}, http.StatusBadRequest)
	call(http.MethodGet, "/file?path=nope", nil, http.StatusBadRequest)
	var info environmentRecipeSourceHTTPResponse
	_ = json.Unmarshal(call(http.MethodGet, "", nil, http.StatusOK), &info)
	if info.Source != "hutch" || !slices.Equal(info.Files, []string{"on-create.sh"}) || info.RepoHasRecipe || version() != 2 {
		t.Fatalf("info = %+v, version %d", info, version())
	}
	call(http.MethodDelete, "/file?path=on-create.sh", nil, http.StatusOK)
	call(http.MethodDelete, "/file?path=on-create.sh", nil, http.StatusNotFound)
	if version() != 3 {
		t.Fatalf("version = %d", version())
	}
	call(http.MethodPost, "/promote", nil, http.StatusBadRequest)
}

// recipeGitHub is bob/app with a .hutch/ (when has) and the Git Data API.
type recipeGitHub struct {
	*fakeRepo
	has  bool
	tree []map[string]string
	refs []string
}

func (g *recipeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/repos/bob/app")
	switch {
	case path == "/contents/.hutch" && g.has:
		fmt.Fprint(w, `[{"name":"verify.sh"}]`)
	case path == "/contents/.hutch/verify.sh" && g.has:
		fmt.Fprintf(w, `{"type":"file","sha":"v","size":11,"content":%q}`, base64.StdEncoding.EncodeToString([]byte("make check\n")))
	case path == "/git/commits/c1":
		fmt.Fprint(w, `{"tree":{"sha":"t1"}}`)
	case path == "/git/trees":
		var body struct {
			Base string              `json:"base_tree"`
			Tree []map[string]string `json:"tree"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Base != "t1" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		g.tree = body.Tree
		fmt.Fprint(w, `{"sha":"t2"}`)
	case path == "/git/commits":
		fmt.Fprint(w, `{"sha":"c2"}`)
	case r.Method == http.MethodPatch:
		g.refs = append(g.refs, path)
		fmt.Fprint(w, `{}`)
	default:
		g.fakeRepo.ServeHTTP(w, r)
	}
}

func TestRecipeSourceDefaultAndPromote(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(fmt.Sprintf("direct=%t", direct), func(t *testing.T) {
			s, repo := recipeServer(t)
			g := &recipeGitHub{fakeRepo: repo, has: true}
			fake := httptest.NewServer(g)
			t.Cleanup(fake.Close)
			githubAPIBase = fake.URL // recipeServer restores it
			admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
			if err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(s.HTTPHandler())
			t.Cleanup(ts.Close)
			call := func(method, p string, body any, want int) []byte {
				t.Helper()
				return wantStatus(t, doHTTPJSON(t, method, ts.URL+"/v1/environments"+p, admin.Secret, body), want, method+" "+p)
			}
			create := func(body map[string]any) api.Environment {
				t.Helper()
				body["repos"] = []map[string]any{{"repo": "github.com/bob/app"}}
				var done opDoneHTTPResponse
				_ = json.Unmarshal(call(http.MethodPost, "", body, http.StatusCreated), &done)
				return *done.Environment
			}
			if e := create(map[string]any{}); e.RecipeSource != api.RecipeRepo {
				t.Fatalf("with a .hutch/: %+v", e)
			}
			g.has = false
			if e := create(map[string]any{"slug": "bare"}); e.RecipeSource != api.RecipeHutch {
				t.Fatalf("without a .hutch/: %+v", e)
			}
			g.has = true
			call(http.MethodPost, "", map[string]any{"slug": "no", "recipe_source": "repo", "recipe": map[string]string{"verify.sh": "true"}, "repos": []map[string]any{{"repo": "github.com/bob/app"}}}, http.StatusBadRequest)
			call(http.MethodPost, "", map[string]any{"name": "no", "recipe_source": "repo"}, http.StatusBadRequest)
			e := create(map[string]any{"slug": "kept", "recipe": map[string]string{"on-create.sh": "npm ci\n", "verify.sh": "npm test\n"}})
			if e.RecipeSource != api.RecipeHutch || e.ConfigVersion != 1 {
				t.Fatalf("with a recipe: %+v", e)
			}
			var info environmentRecipeSourceHTTPResponse
			_ = json.Unmarshal(call(http.MethodGet, "/kept/recipe", nil, http.StatusOK), &info)
			if !info.RepoHasRecipe || info.Source != "hutch" || len(info.Files) != 2 {
				t.Fatalf("info = %+v", info)
			}

			var out recipePromoteHTTPResponse
			_ = json.Unmarshal(call(http.MethodPost, "/kept/recipe/promote", map[string]any{"direct": direct}, http.StatusOK), &out)
			if out.Commit != "c2" || out.Environment.RecipeSource != api.RecipeRepo || out.Environment.ConfigVersion != 2 {
				t.Fatalf("promote = %+v", out)
			}
			var paths []string
			for _, f := range g.tree {
				paths = append(paths, f["path"]+"="+f["content"])
			}
			if want := []string{".hutch/on-create.sh=npm ci\n", ".hutch/verify.sh=npm test\n"}; !slices.Equal(paths, want) {
				t.Fatalf("tree = %q", paths)
			}
			if direct {
				if out.Branch != "main" || out.PullRequest != "" || !slices.Equal(g.refs, []string{"/git/refs/heads/main"}) || len(g.pulls) != 0 {
					t.Fatalf("direct = %+v, refs %v, pulls %v", out, g.refs, g.pulls)
				}
			} else if !strings.HasPrefix(out.Branch, "hutch/setup-") || out.PullRequest == "" || len(g.pulls) != 1 || len(g.refs) != 0 {
				t.Fatalf("pull request = %+v, pulls %v", out, g.pulls)
			}
			call(http.MethodPost, "/kept/recipe/promote", nil, http.StatusBadRequest)
			call(http.MethodDelete, "/kept/recipe/file?path=verify.sh", nil, http.StatusBadRequest)

			// Kept in Hutch again, the recipe is the repository's, unless it has none.
			for _, has := range []bool{true, false} {
				g.has = has
				call(http.MethodPatch, "/kept", map[string]any{"recipe_source": "repo"}, http.StatusOK)
				call(http.MethodPatch, "/kept", map[string]any{"recipe_source": "hutch"}, http.StatusOK)
				files, _, err := s.store.allRecipeFiles(e.ID)
				if err != nil || len(files) != 1 || string(files["verify.sh"]) != "make check\n" {
					t.Fatalf("copied with has=%t: %q, %v", has, files, err)
				}
			}
		})
	}
}

func TestBoxPRInNestedRepository(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	e := v.environment("app", map[string]string{".": "app", "lib": "lib"})
	v.snapshot("app", map[string]any{})
	v.fork(e.ID, "work")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho \"https://github.com/acme/$(basename \"$(git config remote.origin.url)\" .git)/pull/1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	nested := filepath.Join(v.ws("work"), "lib")
	if err := os.WriteFile(filepath.Join(nested, "new"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, nested, "add", "new")
	gitIn(t, nested, "commit", "-qm", "new")
	var pr prHTTPResponse
	_ = json.Unmarshal(wantStatus(t, doHTTPJSON(t, http.MethodPost, v.url+"/v1/boxes/work/pr?repo=lib", v.token, map[string]any{}), http.StatusOK, "pr"), &pr)
	if pr.URL != "https://github.com/acme/lib/pull/1" {
		t.Fatalf("pr = %+v", pr)
	}
	if got := gitIn(t, v.origin("lib"), "log", "-1", "--format=%s", "hutch/work"); got != "new" {
		t.Fatalf("pushed %q", got)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodPost, v.url+"/v1/boxes/work/pr?repo=../x", v.token, map[string]any{}), http.StatusBadRequest, "pr outside")
}

func TestGitWithoutRepository(t *testing.T) {
	v := newRepoVM(t)
	e := v.environment("blank", nil)
	v.snapshot("blank", map[string]any{})
	v.fork(e.ID, "work")
	body := v.call(http.MethodGet, "/v1/boxes/work/git/status", nil, http.StatusNotFound)
	if !strings.Contains(string(body), "no Git repository at /workspace") {
		t.Fatalf("status = %s", body)
	}
}
