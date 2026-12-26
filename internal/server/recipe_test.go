package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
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
	stored, err := v.s.store.recipe(e.ID, 0)
	if err != nil || len(stored.files) != 4 || stored.revision != 1 || e.ConfigVersion != 1 {
		t.Fatalf("stored recipe = %+v, %v", stored, err)
	}
	digest := stored.digest
	if t1.Version != 1 || t1.RecipeDigest != digest || t1.Commits == nil || len(t1.Commits) != 0 {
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
	sha := contentDigest(stored.files["on-create.sh"])
	call(http.MethodPut, "/v1/environments/sand/recipe/file", map[string]any{"path": "on-create.sh", "text": "echo new >> runs\n", "sha": sha}, http.StatusOK)
	t3 := v.snapshot("sand", map[string]any{})
	if versions, err := v.s.store.templates(e.ID); err != nil || versions[0].RecipeRevision != 2 || versions[1].RecipeRevision != 1 {
		t.Fatalf("templates = %+v, %v", versions, err)
	}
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

func TestRecipeFilesAndRevisions(t *testing.T) {
	v := newRepoVM(t)
	e := v.environment("sand", nil)
	call := func(method, p string, body any, want int, out any) {
		t.Helper()
		raw := wantStatus(t, doHTTPJSON(t, method, v.url+"/v1/environments/sand/recipe"+p, v.token, body), want, method+" "+p)
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatalf("%s %s: %v: %s", method, p, err, raw)
			}
		}
	}
	get := func(query string) (f recipeFileHTTPResponse) {
		t.Helper()
		call(http.MethodGet, "/file?path="+query, nil, http.StatusOK, &f)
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
	if f := get("on-create.sh"); f != (recipeFileHTTPResponse{Path: "on-create.sh"}) {
		t.Fatalf("missing file = %+v", f)
	}
	var saved recipeSavedHTTPResponse
	call(http.MethodPut, "/file", map[string]any{"path": "on-create.sh", "text": "a\n"}, http.StatusOK, &saved)
	if f := get("on-create.sh"); saved.Revision != 1 || f.Text != "a\n" || f.SHA != saved.SHA || f.Revision != 1 || version() != 2 {
		t.Fatalf("saved %+v, read %+v, version %d", saved, f, version())
	}
	call(http.MethodPut, "/file", map[string]any{"path": "on-create.sh", "text": "b\n"}, http.StatusConflict, nil)
	call(http.MethodPut, "/file", map[string]any{"path": "on-create.sh", "text": "b\n", "sha": "stale"}, http.StatusConflict, nil)
	call(http.MethodPut, "/file", map[string]any{"path": "hutch.toml", "text": "nope ="}, http.StatusBadRequest, nil)
	for _, p := range []string{"../x", "/x", "a/../b", "", "."} {
		call(http.MethodPut, "/file", map[string]any{"path": p, "text": "x"}, http.StatusBadRequest, nil)
	}
	call(http.MethodPut, "/file", map[string]any{"path": "big", "text": strings.Repeat("x", maxRecipeBytes)}, http.StatusBadRequest, nil)
	// Saving what's there makes no revision.
	call(http.MethodPut, "/file", map[string]any{"path": "on-create.sh", "text": "a\n", "sha": saved.SHA}, http.StatusOK, &saved)
	if saved.Revision != 1 || version() != 2 {
		t.Fatalf("saved unchanged: %+v, version %d", saved, version())
	}
	call(http.MethodPut, "/file", map[string]any{"path": "conf/nginx.conf", "text": "x\n"}, http.StatusOK, nil)
	call(http.MethodDelete, "/file?path=on-create.sh", nil, http.StatusOK, nil)
	call(http.MethodDelete, "/file?path=on-create.sh", nil, http.StatusNotFound, nil)
	var info recipeHTTPResponse
	call(http.MethodGet, "", nil, http.StatusOK, &info)
	if info.Revision != 3 || !slices.Equal(info.Files, []string{"conf/nginx.conf"}) || version() != 4 {
		t.Fatalf("recipe = %+v, version %d", info, version())
	}
	if f := get("on-create.sh&revision=2"); f.Text != "a\n" || f.Revision != 2 {
		t.Fatalf("at r2 = %+v", f)
	}

	call(http.MethodPost, "/restore", map[string]any{"revision": 1}, http.StatusOK, &info)
	if info.Revision != 4 || !slices.Equal(info.Files, []string{"on-create.sh"}) || get("on-create.sh").Text != "a\n" {
		t.Fatalf("restored = %+v", info)
	}
	call(http.MethodPost, "/restore", map[string]any{"revision": 9}, http.StatusNotFound, nil)
	call(http.MethodPost, "/restore", map[string]any{}, http.StatusBadRequest, nil)
	var revisions []recipeRevision
	call(http.MethodGet, "/revisions", nil, http.StatusOK, &revisions)
	var notes []string
	for _, r := range revisions {
		notes = append(notes, r.Note)
	}
	if want := []string{"Restored r1", "Deleted on-create.sh", "Edited conf/nginx.conf", "Edited on-create.sh"}; !slices.Equal(notes, want) || revisions[0].Revision != 4 {
		t.Fatalf("revisions = %+v", revisions)
	}
}

func TestRecipeImport(t *testing.T) {
	v := newRepoVM(t)
	e := v.environment("sand", nil)
	run := func(body map[string]any, want int) (out recipeImportHTTPResponse) {
		t.Helper()
		raw := wantStatus(t, doHTTPJSON(t, http.MethodPost, v.url+"/v1/environments/sand/recipe/import", v.token, body), want, fmt.Sprint("import ", body))
		_ = json.Unmarshal(raw, &out)
		return out
	}
	contents := func(files map[string]string) map[string][]byte {
		out := map[string][]byte{}
		for name, text := range files {
			out[name] = []byte(text)
		}
		return out
	}
	statuses := func(r recipeImportHTTPResponse) string {
		var out []string
		for _, f := range r.Files {
			out = append(out, f.Path+" "+f.Status)
		}
		return strings.Join(out, ", ")
	}
	run(map[string]any{"contents": contents(map[string]string{"Dockerfile": "FROM a\n", "logo.png": "\xff\xfe", "verify.sh": "true\n"})}, http.StatusOK)
	second := map[string]any{"contents": contents(map[string]string{"Dockerfile": "FROM b\n", "on-create.sh": "b\n", "verify.sh": "true\n"}), "preview": true}
	if got := run(second, http.StatusOK); statuses(got) != "Dockerfile changed, on-create.sh new, verify.sh same" || got.Revision != 1 {
		t.Fatalf("preview = %+v", got)
	}
	// Only what was picked is replaced, and nothing is merged or removed.
	second["preview"], second["paths"] = false, []string{"on-create.sh"}
	if got := run(second, http.StatusOK); got.Revision != 2 {
		t.Fatalf("import = %+v", got)
	}
	r, err := v.s.store.recipe(e.ID, 0)
	if err != nil || string(r.files["Dockerfile"]) != "FROM a\n" || string(r.files["on-create.sh"]) != "b\n" || string(r.files["logo.png"]) != "\xff\xfe" {
		t.Fatalf("recipe = %q, %v", r.files, err)
	}
	if f, err := v.s.recipeFile(e.ID, "logo.png", 0); err != nil || !f.Binary || f.Text != "" || f.SHA == "" {
		t.Fatalf("a binary file = %+v, %v", f, err)
	}
	second["paths"] = []string{"nope"}
	run(second, http.StatusNotFound)
	run(map[string]any{}, http.StatusBadRequest)
	run(map[string]any{"template_box": true, "repo": "github.com/a/b"}, http.StatusBadRequest)
	run(map[string]any{"contents": contents(map[string]string{"../x": "x"})}, http.StatusBadRequest)
	run(map[string]any{"contents": contents(nil)}, http.StatusNotFound)

	// The template box has the recipe, which an agent changes there.
	run(map[string]any{"template_box": true}, http.StatusNotFound)
	v.call(http.MethodPost, "/v1/environments/sand/template-box", map[string]any{}, http.StatusOK)
	dir := v.recipeDir("sand-template")
	if got := readFile(t, filepath.Join(dir, "Dockerfile")); got != "FROM a\n" {
		t.Fatalf("Dockerfile in the box = %q", got)
	}
	if err := errors.Join(os.WriteFile(filepath.Join(dir, "verify.sh"), []byte("make\n"), 0o644), os.MkdirAll(filepath.Join(dir, "conf"), 0o755), os.WriteFile(filepath.Join(dir, "conf/x"), []byte("x"), 0o644)); err != nil {
		t.Fatal(err)
	}
	if got := run(map[string]any{"template_box": true, "preview": true}, http.StatusOK); statuses(got) != "Dockerfile same, conf/x new, logo.png same, on-create.sh same, verify.sh changed" {
		t.Fatalf("from the box = %s", statuses(got))
	}
	if got := run(map[string]any{"template_box": true}, http.StatusOK); got.Revision != 3 {
		t.Fatalf("saved from the box = %+v", got)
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

// An environment's template work and its output outlive a restart, sealed, the
// newest of them; other operations are kept for a day.
func TestEnvironmentHistory(t *testing.T) {
	v := newRepoVM(t)
	e := v.environment("sand", nil)
	s := v.s
	run := func(kind, box, text string) string {
		t.Helper()
		op, err := s.startOp(kind, box, func(_ context.Context, out *rpc.Out) (any, error) {
			_ = out.Stdout([]byte("\n==> " + text + "\n"))
			return nil, out.Stderr([]byte("warned\n"))
		})
		if err != nil {
			t.Fatal(err)
		}
		waitState(t, op, api.OperationDone)
		return op.info.ID
	}
	list := func(query string) (ids []string) {
		t.Helper()
		var ops []api.Operation
		if err := json.Unmarshal(v.call(http.MethodGet, "/v1/operations?"+query, nil, http.StatusOK), &ops); err != nil {
			t.Fatal(err)
		}
		for _, o := range ops {
			ids = append(ids, o.ID)
		}
		return ids
	}
	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "new", "mode": "template_box"}, http.StatusCreated)
	if got := list("environment=new&all=1"); len(got) != 1 {
		t.Fatalf("setting up an environment isn't in its history: %v", got)
	}
	move := run(api.OpMove, "other", "move")
	var builds []string
	for range opKeepEnvironment + 2 {
		builds = append(builds, run(api.OpTemplateBuild, "sand-template", "secret-in-a-log"))
	}
	newest := builds[len(builds)-1]
	s.ops.mu.Lock()
	clear(s.ops.ops) // as a restart does
	s.ops.mu.Unlock()
	kept, err := s.store.ops(true, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range kept {
		if _, err := s.store.writeDB.Exec(`UPDATE operations SET started = ?, ended = ? WHERE id = ?`, o.Started.AddDate(0, 0, -3), o.Ended.AddDate(0, 0, -3), o.ID); err != nil {
			t.Fatal(err)
		}
	}

	got := list("environment=sand&all=1")
	if len(got) != opKeepEnvironment || slices.Contains(got, builds[0]) || !slices.Contains(got, newest) || slices.Contains(list("all=1"), move) {
		t.Fatalf("history = %d %v", len(got), got)
	}
	events := sseEvents(t, v.url+"/v1/operations/"+newest, v.token)
	if len(events) != 4 || events[1]["text"] != "\n==> secret-in-a-log\n" || events[1]["at"] == nil || events[2]["stream"] != "stderr" || events[3]["type"] != "done" {
		t.Fatalf("events = %v", events)
	}
	var stored []byte
	if err := s.store.readDB.QueryRow(`SELECT output FROM operations WHERE id = ?`, newest).Scan(&stored); err != nil || len(stored) == 0 || bytes.Contains(stored, []byte("secret-in-a-log")) {
		t.Fatalf("stored = %q, %v", stored, err)
	}
	if err := s.store.inTx(func(tx *sql.Tx) error { return deleteEnvironmentIn(tx, e.ID) }); err != nil {
		t.Fatal(err)
	}
	if left := list("all=1"); slices.Contains(left, newest) {
		t.Fatalf("left after the environment went: %v", left)
	}
}
