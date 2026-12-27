package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// addSecondVersion adds v2 to setupStaleTemplate's environment, which puts it in use.
func addSecondVersion(t *testing.T, s *Server) {
	t.Helper()
	params, err := s.store.templateParams(refreshEnvironment, 1)
	if err != nil {
		t.Fatal(err)
	}
	agents, err := s.agentSetKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		s.store.putBox(api.Box{ID: "app-v2", Worker: "w1", State: api.BoxAsleep, VCPUs: 1, MemMiB: 1024, Created: time.Now()}),
		s.store.putMeta("app-v2", boxMeta{environment: refreshEnvironment, kind: api.BoxVersion, commits: map[string]string{api.RootPath: "c2"}}),
		s.store.addTemplate(api.Template{Environment: refreshEnvironment, Version: 2, Commits: map[string]string{api.RootPath: "c2"}, Box: "app-v2", VCPUs: 1, MemMiB: 1024, Created: time.Now(), Agents: agents}),
		s.store.addTemplateBuild(refreshEnvironment, 2, "c1", "app-v2"),
		s.store.setTemplateParams(refreshEnvironment, 2, params),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func use(t *testing.T, s *Server, version int) {
	t.Helper()
	if _, err := s.useTemplateVersion(api.TemplateUseParams{Environment: refreshEnvironment, Version: version}); err != nil {
		t.Fatal(err)
	}
}

func wantInUse(t *testing.T, st *store, environment string, version, newest int) {
	t.Helper()
	vs, err := st.templates(environment)
	if err != nil || len(vs) == 0 || versionInUse(vs).Version != version || vs[0].Version != newest {
		t.Fatalf("want v%d in use and v%d newest: %+v, %v", version, newest, vs, err)
	}
}

func TestNewBoxFromOlderVersionHasCurrentSecrets(t *testing.T) {
	s := newTestServer(t)
	rw := serveRefreshWorker(t, s, 64<<10, nil)
	rw.current = true
	setupStaleTemplate(t, s)
	addSecondVersion(t, s)
	raw, _ := json.Marshal(api.Secrets{Environment: refreshEnvironment, Files: []guestproto.File{{Path: ".env", Mode: 0o600, Data: []byte("NOW=1")}}})
	if _, err := s.secretsPut(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	use(t, s, 1)
	if err := forkStale(t.Context(), s, "work1"); err != nil {
		t.Fatal(err)
	}
	m, err := s.store.meta("work1")
	if err != nil || m.version != 1 || m.commits[api.RootPath] != "c1" {
		t.Fatalf("work1 = %+v, %v", m, err)
	}
	rw.mu.Lock()
	defer rw.mu.Unlock()
	// The environment's secrets are the files written in the checkout.
	if !slices.ContainsFunc(rw.files, func(f api.FilesParams) bool {
		return f.ID == "work1" && f.Files.Root == workspace && string(f.Files.Files[0].Data) == "NOW=1"
	}) {
		t.Fatalf("secrets sent = %+v", rw.files)
	}
}

func TestPublishTakesOverFromOlderVersion(t *testing.T) {
	d, _, e := newPublishing(t, "app-template")
	d.must(d.s.store.addTemplate(api.Template{Environment: e.ID, Version: 2, Box: "app-v2", Created: time.Now()}))
	_, err := d.s.useTemplateVersion(api.TemplateUseParams{Environment: e.ID, Version: 1})
	d.must(err)
	w, err := d.s.worker("w1")
	d.must(err)
	_, err = d.s.publishVersion(t.Context(), w, e, "app-template", api.TemplateParams{QuietTimeout: time.Second}, publishing{}, 0, io.Discard)
	d.must(err)
	wantInUse(t, d.s.store, e.ID, 3, 3)
}

// Boxes made from a version say its number, so no later version has it.
func TestRemovedVersionsNumberIsNotUsedAgain(t *testing.T) {
	d, _, e := newPublishing(t, "")
	add := func(n int) {
		t.Helper()
		d.must(d.s.store.addTemplate(api.Template{Environment: e.ID, Version: n, Box: fmt.Sprintf("app-v%d", n), VCPUs: 1, MemMiB: 1024, Created: time.Now()}))
	}
	add(2)
	_, err := d.s.useTemplateVersion(api.TemplateUseParams{Environment: e.ID, Version: 1})
	d.must(err)
	_, err = d.s.removeTemplateVersion(t.Context(), api.TemplateRmParams{Environment: e.ID, Version: 2})
	d.must(err)
	d.must(d.operation(api.OpTemplatePublish, d.s.templatePublish))
	wantInUse(t, d.s.store, e.ID, 3, 3)
}

func TestVersionInUseIsKeptAndNotRemoved(t *testing.T) {
	s, _ := newTemplateRmFixture(t, nil)
	if _, err := s.useTemplateVersion(api.TemplateUseParams{Environment: templateRmEnvironment, Version: 1}); err != nil {
		t.Fatal(err)
	}
	// Older than the three kept, and no box was forked from it.
	s.pruneVersions(t.Context(), templateRmEnvironment)
	wantInUse(t, s.store, templateRmEnvironment, 1, 4)
	rm := func(v int) error {
		_, err := s.removeTemplateVersion(t.Context(), api.TemplateRmParams{Environment: templateRmEnvironment, Version: v, Force: true})
		return err
	}
	if err := rm(1); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("rm the version in use = %v", err)
	}
	if err := rm(4); err != nil {
		t.Fatalf("rm the newest, which isn't in use: %v", err)
	}
	// The database file is what a restart, a handover and a backup carry.
	path := filepath.Join(t.TempDir(), "copy.db")
	if err := s.store.copyTo(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	st, err := openStore(path, s.store.userKey)
	if err != nil {
		t.Fatal(err)
	}
	defer st.writeDB.Close()
	wantInUse(t, st, templateRmEnvironment, 1, 3)
}

func TestRefreshOfOlderVersionInUseTakesItsPlace(t *testing.T) {
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	serveRefreshWorker(t, s, 64<<10, nil)
	setupStaleTemplate(t, s)
	addSecondVersion(t, s)
	use(t, s, 1)
	if err := forkStale(ctx, s, "work1"); err != nil {
		t.Fatal(err)
	}
	waitRefreshed(t, s)
	wantInUse(t, s.store, refreshEnvironment, 3, 3)
	if vs, _ := s.store.templates(refreshEnvironment); vs[0].RootCommit() != "c1" {
		t.Fatalf("v3 = %+v", vs[0])
	}
}

// Held in its fork, the refresh hasn't begun to publish; held in its rename, only
// the transaction that records it can still refuse it.
func TestRunningRefreshDoesNotUndoAChoice(t *testing.T) {
	for _, held := range []string{api.BoxFork, api.BoxRename} {
		t.Run(held, func(t *testing.T) {
			s := newTestServer(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			reached, release := make(chan struct{}), make(chan struct{})
			serveRefreshWorker(t, s, 64<<10, func(method, box string) {
				if method == held && box == "app-v1-refresh" {
					close(reached)
					<-release
				}
			})
			setupStaleTemplate(t, s)
			addSecondVersion(t, s)
			use(t, s, 1)
			if err := forkStale(ctx, s, "work1"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-reached:
			case <-ctx.Done():
				t.Fatal("no refresh was held")
			}
			use(t, s, 2)
			close(release)
			waitRefreshed(t, s)
			wantInUse(t, s.store, refreshEnvironment, 2, 2)
		})
	}
}

// A refresh cut off between its rename and its record, as by hutchd stopping, is
// finished when its machine is back, after someone chose another version. It's
// published here without the refresh around it, whose cleanup gives it up.
func TestRefreshFinishedLaterDoesNotUndoAChoice(t *testing.T) {
	d, m, e := newPublishing(t, "app-template")
	d.must(d.s.store.addTemplate(api.Template{Environment: e.ID, Version: 2, Box: "app-v2", Created: time.Now()}))
	useVersion := func(v int) {
		_, err := d.s.useTemplateVersion(api.TemplateUseParams{Environment: e.ID, Version: v})
		d.must(err)
	}
	useVersion(1)
	m.at = func(call, _, when string) {
		if call == "rename" && when == "after" {
			m.close()
		}
	}
	w, err := d.s.worker("w1")
	d.must(err)
	if _, err := d.s.publishVersion(t.Context(), w, e, "app-template", api.TemplateParams{QuietTimeout: time.Second}, publishing{}, 1, io.Discard); err == nil {
		t.Fatal("published")
	}
	if left := intentsLeft(t, d.s); len(left) != 1 || left[0].kind != intentPublish {
		t.Fatalf("no publish is left to finish: %+v", left)
	}
	useVersion(2)
	m.at = func(string, string, string) {}
	m.join(t, d.s)
	eventually(t, "it wasn't settled", func() bool { return len(intentsLeft(t, d.s)) == 0 })
	wantInUse(t, d.s.store, e.ID, 2, 2)
}

func TestUseTemplateVersionOverHTTP(t *testing.T) {
	s, _ := newTemplateRmFixture(t, nil)
	env := templateRmEnvironment
	edit := func(text string) {
		t.Helper()
		if _, err := s.store.editRecipe(env, "edit", func(f map[string][]byte) error { f["setup.sh"] = []byte(text); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	edit("one")
	if _, err := s.store.writeDB.Exec(`UPDATE templates SET recipe_digest = ?, config_version = (SELECT config_version FROM environments) WHERE version = 1`,
		recipeDigest(map[string][]byte{"setup.sh": []byte("one")})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.writeDB.Exec(`UPDATE templates SET recipe_digest = 'gone' WHERE version = 2`); err != nil {
		t.Fatal(err)
	}
	// A version names the revision it was built from, which came before it.
	if _, err := s.store.writeDB.Exec(`UPDATE templates SET created = ?`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	edit("two")
	if _, err := s.store.addTestEnvironment("github.com/acme/other", "other"); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	token := func(p api.TokenCreateParams) string {
		t.Helper()
		result, err := s.createToken(p)
		if err != nil {
			t.Fatal(err)
		}
		return result.Secret
	}
	admin := token(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	reader := token(api.TokenCreateParams{Name: "reader", Scopes: []string{"boxes:read"}})
	boxed := token(api.TokenCreateParams{Name: "boxed", Scopes: []string{"boxes:write"}, Boxes: []string{"demo-v1"}})
	mine := token(api.TokenCreateParams{Name: "mine", Scopes: []string{"boxes:write"}, Environment: "demo"})
	theirs := token(api.TokenCreateParams{Name: "theirs", Scopes: []string{"boxes:write"}, Environment: "other"})
	post := func(token, version string, restore bool, status int) api.TemplateUseResult {
		t.Helper()
		target := ts.URL + "/v1/environments/" + url.PathEscape(env) + "/templates/" + version + "/use"
		body := wantStatus(t, doHTTPJSON(t, http.MethodPost, target, token, useTemplateHTTPRequest{RestoreRecipe: restore}), status, target)
		var out api.TemplateUseResult
		if status == http.StatusOK {
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	post(reader, "1", false, http.StatusForbidden)
	post(boxed, "1", false, http.StatusForbidden)
	post(theirs, "1", false, http.StatusForbidden)
	post(mine, "1", true, http.StatusForbidden) // the recipe is an admin's
	post(mine, "9", false, http.StatusNotFound)
	wantInUse(t, s.store, env, 4, 4)

	if out := post(mine, "v2", false, http.StatusOK); out != (api.TemplateUseResult{Version: 2, RecipeDiffers: true}) {
		t.Fatalf("no revision kept: %+v", out)
	}
	if out := post(mine, "1", false, http.StatusOK); out != (api.TemplateUseResult{Version: 1, RecipeDiffers: true, RecipeRevision: 1}) {
		t.Fatalf("left as it is: %+v", out)
	}
	if r, err := s.store.recipe(env, 0); err != nil || r.revision != 2 {
		t.Fatalf("the recipe changed unasked: r%d, %v", r.revision, err)
	}
	if out := post(admin, "1", true, http.StatusOK); !out.RecipeRestored {
		t.Fatalf("restore: %+v", out)
	}
	if r, err := s.store.recipe(env, 0); err != nil || string(r.files["setup.sh"]) != "one" {
		t.Fatalf("recipe = %q, %v", r.files["setup.sh"], err)
	}
	wantInUse(t, s.store, env, 1, 4)
	detail := wantStatus(t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/environments/"+url.PathEscape(env), admin, nil), http.StatusOK, "detail")
	var d httpEnvironmentDetailResp
	if err := json.Unmarshal(detail, &d); err != nil || d.VersionInUse != 1 || d.TemplateStale {
		t.Fatalf("detail = %+v, %v", d, err)
	}
}
