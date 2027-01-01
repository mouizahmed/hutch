package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
)

func (v *repoVM) addRepo(box string, body map[string]any, want int) string {
	v.t.Helper()
	return string(v.call(http.MethodPost, "/v1/boxes/"+box+"/repos", body, want))
}

// tree is every path in box's /workspace but those inside a .git, with the
// root repository's excludes: what a failed add must not change.
func (v *repoVM) tree(box string) string {
	v.t.Helper()
	var out []string
	if err := filepath.WalkDir(v.ws(box), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		out = append(out, strings.TrimPrefix(p, v.ws(box)))
		if d.Name() == ".git" && d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return strings.Join(out, "\n") + v.excludes(v.ws(box))
}

// repoBox is box "work" of an environment with app at /workspace, whose
// hutch.toml is toml.
func (v *repoVM) repoBox(toml string) {
	v.t.Helper()
	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "e",
		"repos": []map[string]any{{"repo": "github.com/acme/app", "path": "."}}, "recipe": map[string]string{"hutch.toml": toml}}, http.StatusCreated)
	v.template("e", map[string]any{})
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "work", "environment": "e", "credentials": []string{"*"}}, http.StatusCreated)
}

// A repository added to a box is one of its checkouts: listed, committed in and
// pushed, and the box's other repository doesn't see it.
func TestAddRepoToABox(t *testing.T) {
	v := newRepoVM(t, "app", "lib", "deep")
	gitIn(t, v.origin("lib"), "branch", "dev", "main")
	v.repoBox("")
	var done opDoneHTTPResponse
	if err := json.Unmarshal([]byte(v.addRepo("work", map[string]any{"repo": "https://github.com/acme/lib.git", "ref": "dev"}, http.StatusOK)), &done); err != nil {
		t.Fatal(err)
	}
	if done.Repo == nil || *done.Repo != (api.EnvironmentRepo{Repo: "github.com/acme/lib", Path: "lib", Ref: "dev"}) {
		t.Fatalf("answer = %+v", done)
	}
	if st := v.status("work", ""); len(st.Files) != 0 || !slices.Equal(st.Repos, []string{".", "lib"}) {
		t.Fatalf("root status = %+v", st)
	}
	write(t, v.ws("work"), "lib/new", "x\n")
	const at = "?repo=lib"
	if st := v.status("work", at); st.Branch != "hutch/work" || len(st.Files) != 1 {
		t.Fatalf("lib status = %+v", st)
	}
	git := "/v1/boxes/work/git/"
	v.call(http.MethodPost, git+"stage"+at, map[string]any{"all": true}, http.StatusOK)
	v.call(http.MethodPost, git+"commit"+at, map[string]any{"message": "new"}, http.StatusOK)
	v.call(http.MethodPost, git+"push"+at, nil, http.StatusOK)
	if got := gitIn(t, v.origin("lib"), "log", "-1", "--format=%s", "hutch/work"); got != "new" {
		t.Errorf("pushed %q", got)
	}

	// Its environment is changed only when asked to, and may then have it deeper.
	if e := v.detail("e"); len(e.Environment.Repos) != 1 {
		t.Errorf("environment = %+v", e.Environment.Repos)
	}
	deep := map[string]any{"repo": "github.com/acme/deep", "path": "vendor/deep"}
	if body := v.addRepo("work", deep, http.StatusBadRequest); !strings.Contains(body, "one directory below") {
		t.Errorf("deep: %s", body)
	}
	deep["add_to_environment"] = true
	v.addRepo("work", deep, http.StatusOK)
	if e := v.detail("e"); len(e.Environment.Repos) != 2 || e.Environment.Repos[1].Path != "vendor/deep" {
		t.Errorf("environment = %+v", e.Environment.Repos)
	}
	if st := v.status("work", ""); len(st.Files) != 0 || !slices.Equal(st.Repos, []string{".", "vendor/deep", "lib"}) {
		t.Errorf("status = %+v", st)
	}

	// A copy has them all, on its own branch.
	v.call(http.MethodPost, "/v1/boxes/work/fork", map[string]any{"name": "copy"}, http.StatusCreated)
	for _, p := range []string{".", "vendor/deep", "lib"} {
		if st := v.status("copy", "?repo="+p); st.Branch != "hutch/copy" {
			t.Errorf("copy: %s is on %q", p, st.Branch)
		}
	}
}

// A box in no environment takes its first repository at /workspace when that's
// empty, else in a directory, and its Git routes work in it unasked.
func TestAddRepoToABoxWithoutAnEnvironment(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	for _, id := range []string{"empty", "used"} {
		v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": id, "image": "alpine"}, http.StatusCreated)
	}
	v.addRepo("empty", map[string]any{"repo": "github.com/acme/app"}, http.StatusOK)
	v.addRepo("empty", map[string]any{"repo": "github.com/acme/lib"}, http.StatusOK)
	if st := v.status("empty", ""); st.Branch != "hutch/empty" || st.Base != "main" || len(st.Files) != 0 || !slices.Equal(st.Repos, []string{".", "lib"}) {
		t.Errorf("empty = %+v", st)
	}
	if b, err := v.s.store.box("empty"); err != nil || b.Branch != "hutch/empty" || b.Base != "main" {
		t.Errorf("box = %+v, %v", b, err)
	}
	if got := contents(v.ws("empty") + "/README"); got != "app\n" {
		t.Errorf("README = %q", got)
	}

	write(t, v.ws("used"), "notes", "mine\n")
	v.addRepo("used", map[string]any{"repo": "github.com/acme/app"}, http.StatusOK)
	if st := v.status("used", ""); st.Branch != "hutch/used" || st.Base != "main" || !slices.Equal(st.Repos, []string{"app"}) {
		t.Errorf("used = %+v", st)
	}
	if got := contents(v.ws("used") + "/notes"); got != "mine\n" {
		t.Errorf("notes = %q", got)
	}
	if body := v.addRepo("used", map[string]any{"repo": "github.com/acme/lib", "add_to_environment": true}, http.StatusBadRequest); !strings.Contains(body, "in no environment") {
		t.Errorf("no environment: %s", body)
	}

	v.call(http.MethodPost, "/v1/boxes/empty/fork", map[string]any{"name": "copy"}, http.StatusCreated)
	for _, p := range []string{".", "lib"} {
		if st := v.status("copy", "?repo="+p); st.Branch != "hutch/copy" {
			t.Errorf("copy: %s is on %q", p, st.Branch)
		}
	}
}

// Only real clones are listed: what a box says is checked as an environment's
// path is, and is capped.
func TestCheckoutsFoundInABox(t *testing.T) {
	v := newRepoVM(t, "app")
	v.repoBox("")
	ws := v.ws("work")
	outside := t.TempDir()
	gitIn(t, outside, "init", "-q")
	for _, dir := range []string{"by-hand", "a b", "-flag", "st*r", "new\nline", ".hidden"} {
		gitIn(t, ws, "init", "-q", "./"+dir)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "link")); err != nil {
		t.Fatal(err)
	}
	gitIn(t, ws, "worktree", "add", "-q", "-b", "side", filepath.Join(ws, "tree"))
	v.call(http.MethodPost, "/v1/boxes/work/git/worktrees", map[string]any{"branch": "other", "create": true}, http.StatusOK)
	if st := v.status("work", ""); !slices.Equal(st.Repos, []string{".", "a b", "by-hand"}) {
		t.Errorf("repos = %q", st.Repos)
	}
	var many strings.Builder
	for i := range 3 * maxCheckouts {
		fmt.Fprintf(&many, "r%d\x00../r%d\x00", i, i)
	}
	if got := parseCheckouts(many.String()); len(got) != maxCheckouts || strings.Contains(strings.Join(got, " "), "..") {
		t.Errorf("parsed %q", got)
	}
}

// What can't be added is refused before anything is cloned, and changes nothing.
func TestAddRepoRefusals(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	v.push("app", "tracked/file", "root's\n")
	v.repoBox("")
	ws := v.ws("work")
	write(t, ws, "full/file", "mine\n")
	write(t, ws, "plain", "mine\n")
	gitIn(t, ws, "init", "-q", "other")
	if err := os.RemoveAll(filepath.Join(ws, "tracked")); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{"out": t.TempDir(), "in": filepath.Join(ws, "other")} {
		if err := os.Symlink(to, filepath.Join(ws, name)); err != nil {
			t.Fatal(err)
		}
	}
	before := v.tree("work")
	v.cloned()
	for p, why := range map[string]string{
		".": "not empty", "full": "not empty", "plain": "not empty", "other": "not empty", "out": "not empty", "tracked": "tracks tracked",
		"other/x": "inside the repository at other", "out/x": "is a link", "in/x": "is a link",
		"../x": "invalid path", "/etc": "invalid path", ".git": "invalid path", "a/../..": "invalid path", "-x": "invalid path",
	} {
		// Deep ones are for an environment to have, so its rules come first there.
		body := v.addRepo("work", map[string]any{"repo": "github.com/acme/lib", "path": p, "add_to_environment": strings.Contains(p, "/x")}, http.StatusBadRequest)
		if !strings.Contains(body, why) {
			t.Errorf("%s: %s, want %q", p, body, why)
		}
	}
	if boxes := v.cloned(); len(boxes) != 0 {
		t.Errorf("cloned in %v", boxes)
	}
	if after := v.tree("work"); after != before {
		t.Errorf("the box changed from\n%s\nto\n%s", before, after)
	}
	v.call(http.MethodPost, "/v1/environments/e/template-box", map[string]any{}, http.StatusOK)
	if body := v.addRepo("e-template", map[string]any{"repo": "github.com/acme/lib"}, http.StatusBadRequest); !strings.Contains(body, "template box") {
		t.Errorf("template box: %s", body)
	}
}

// One that can't be cloned, or is canceled partway, says why and leaves nothing.
func TestAddRepoLeavesNothingBehind(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	v.repoBox("")
	before := v.tree("work")
	for _, body := range []map[string]any{{"repo": "github.com/acme/none"}, {"repo": "github.com/acme/lib", "ref": "no-such"}} {
		answer := readBody[map[string]any](t, doHTTPJSON(t, http.MethodPost, v.url+"/v1/boxes/work/repos", v.token, body))
		if why := fmt.Sprint(answer["error"]); !strings.Contains(why, "clone: ") && !strings.Contains(why, "no-such isn't on origin") {
			t.Errorf("%v: %v", body, answer)
		}
		if after := v.tree("work"); after != before {
			t.Errorf("%v left\n%s", body, after)
		}
	}

	for what, stop := range map[string]func(op string){
		"cancel": func(op string) { v.call(http.MethodPost, "/v1/operations/"+op+"/cancel", nil, http.StatusOK) },
		"sleep":  func(string) { v.call(http.MethodPost, "/v1/boxes/work/sleep", nil, http.StatusOK) },
	} {
		cloned := make(chan struct{})
		v.mu.Lock()
		// As cut off once the files are there.
		v.hold = func(ctx context.Context, p api.ExecParams) {
			if strings.Contains(strings.Join(p.Argv, " "), "not_branch()") {
				close(cloned)
				<-ctx.Done()
			}
		}
		v.mu.Unlock()
		req, err := http.NewRequest(http.MethodPost, v.url+"/v1/boxes/work/repos", strings.NewReader(`{"repo":"github.com/acme/lib"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+v.token)
		req.Header.Set("Prefer", "respond-async")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var started opDoneHTTPResponse
		if err := json.Unmarshal(wantStatus(t, resp, http.StatusAccepted, what), &started); err != nil {
			t.Fatal(err)
		}
		select {
		case <-cloned:
		case <-time.After(20 * time.Second):
			t.Fatal(what + ": never cloned")
		}
		if contents(v.ws("work")+"/"+stagedRepo+"/README") != "lib\n" {
			t.Fatal(what + ": nothing was cloned yet")
		}
		stop(started.Operation)
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			op := readBody[api.Operation](t, doHTTPJSON(t, http.MethodGet, v.url+"/v1/operations/"+started.Operation, v.token, nil))
			if op.State == api.OperationCanceled || op.State == api.OperationFailed {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: operation is %+v", what, op)
			}
		}
		v.mu.Lock()
		v.hold = nil
		v.mu.Unlock()
		if after := v.tree("work"); after != before {
			t.Errorf("%s left\n%s", what, after)
		}
	}

	// As hutchd finds it once it was killed during one.
	write(t, v.ws("work"), stagedRepo+"/README", "lib\n")
	now := time.Now()
	if err := v.s.store.putOp(api.Operation{ID: "op-cut", Kind: api.OpAddRepo, Box: "work", State: api.OperationInterrupted, Started: now, Ended: &now}); err != nil {
		t.Fatal(err)
	}
	w, err := v.s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	v.call(http.MethodPost, "/v1/boxes/work/wake", nil, http.StatusOK)
	v.s.settleLater(t.Context(), w)
	if after := v.tree("work"); after != before {
		t.Errorf("a kill left\n%s", after)
	}
	v.addRepo("work", map[string]any{"repo": "github.com/acme/lib"}, http.StatusOK)
}

// A box whose network doesn't reach the host is handed the repository by the
// lead, never opened, and told why when the lead can't read it either.
func TestAddRepoToALimitedBox(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	v.repoBox("network.egress = \"deny\"\n")
	v.cloned()
	v.addRepo("work", map[string]any{"repo": "github.com/acme/lib"}, http.StatusOK)
	if st := v.status("work", "?repo=lib"); st.Branch != "hutch/work" || st.Base != "main" || len(st.Files) != 0 {
		t.Errorf("status = %+v", st)
	}
	v.limited("work", keys.EgressDeny)
	for _, c := range v.ran {
		if c.box == "work" && (c.egress != keys.EgressDeny || strings.HasPrefix(c.argv, "git clone")) {
			t.Errorf("%.60q ran with egress %q", c.argv, c.egress)
		}
	}
	mirrors := func() int {
		found, _ := filepath.Glob(filepath.Join(v.s.mirrorRoot(), "*", "*"))
		return len(found)
	}
	if n := mirrors(); n != 1 { // the environment's own, of app
		t.Errorf("%d mirrors", n)
	}

	before := v.tree("work")
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="private"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer private.Close()
	remoteURL = func(string) string { return private.URL + "/acme/secret.git" }
	body := v.addRepo("work", map[string]any{"repo": "github.com/acme/secret"}, http.StatusConflict)
	if !strings.Contains(body, "blocks github.com") || !strings.Contains(body, "without a login") {
		t.Errorf("refused with %s", body)
	}
	if after := v.tree("work"); after != before || mirrors() != 1 {
		t.Errorf("left\n%s\nand %d mirrors", after, mirrors())
	}
}

// The box's GitHub account is asked first, and an isolated box, which has none,
// gets none.
func TestAddRepoUsesTheBoxsAccount(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	g := newFakeGitHub(t)
	g.allow("acme/app", aliceToken, "push")
	g.allow("acme/lib", aliceToken, "pull")
	g.allow("acme/hidden", bobToken, "push")
	signIn(t, v.s, aliceToken)
	signIn(t, v.s, bobToken)
	v.repoBox("")
	before := v.tree("work")
	v.cloned()
	if body := v.addRepo("work", map[string]any{"repo": "github.com/acme/hidden"}, http.StatusBadRequest); !strings.Contains(body, "alice can't see github.com/acme/hidden") {
		t.Errorf("hidden: %s", body)
	}
	if after := v.tree("work"); after != before || len(v.cloned()) != 0 {
		t.Errorf("hidden left\n%s", after)
	}
	if body := v.addRepo("work", map[string]any{"repo": "github.com/acme/lib"}, http.StatusOK); !strings.Contains(body, "alice can read github.com/acme/lib but not push") {
		t.Errorf("read only: %s", body)
	}

	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "sand", "isolated": true}, http.StatusCreated)
	v.template("sand", map[string]any{})
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "iso", "environment": "sand"}, http.StatusCreated)
	v.addRepo("iso", map[string]any{"repo": "github.com/acme/lib"}, http.StatusOK)
	v.clean("iso", keys.EgressDeny)
}

func TestAddRepoTokens(t *testing.T) {
	v := newRepoVM(t, "app", "lib", "more")
	v.repoBox("")
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "other", "image": "alpine"}, http.StatusCreated)
	for _, tc := range []struct {
		name   string
		params api.TokenCreateParams
		box    string
		env    bool
		want   int
	}{
		{"read only", api.TokenCreateParams{Scopes: []string{"boxes:read", "boxes:write"}}, "work", false, http.StatusForbidden},
		{"another box's", api.TokenCreateParams{Scopes: []string{"exec"}, Boxes: []string{"other"}}, "work", false, http.StatusForbidden},
		{"another environment's", api.TokenCreateParams{Scopes: []string{"exec"}, Environment: "e"}, "other", false, http.StatusForbidden},
		{"exec, for the environment", api.TokenCreateParams{Scopes: []string{"exec"}}, "work", true, http.StatusForbidden},
		{"admin of a box", api.TokenCreateParams{Scopes: []string{"admin"}, Boxes: []string{"work"}}, "work", true, http.StatusForbidden},
		{"admin of an environment", api.TokenCreateParams{Scopes: []string{"admin"}, Environment: "e"}, "work", true, http.StatusForbidden},
		{"exec", api.TokenCreateParams{Scopes: []string{"exec"}, Boxes: []string{"work"}}, "work", false, http.StatusOK},
	} {
		tc.params.Name = "t"
		tok, err := v.s.createToken(tc.params)
		if err != nil {
			t.Fatal(err)
		}
		wantStatus(t, doHTTPJSON(t, http.MethodPost, v.url+"/v1/boxes/"+tc.box+"/repos", tok.Secret,
			map[string]any{"repo": "github.com/acme/lib", "add_to_environment": tc.env}), tc.want, tc.name)
	}
	if e := v.detail("e"); len(e.Environment.Repos) != 1 {
		t.Errorf("environment = %+v", e.Environment.Repos)
	}
}

// A submodule's place is kept when its repository moves to its own.
func TestAddRepoWithASubmodule(t *testing.T) {
	old := submoduleProtocols
	submoduleProtocols = "https:file"
	t.Cleanup(func() { submoduleProtocols = old })
	v := newRepoVM(t, "app", "lib", "sub")
	lib := filepath.Join(v.tmp, "work", "lib")
	gitIn(t, lib, "-c", "protocol.file.allow=always", "submodule", "add", "-q", v.origin("sub"), "mod")
	gitIn(t, lib, "config", "-f", ".gitmodules", "submodule.mod.url", "https://github.com/acme/sub.git")
	v.push("lib", "NEW", "x\n")
	v.repoBox("")
	v.addRepo("work", map[string]any{"repo": "github.com/acme/lib"}, http.StatusOK)
	if got := contents(v.ws("work") + "/lib/mod/README"); got != "sub\n" {
		t.Errorf("submodule: %q", got)
	}
	if got := gitIn(t, v.ws("work")+"/lib/mod", "status", "--porcelain"); got != "" {
		t.Errorf("submodule status: %q", got)
	}
	if st := v.status("work", "?repo=lib"); len(st.Files) != 0 || !slices.Equal(st.Repos, []string{".", "lib"}) {
		t.Errorf("status = %+v", st)
	}
}
