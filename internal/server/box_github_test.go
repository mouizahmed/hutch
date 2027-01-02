package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// signedIn is the account box's gh and git were last given, "" for none.
func (v *repoVM) signedIn(box string) string {
	v.t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	login, written := "", false
	for _, c := range v.ran {
		if given, ok := strings.CutPrefix(c.argv, "sh -ec "+githubScript); ok && c.box == box {
			_, user, _ := strings.Cut(given, "user: ")
			login, _, _ = strings.Cut(user, "\n")
			written = true
		}
	}
	if !written {
		v.t.Errorf("%s was never set up for GitHub", box)
	}
	return login
}

// hasAccount checks what box reports, holds and may use through the keys proxy.
func (v *repoVM) hasAccount(box, want string) {
	v.t.Helper()
	var b api.Box
	if err := json.Unmarshal(v.call(http.MethodGet, "/v1/boxes/"+box, nil, http.StatusOK), &b); err != nil {
		v.t.Fatal(err)
	}
	if got := v.signedIn(box); b.GitHub != want || got != want {
		v.t.Errorf("%s reports %q and holds the login of %q, want %q", box, b.GitHub, got, want)
	}
	for _, login := range []string{"alice", "Bob-Work"} {
		ph := placeholderOf(v.t, v.s, login)
		if real := swapped(v.t, v.s, box, ph) != ph; real != (login == want) {
			v.t.Errorf("%s: the proxy accepts %s's placeholder: %v", box, login, real)
		}
	}
}

func accountVM(t *testing.T, repos ...string) (*repoVM, *fakeGitHub) {
	t.Helper()
	v, g := newRepoVM(t, repos...), newFakeGitHub(t)
	for _, r := range repos {
		g.allow("acme/"+r, aliceToken, "push")
		g.allow("acme/"+r, bobToken, "push")
	}
	signIn(t, v.s, aliceToken)
	signIn(t, v.s, bobToken)
	t.Cleanup(v.s.ops.running.Wait)
	return v, g
}

// Every way of making a box without an environment gives it the account asked for,
// none, or unasked the main one, which it follows. A copy has its source's choice.
func TestAccountOfABoxWithoutAnEnvironment(t *testing.T) {
	v, _ := accountVM(t, "app")
	if _, _, err := v.s.store.putConfig("user", 0, "[limits]\nawake_boxes = 100\n"); err != nil {
		t.Fatal(err)
	}
	all := map[string][]string{}
	for name, c := range map[string]struct{ github, want string }{"main": {"", "alice"}, "none": {"None", ""}, "own": {"BOB-work", "Bob-Work"}} {
		github, want := c.github, c.want
		made := func(path string, body map[string]any, boxes ...string) {
			t.Helper()
			if github != "" {
				body["github"] = github
			}
			v.call(http.MethodPost, path, body, map[bool]int{true: http.StatusCreated, false: http.StatusOK}[path == "/v1/boxes"])
			for _, id := range boxes {
				v.hasAccount(id, want)
			}
			all[name] = append(all[name], boxes...)
		}
		made("/v1/boxes", map[string]any{"id": name, "image": "alpine", "mem_mib": 1024}, name)
		made("/v1/boxes", map[string]any{"id": name + "-default"}, name+"-default")
		made("/v1/boxes/batch", map[string]any{"id": name + "-many", "image": "alpine", "mem_mib": 1024, "count": 2}, name+"-many-1", name+"-many-2")
		var ran runOnceHTTPResponse
		body := map[string]any{"argv": []string{"true"}, "image": "alpine", "mem_mib": 1024, "keep": true, "github": github}
		if err := json.Unmarshal(v.call(http.MethodPost, "/v1/run", body, http.StatusOK), &ran); err != nil {
			t.Fatal(err)
		}
		v.hasAccount(ran.Box, want)
		all[name] = append(all[name], ran.Box, name+"-fork", name+"-from", name+"-old")

		v.call(http.MethodPost, "/v1/boxes/"+name+"/fork", map[string]any{"name": name + "-fork"}, http.StatusCreated)
		v.hasAccount(name+"-fork", want)
		v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": name + "-from", "from": name}, http.StatusCreated)
		v.hasAccount(name+"-from", want)
		v.call(http.MethodPost, "/v1/snapshots", map[string]any{"box": name, "name": name + "-snap"}, http.StatusCreated)
		// The snapshot has what its box had then.
		v.call(http.MethodPatch, "/v1/boxes/"+name, map[string]any{"github": map[string]string{"main": "none"}[name]}, http.StatusOK)
		v.hasAccount(name, map[string]string{"none": "alice", "own": "alice"}[name])
		v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": name + "-old", "from": name + "-snap"}, http.StatusCreated)
		v.hasAccount(name+"-old", want)
		v.call(http.MethodPatch, "/v1/boxes/"+name, map[string]any{"github": github}, http.StatusOK)
	}
	if _, err := v.s.githubMain(t.Context(), "Bob-Work"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"main": "Bob-Work", "none": "", "own": "Bob-Work"} {
		for _, id := range all[name] {
			v.hasAccount(id, want)
		}
	}

	raw, _ := json.Marshal(api.BootParams{ID: "cli", Image: "alpine", MemMiB: 1024, Agents: true, GitHub: "alice"})
	if _, err := v.s.boxBoot(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	v.hasAccount("cli", "alice")
}

// A box that can't have the account asked for isn't made, and is told where to go.
func TestAccountRefusedForANewBox(t *testing.T) {
	v, _ := accountVM(t, "app")
	v.repoBox("")
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "bare", "image": "alpine"}, http.StatusCreated)
	refused := func(body map[string]any, want int, why string) {
		t.Helper()
		body["id"] = "new"
		for _, path := range []string{"/v1/boxes", "/v1/boxes/batch"} {
			if path == "/v1/boxes/batch" {
				if want != http.StatusBadRequest || body["credentials"] != nil {
					continue // refused box by box
				}
				body["count"] = 1
			}
			if got := string(v.call(http.MethodPost, path, body, want)); !strings.Contains(got, why) {
				t.Errorf("%s %v: %s, want %q", path, body, got, why)
			}
		}
		if _, err := v.s.store.box("new"); rpc.KindOf(err) != rpc.NotFound {
			t.Errorf("%v: a box was made (%v)", body, err)
		}
	}
	const environments = "uses its environment's GitHub account"
	refused(map[string]any{"environment": "e", "github": "alice"}, http.StatusBadRequest, environments)
	refused(map[string]any{"environment": "e", "github": "alice", "dry_run": true}, http.StatusBadRequest, environments)
	refused(map[string]any{"work_from": "work", "github": "alice"}, http.StatusBadRequest, environments)
	refused(map[string]any{"from": "bare", "github": "alice"}, http.StatusBadRequest, "keeps its source's GitHub account")
	refused(map[string]any{"image": "alpine", "github": "carol"}, http.StatusNotFound, "carol")
	refused(map[string]any{"image": "alpine", "github": "alice", "credentials": []string{"claude"}}, http.StatusBadRequest, "gh login")
	for _, p := range []api.ForkParams{{Environment: "e"}, {WorkFrom: "work"}, {Source: "bare"}} {
		p.ID, p.GitHub = "new", "alice"
		raw, _ := json.Marshal(p)
		if _, err := v.s.boxFork(t.Context(), raw, nil); rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "GitHub account") {
			t.Errorf("the CLI's %+v = %v", p, err)
		}
	}
	// The credentials setting leaves GitHub out.
	if _, _, err := v.s.store.putConfig("user", 0, "credentials = [\"claude\"]\n"); err != nil {
		t.Fatal(err)
	}
	if got := string(v.call(http.MethodPost, "/v1/boxes", map[string]any{"image": "alpine", "github": "alice"}, http.StatusBadRequest)); !strings.Contains(got, "gh login") {
		t.Errorf("left out by the setting: %s", got)
	}
}

// Switching, and choosing none, leave nothing of the first account in a box: at once
// in a running one, and in one asleep when it wakes.
func TestSwitchABoxsAccount(t *testing.T) {
	s, _, h := githubServer(t)
	alice, bob := signIn(t, s, aliceToken), signIn(t, s, bobToken)
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	set := func(id, login string) {
		t.Helper()
		wantStatus(t, doHTTPJSON(t, http.MethodPatch, ts.URL+"/v1/boxes/"+id, admin.Secret, map[string]any{"github": login}), http.StatusOK, id+" "+login)
	}
	state := func(id string, st api.BoxState) {
		t.Helper()
		githubBox(t, s, id, "", st, "default:*")
	}
	// Everything in the box's home, as text.
	left := func(id string) string {
		t.Helper()
		var all strings.Builder
		if err := filepath.WalkDir(h.home(id), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(p)
			fmt.Fprintf(&all, "%s:\n%s\n", p, data)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return all.String()
	}
	check := func(what, id string, now *api.GitHubSignIn, was ...api.GitHubSignIn) {
		t.Helper()
		got := left(id)
		for _, a := range was {
			for _, trace := range []string{a.Login, a.GitName, a.GitEmail, placeholderOf(t, s, a.Login)} {
				if strings.Contains(got, trace) {
					t.Errorf("%s: %s still has %q:\n%s", what, id, trace, got)
				}
			}
			if ph := placeholderOf(t, s, a.Login); swapped(t, s, id, ph) != ph {
				t.Errorf("%s: a process with %s's placeholder is still let through", what, a.Login)
			}
		}
		helper, _ := h.run(id, "git", "config", "--global", "--get-regexp", "credential")
		if now == nil {
			if got := h.hosts(id) + h.identity(id) + helper; got != " <>" {
				t.Errorf("%s: %s has %q", what, id, got)
			}
			return
		}
		if ph := placeholderOf(t, s, now.Login); !strings.Contains(h.hosts(id), ph) || swapped(t, s, id, ph) == ph || helper == "" ||
			h.identity(id) != now.GitName+" <"+now.GitEmail+">" {
			t.Errorf("%s: %s isn't %s's:\n%s", what, id, now.Login, got)
		}
	}
	for _, id := range []string{"run", "nap"} {
		state(id, api.BoxRunning)
		if err := s.applyUserLayer(t.Context(), w, id, []string{"default:*"}); err != nil {
			t.Fatal(err)
		}
		check("new", id, &alice, bob)
	}
	asleep := func(login string) {
		t.Helper()
		state("nap", api.BoxAsleep)
		before := left("nap")
		set("nap", login)
		if left("nap") != before {
			t.Errorf("a sleeping box was written to")
		}
		state("nap", api.BoxRunning)
		s.refreshCredentials(t.Context(), w, "nap")
	}
	set("run", "Bob-Work")
	asleep("Bob-Work")
	for _, id := range []string{"run", "nap"} {
		check("switched", id, &bob, alice)
	}
	set("run", "none")
	asleep("none")
	for _, id := range []string{"run", "nap"} {
		check("none", id, nil, alice, bob)
	}
	set("run", "")
	check("the main one again", "run", &alice, bob)
}

// Giving a box an account needs what giving it a login does.
func TestAccountOfABoxNeedsLogins(t *testing.T) {
	s := newLimitServer(t)
	newFakeGitHub(t)
	signIn(t, s.Server, aliceToken)
	secret := func(p api.TokenCreateParams) string {
		t.Helper()
		p.Name = "t"
		tok, err := s.createToken(p)
		if err != nil {
			t.Fatal(err)
		}
		return tok.Secret
	}
	write := []string{"boxes:read", "boxes:write", "exec"}
	logins := append([]string{"logins"}, write...)
	admin := []string{"admin"}
	for _, tc := range []struct {
		name   string
		token  api.TokenCreateParams
		box    string
		status int
		made   int // when a box is created with it
		why    string
	}{
		{"no logins", api.TokenCreateParams{Scopes: write}, "on-work", 403, 403, "logins scope"},
		{"one box's", api.TokenCreateParams{Scopes: logins, Boxes: []string{"on-work", "new"}}, "on-work", 403, 403, "limited to some boxes"},
		{"one box's, admin", api.TokenCreateParams{Scopes: admin, Boxes: []string{"on-work", "new"}}, "on-work", 403, 403, "limited to some boxes"},
		{"an environment's", api.TokenCreateParams{Scopes: admin, Environment: limitEnvironment}, "on-work", 403, 403, "forbidden"},
		{"an environment's, its own box", api.TokenCreateParams{Scopes: admin, Environment: limitEnvironment}, "live-work", 400, 0, "environment, app"},
		{"another profile's", api.TokenCreateParams{Scopes: logins, Profiles: []string{"default"}}, "on-work", 403, 403, `profile \"work\"`},
		{"a box without logins", api.TokenCreateParams{Scopes: admin}, "bare", 400, 0, "gh login"},
		{"a template box", api.TokenCreateParams{Scopes: admin}, "app-template", 400, 0, "environment, app"},
		{"its profile's", api.TokenCreateParams{Scopes: logins, Profiles: []string{"work"}}, "on-work", 200, 201, ""},
	} {
		tok := secret(tc.token)
		for _, login := range []string{"alice", "none", ""} {
			if login != "alice" && tc.box == "bare" {
				continue
			}
			got := wantStatus(t, doHTTPJSON(t, http.MethodPatch, s.url+"/v1/boxes/"+tc.box, tok, map[string]any{"github": login}), tc.status, tc.name)
			if !strings.Contains(string(got), tc.why) {
				t.Errorf("%s: %s, want %q", tc.name, got, tc.why)
			}
			if b, err := s.store.box(tc.box); err != nil || tc.status != 200 && b.GitHub != "" {
				t.Errorf("%s: the box has %q (%v)", tc.name, b.GitHub, err)
			}
		}
		if tc.made == 0 {
			continue
		}
		body := map[string]any{"id": "new", "image": "ubuntu", "profile": "work", "github": "alice"}
		if tc.name != "no logins" {
			body["credentials"] = []string{"gh"}
		}
		if got := wantStatus(t, doHTTPJSON(t, http.MethodPost, s.url+"/v1/boxes", tok, body), tc.made, tc.name+", new"); !strings.Contains(string(got), tc.why) {
			t.Errorf("%s, new: %s, want %q", tc.name, got, tc.why)
		}
	}
	// With a repository, before anything is cloned.
	if err := s.store.setBoxCredentials("on-work", []string{"work:*"}); err != nil {
		t.Fatal(err)
	}
	b, err := s.store.box("on-work")
	if err != nil {
		t.Fatal(err)
	}
	b.State = api.BoxRunning
	if err := s.store.putBox(b); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"repo": "github.com/acme/app", "github": "alice"}
	wantStatus(t, doHTTPJSON(t, http.MethodPost, s.url+"/v1/boxes/on-work/repos", secret(api.TokenCreateParams{Scopes: write}), body), http.StatusForbidden, "repository")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, s.url+"/v1/boxes/live-work/repos", secret(api.TokenCreateParams{Scopes: admin}), body), http.StatusBadRequest, "repository, in an environment")
}

// An agent doesn't pick which of the owner's accounts it gets.
func TestMCPCannotChooseAnAccount(t *testing.T) {
	s := newLimitServer(t)
	newFakeGitHub(t)
	signIn(t, s.Server, aliceToken)
	admin := &api.APIToken{Scopes: []string{"admin"}}
	for tool, args := range map[string]map[string]any{
		"hutch_create_box":   {"image": "ubuntu"},
		"hutch_create_boxes": {"image": "ubuntu", "count": 1},
		"hutch_run_once":     {"image": "ubuntu", "command": "true"},
		"hutch_fork_box":     {"box": "on-work"},
		"hutch_update_box":   {"box": "on-work"},
		"hutch_add_repo":     {"box": "on-work", "repo": "github.com/acme/app"},
	} {
		args["github"] = "alice"
		if _, err := mcpTool(t, s.Server, admin, tool, args); err == nil || !strings.Contains(err.Error(), "github") {
			t.Errorf("%s with an account = %v", tool, err)
		}
	}
	if len(s.made) != 0 {
		t.Errorf("made %v", s.made)
	}
}

// Signing out of an account names the boxes and snapshots that use it, and an old
// copy of a box that a machine brings back keeps its account.
func TestSignOutNamesTheBoxes(t *testing.T) {
	s, _, _ := githubServer(t)
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	githubBox(t, s, "mine", "", api.BoxAsleep, "default:*")
	if err := s.useBoxGitHub(t.Context(), "mine", "Bob-Work"); err != nil {
		t.Fatal(err)
	}
	if err := s.putReturned(api.Box{ID: "mine-returned", Worker: "w1", State: api.BoxAsleep, Created: time.Now().UTC()}, "mine", boxMeta{}); err != nil {
		t.Fatal(err)
	}
	if err := s.putReturned(api.Box{ID: "saved", Worker: "w1", State: api.BoxAsleep, Created: time.Now().UTC()}, "mine", boxMeta{kind: api.BoxSnapshot}); err != nil {
		t.Fatal(err)
	}
	err := s.githubRm(t.Context(), "bob-work")
	if rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("signing out = %v", err)
	}
	for _, name := range []string{"box mine,", "box mine-returned", "snapshot saved"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("%v doesn't name %s", err, name)
		}
	}
	// One that only follows the main account isn't in the way.
	githubBox(t, s, "follows", "", api.BoxAsleep, "default:*")
	for _, id := range []string{"mine", "mine-returned", "saved"} {
		if err := s.useBoxGitHub(t.Context(), id, "none"); err != nil {
			t.Fatal(err)
		}
	}
	for _, login := range []string{"bob-work", "alice"} {
		if err := s.githubRm(t.Context(), login); err != nil {
			t.Fatal(err)
		}
	}
}

// A repository can bring its account with it: the box has both, or neither.
func TestAddRepoWithAnAccount(t *testing.T) {
	v, g := accountVM(t, "app", "lib", "more")
	g.allow("acme/lib", bobToken, "")
	g.allow("acme/more", aliceToken, "")
	g.allow("acme/gone", aliceToken, "push")
	g.allow("acme/gone", bobToken, "push")
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "b", "image": "alpine", "github": "none"}, http.StatusCreated)
	var during string
	watch := func(then func()) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.hold = func(_ context.Context, p api.ExecParams) {
			if len(p.Argv) > 1 && p.Argv[0] == "git" && p.Argv[1] == "clone" {
				during = v.signedIn("b")
				if then != nil {
					then()
				}
			}
		}
	}
	watch(nil)

	// One that fails leaves the box as it was.
	if body := v.addRepo("b", map[string]any{"repo": "github.com/acme/gone", "github": "alice"}, http.StatusInternalServerError); during != "alice" || !strings.Contains(body, "clone") {
		t.Errorf("cloned as %q: %s", during, body)
	}
	v.hasAccount("b", "")

	body := v.addRepo("b", map[string]any{"repo": "github.com/acme/app", "github": "ALICE"}, http.StatusOK)
	if during != "alice" || !strings.Contains(body, "app") {
		t.Errorf("cloned as %q: %s", during, body)
	}
	v.hasAccount("b", "alice")
	v.addRepo("b", map[string]any{"repo": "github.com/acme/lib"}, http.StatusOK)
	v.hasAccount("b", "alice")

	// Bob can't see lib, which is in the box.
	before := v.tree("b")
	if body := v.addRepo("b", map[string]any{"repo": "github.com/acme/more", "github": "Bob-Work"}, http.StatusBadRequest); !strings.Contains(body, "Bob-Work can't see github.com/acme/lib") {
		t.Errorf("with lib there: %s", body)
	}
	if body := string(v.call(http.MethodPatch, "/v1/boxes/b", map[string]any{"github": "Bob-Work", "ttl": "1h"}, http.StatusBadRequest)); !strings.Contains(body, "Bob-Work can't see github.com/acme/lib") {
		t.Errorf("switch with lib there: %s", body)
	}
	if b, err := v.s.store.box("b"); err != nil || b.Expires != nil || v.tree("b") != before {
		t.Errorf("a refusal changed the box: %+v, %v", b, err)
	}
	v.hasAccount("b", "alice")

	// What the box says is no repository is passed over.
	for _, origin := range []string{"/workspace/app", "git@github.com:acme", "https://github.com/acme/app;id", "--upload-pack=x", "https://gitlab.com/acme/x"} {
		gitIn(t, v.ws("b")+"/lib", "config", "remote.origin.url", origin)
		v.call(http.MethodPatch, "/v1/boxes/b", map[string]any{"github": "Bob-Work"}, http.StatusOK)
		v.hasAccount("b", "Bob-Work")
		v.call(http.MethodPatch, "/v1/boxes/b", map[string]any{"github": "alice"}, http.StatusOK)
	}
	gitIn(t, v.ws("b")+"/lib", "config", "remote.origin.url", "git@github.com:acme/lib.git")
	v.call(http.MethodPatch, "/v1/boxes/b", map[string]any{"github": "Bob-Work"}, http.StatusBadRequest)

	// The account chosen during a clone that fails stays.
	watch(func() {
		if err := v.s.useBoxGitHub(t.Context(), "b", "Bob-Work"); err != nil {
			t.Error(err)
		}
	})
	v.addRepo("b", map[string]any{"repo": "github.com/acme/gone", "path": "gone", "github": "none"}, http.StatusInternalServerError)
	if during != "" {
		t.Errorf("cloned as %q", during)
	}
	v.hasAccount("b", "Bob-Work")
}
