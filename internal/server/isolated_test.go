package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// operator signs v's server in to a GitHub account and gives it a user layer.
func (v *repoVM) operator() {
	v.t.Helper()
	gh := githubAccount{GitHubAccount: api.GitHubAccount{Login: "octocat", GitName: "Octo", GitEmail: "octo@x"},
		Secret: keys.Secret{Key: keys.Norm("oauth_token"), Real: "gho_real", Placeholders: []string{"gho_hutch"}}}
	if err := v.s.changeGitHub(func(c *githubAccounts) error {
		c.Main, c.Accounts = gh.Login, []githubAccount{gh}
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	putLayer(v.t, v.s.store, api.UserLayer{GitName: "Me", GitEmail: "me@x",
		Files: map[string][]guestproto.File{"claude": {{Path: "~/.claude/CLAUDE.md", Mode: 0o600, Data: []byte("mine")}}}})
}

func (v *repoVM) call(method, path string, body any, want int) []byte {
	v.t.Helper()
	return wantStatus(v.t, doHTTPJSON(v.t, method, v.url+path, v.token, body), want, method+" "+path)
}

func (v *repoVM) detail(slug string) httpEnvironmentDetailResp {
	v.t.Helper()
	var out httpEnvironmentDetailResp
	if err := json.Unmarshal(v.call(http.MethodGet, "/v1/environments/"+slug, nil, http.StatusOK), &out); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// clean fails unless box got nothing of the operator's and no outward network.
func (v *repoVM) clean(box string, egress keys.EgressMode) {
	v.t.Helper()
	creds, err := v.s.store.boxCredentials(box)
	if err != nil || len(creds) != 0 {
		v.t.Errorf("%s: logins %v, %v", box, creds, err)
	}
	if v.saw(box, "CLAUDE.md") {
		v.t.Errorf("%s: the user layer's files were written", box)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.idents[box] != "" || v.egress[box] != egress {
		v.t.Errorf("%s: identity %q, egress %q, want %q", box, v.idents[box], v.egress[box], egress)
	}
}

func TestIsolatedEnvironment(t *testing.T) {
	v := newRepoVM(t)
	v.operator()

	for _, extra := range []map[string]any{{"github": "octocat"}, {"profile": defaultProfile}} {
		body := map[string]any{"name": "no", "isolated": true}
		for k, val := range extra {
			body[k] = val
		}
		v.call(http.MethodPost, "/v1/environments", body, http.StatusBadRequest)
	}
	var done opDoneHTTPResponse
	_ = json.Unmarshal(v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "third", "isolated": true,
		"repos": []map[string]any{{"repo": "github.com/bob/app"}}}, http.StatusCreated), &done)
	e := *done.Environment
	if e.GitHub != "" || e.BoxProfile != "" || e.ProfileFrom != "" || e.ConfigVersion != 1 {
		t.Fatalf("isolated environment = %+v", e)
	}
	if linked, err := v.s.linkEnvironments(t.Context(), "octocat"); err != nil || len(linked) != 0 {
		t.Fatalf("linked %v, %v", linked, err)
	}
	v.call(http.MethodPatch, "/v1/environments/third", map[string]any{"github": "octocat"}, http.StatusBadRequest)
	v.call(http.MethodPatch, "/v1/environments/third", map[string]any{"profile": defaultProfile}, http.StatusBadRequest)
	writer, err := v.s.createToken(api.TokenCreateParams{Name: "writer", Scopes: []string{"boxes:read", "boxes:write", "logins"}})
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodPatch, v.url+"/v1/environments/third", writer.Secret, map[string]any{"isolated": false}), http.StatusForbidden, "writer un-isolates")

	// Build and fork, with no repository so nothing has to be cloned.
	_ = json.Unmarshal(v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "sand", "isolated": true,
		"recipe": map[string]string{"on-create.sh": "true\n"}}, http.StatusCreated), &done)
	sand := *done.Environment
	t1 := v.template("sand", map[string]any{})
	v.clean("sand-template", keys.EgressDeny)
	create := func(body map[string]any) {
		t.Helper()
		v.call(http.MethodPost, "/v1/boxes", body, http.StatusCreated)
	}
	create(map[string]any{"id": "work", "environment": sand.ID, "credentials": []string{"*"}}) // comes to none
	v.clean("work", keys.EgressDeny)
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"environment": "sand", "credentials": []string{"claude"}}, http.StatusBadRequest)
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "http", "environment": "sand"}, http.StatusCreated)
	v.clean("http", keys.EgressDeny)
	v.call(http.MethodPost, "/v1/boxes/work/fork", map[string]any{"name": "disk"}, http.StatusCreated)
	v.clean("disk", keys.EgressDeny)
	if egress, _, _ := v.s.store.boxNetwork("disk"); egress != keys.EgressDeny {
		t.Errorf("disk's recorded egress = %q", egress)
	}
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "open", "environment": "sand", "egress": "open"}, http.StatusCreated)
	v.clean("open", keys.EgressOpen)
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "raw", "from": t1.Box}, http.StatusBadRequest)

	// The recipe's own policy wins over the default.
	v.call(http.MethodPut, "/v1/environments/sand/recipe/file", map[string]any{"path": "hutch.toml",
		"text": "network.egress = \"allowlist\"\nnetwork.domains = [\"proxy.golang.org\"]\n"}, http.StatusOK)
	create(map[string]any{"id": "listed", "environment": "sand"})
	v.clean("listed", keys.EgressAllowlist)
}

// An isolated build is open only for Hutch's own setup.
func TestIsolatedBuildLocksDownBeforeItsCode(t *testing.T) {
	v := newRepoVM(t, "app")
	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "third", "isolated": true,
		"repos":  []map[string]any{{"repo": "github.com/acme/app"}},
		"recipe": map[string]string{"services": "web: true\n", "on-create.sh": "true\n", "verify.sh": "true\n"}}, http.StatusCreated)
	v.call(http.MethodPost, "/v1/environments/third/secrets/file", map[string]any{"path": ".env", "text": "A=1"}, http.StatusOK)
	v.template("third", map[string]any{})
	want := map[string]keys.EgressMode{
		"git clone": keys.EgressOpen, string(agents.Tools): keys.EgressOpen,
		excludeSecretsScript:    keys.EgressDeny, // run as the secrets are written
		guestproto.ServicesPath: keys.EgressDeny, "on-create.sh": keys.EgressDeny, "verify.sh": keys.EgressDeny,
	}
	for part, egress := range want {
		n := 0
		for _, c := range v.ran {
			if strings.Contains(c.argv, part) {
				n++
				if c.egress != egress {
					t.Errorf("%.40q ran with egress %q, want %q", part, c.egress, egress)
				}
			}
		}
		if n == 0 {
			t.Errorf("%.40q never ran", part)
		}
	}
	v.clean("third-template", keys.EgressDeny)
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "work", "environment": "third"}, http.StatusCreated)
	v.clean("work", keys.EgressDeny)

	// The template box, cut off by now, isn't what the next build reads from.
	v.call(http.MethodPost, "/v1/environments/third/template-box", map[string]any{}, http.StatusOK)
	v.push("app", "NEW", "x\n")
	if t2 := v.template("third", map[string]any{}); t2.Commits["."] != gitIn(t, v.origin("app"), "rev-parse", "main") {
		t.Fatalf("rebuilt at %v", t2.Commits)
	}
	if _, err := v.s.store.box("third-resolve"); err == nil {
		t.Error("the box the commits were read in is still there")
	}

	// A template box that fails during Hutch's setup, open until then, isn't left.
	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "gone", "isolated": true,
		"repos": []map[string]any{{"repo": "github.com/acme/missing"}}}, http.StatusCreated)
	resp := doHTTPJSON(t, http.MethodPost, v.url+"/v1/environments/gone/template-box", v.token, map[string]any{})
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if _, err := v.s.store.box("gone-template"); err == nil {
		t.Error("the half-made template box is still there")
	}

	// The recipe's allowlist is what it locks down to.
	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "listed", "isolated": true,
		"recipe": map[string]string{"hutch.toml": "network.egress = \"allowlist\"\nnetwork.domains = [\"proxy.golang.org\"]\n", "on-create.sh": "true\n"}}, http.StatusCreated)
	v.template("listed", map[string]any{})
	v.clean("listed-template", keys.EgressAllowlist)
}

func TestIsolatingAnEnvironment(t *testing.T) {
	v := newRepoVM(t)
	v.operator()
	e := v.environment("sand", nil)
	v.call(http.MethodPatch, "/v1/environments/sand", map[string]any{"github": "octocat", "profile": defaultProfile}, http.StatusOK)
	v.template("sand", map[string]any{})
	v.fork(e.ID, "before")
	if !v.saw("before", "CLAUDE.md") || v.idents["before"] != "Octoocto@x" {
		t.Fatalf("a box that isn't isolated: wrote %v, identity %q", v.wrote["before"], v.idents["before"])
	}

	var got api.Environment
	_ = json.Unmarshal(v.call(http.MethodPatch, "/v1/environments/sand", map[string]any{"isolated": true}, http.StatusOK), &got)
	if got.GitHub != "" || got.Profile != "" || !got.Isolated {
		t.Fatalf("isolated = %+v", got)
	}
	// Disks from before hold the operator's files.
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"environment": "sand"}, http.StatusConflict)
	v.call(http.MethodPost, "/v1/boxes/before/fork", map[string]any{"name": "copy"}, http.StatusConflict)

	var applied applyConfigHTTPResponse
	_ = json.Unmarshal(v.call(http.MethodPost, "/v1/environments/sand/apply-config", nil, http.StatusOK), &applied)
	if len(applied.Applied) != 1 || applied.Applied[0].Error != "" || !slices.Contains(applied.Applied[0].Changes, "egress") {
		t.Fatalf("applied = %+v", applied)
	}
	if creds, _ := v.s.store.boxCredentials("before"); len(creds) != 0 || v.egress["before"] != keys.EgressDeny || v.idents["before"] != "" {
		t.Fatalf("before: logins %v, egress %q, identity %q", creds, v.egress["before"], v.idents["before"])
	}

	v.template("sand", map[string]any{})
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "after", "environment": e.ID}, http.StatusCreated)
	v.clean("after", keys.EgressDeny)
}

// Going back to the recipe a template and its boxes were made from leaves
// nothing to rebuild for it.
func TestRestoredRecipeIsNoDrift(t *testing.T) {
	v := newRepoVM(t, "app")
	e := v.environment("app", map[string]string{".": "app"})
	file := "/v1/environments/app/recipe/file"
	edit := func(text, was string) {
		t.Helper()
		body := map[string]any{"path": "on-create.sh", "text": text}
		if was != "" {
			body["sha"] = contentDigest([]byte(was))
		}
		v.call(http.MethodPut, file, body, http.StatusOK)
	}
	restore := func(revision int) {
		t.Helper()
		v.call(http.MethodPost, "/v1/environments/app/recipe/restore", map[string]any{"revision": revision}, http.StatusOK)
	}
	want := func(when string, outdated int, reasons ...string) {
		t.Helper()
		d := v.detail("app")
		if d.TemplateStale != (len(reasons) > 0) || !slices.Equal(d.StaleReasons, reasons) || len(d.OutdatedBoxes) != outdated {
			t.Fatalf("%s: stale %v %q, outdated %q", when, d.TemplateStale, d.StaleReasons, d.OutdatedBoxes)
		}
		var list []httpEnvironmentSummary
		_ = json.Unmarshal(v.call(http.MethodGet, "/v1/environments", nil, http.StatusOK), &list)
		if len(list) != 1 || list[0].TemplateStale != d.TemplateStale || list[0].OutdatedBoxes != outdated {
			t.Fatalf("%s: list = %+v", when, list)
		}
	}
	edit("# a\n", "")
	v.template("app", map[string]any{})
	v.fork(e.ID, "work")
	want("built", 0)
	edit("# b\n", "# a\n")
	want("edited", 1, "recipe")
	restore(1)
	want("restored", 0)
	edit("# b\n", "# a\n")
	edit("# a\n", "# b\n")
	want("undone by hand", 0)

	// Something else that changed still counts, and only that.
	edit("# b\n", "# a\n")
	v.call(http.MethodPost, "/v1/environments/app/secrets/file", map[string]any{"path": ".env", "text": "A=1"}, http.StatusOK)
	want("recipe and secrets", 1, "recipe", "secrets")
	restore(1)
	want("secrets only", 1, "secrets")
	edit("# b\n", "# a\n")
	restore(1)
	want("secrets still", 1, "secrets")
}

func TestConfigDriftAndApply(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	e := v.environment("app", map[string]string{".": "app"})
	version := func(want int) {
		t.Helper()
		if got := v.detail("app").Environment.ConfigVersion; got != want {
			t.Fatalf("config_version = %d, want %d", got, want)
		}
	}
	v.template("app", map[string]any{})
	v.fork(e.ID, "work")
	v.fork(e.ID, "napping")
	if d := v.detail("app"); d.TemplateStale || len(d.StaleReasons) != 0 || len(d.OutdatedBoxes) != 0 || d.ActiveBoxes[0].ConfigVersion != 1 {
		t.Fatalf("fresh = %+v", d)
	}

	secret := map[string]any{"path": ".env", "text": "A=1"}
	v.call(http.MethodPost, "/v1/environments/app/secrets/file", secret, http.StatusOK)
	version(2)
	v.call(http.MethodPost, "/v1/environments/app/secrets/file", secret, http.StatusOK)
	version(2) // the same files
	v.call(http.MethodPatch, "/v1/environments/app", map[string]any{"profile": defaultProfile}, http.StatusOK)
	version(3)
	v.call(http.MethodPatch, "/v1/environments/app", map[string]any{"profile": defaultProfile, "name": "App"}, http.StatusOK)
	version(3)
	v.operator()
	v.call(http.MethodPatch, "/v1/environments/app", map[string]any{"github": "octocat"}, http.StatusOK)
	version(4)

	d := v.detail("app")
	slices.Sort(d.OutdatedBoxes)
	if !d.TemplateStale || !slices.Equal(d.StaleReasons, []string{"secrets", "settings"}) || !slices.Equal(d.OutdatedBoxes, []string{"napping", "work"}) {
		t.Fatalf("drifted = %+v", d)
	}
	var list []httpEnvironmentSummary
	_ = json.Unmarshal(v.call(http.MethodGet, "/v1/environments", nil, http.StatusOK), &list)
	if len(list) != 1 || !list[0].TemplateStale || list[0].OutdatedBoxes != 2 {
		t.Fatalf("list = %+v", list)
	}

	napping, err := v.s.store.box("napping")
	if err != nil {
		t.Fatal(err)
	}
	napping.State = api.BoxAsleep
	if err := v.s.store.putBox(napping); err != nil {
		t.Fatal(err)
	}
	apply := func(body any) applyConfigHTTPResponse {
		t.Helper()
		var out applyConfigHTTPResponse
		_ = json.Unmarshal(v.call(http.MethodPost, "/v1/environments/app/apply-config", body, http.StatusOK), &out)
		return out
	}
	v.call(http.MethodPost, "/v1/environments/app/apply-config", map[string]any{"boxes": []string{"app-template"}}, http.StatusBadRequest)
	out := apply(nil)
	byBox := map[string]appliedBoxConfig{}
	for _, a := range out.Applied {
		byBox[a.Box] = a
	}
	if out.ConfigVersion != 4 || len(out.NeedsRebuild) != 0 || byBox["work"].Error != "" ||
		!slices.Contains(byBox["work"].Changes, "secrets") || slices.Contains(byBox["work"].Changes, "github") || // the edit reached it at once
		byBox["napping"].Error == "" {
		t.Fatalf("applied = %+v", out)
	}
	if got := readFile(t, v.ws("work")+"/.env"); got != "A=1" {
		t.Fatalf(".env = %q", got)
	}
	if d := v.detail("app"); !slices.Equal(d.OutdatedBoxes, []string{"napping"}) {
		t.Fatalf("outdated = %v", d.OutdatedBoxes)
	}

	v.call(http.MethodPost, "/v1/environments/app/repos", map[string]any{"repo": "github.com/acme/lib"}, http.StatusOK)
	version(5)
	v.call(http.MethodPut, "/v1/environments/app/recipe/file", map[string]any{"path": "verify.sh", "text": "true\n"}, http.StatusOK)
	version(6)
	if d := v.detail("app"); !slices.Equal(d.StaleReasons, []string{"recipe", "repos", "secrets", "settings"}) {
		t.Fatalf("reasons = %v", d.StaleReasons)
	}
	if out := apply(map[string]any{"boxes": []string{"work"}}); !slices.Equal(out.NeedsRebuild, []string{"recipe", "repos"}) || out.Applied[0].Error != "" {
		t.Fatalf("applied = %+v", out)
	}
	v.template("app", map[string]any{})
	if d := v.detail("app"); d.TemplateStale {
		t.Fatalf("rebuilt = %+v", d)
	}

	// A box the edit never reached has its account changed now.
	v.mu.Lock()
	v.marks["work"] = ""
	v.mu.Unlock()
	v.call(http.MethodPatch, "/v1/environments/app", map[string]any{"profile": ""}, http.StatusOK)
	if out := apply(map[string]any{"boxes": []string{"work"}}); !slices.Contains(out.Applied[0].Changes, "github") {
		t.Fatalf("applied = %+v", out)
	}
	v.call(http.MethodPatch, "/v1/environments/app", map[string]any{"profile": defaultProfile}, http.StatusOK)
	apply(map[string]any{"boxes": []string{"work"}})
}

// Secrets are stored for an isolated environment, with a warning that its code
// can read them.
func TestIsolatedSecretsWarn(t *testing.T) {
	v := newRepoVM(t)
	for name, isolated := range map[string]bool{"plain": false, "locked": true} {
		v.call(http.MethodPost, "/v1/environments", map[string]any{"name": name, "isolated": isolated}, http.StatusCreated)
		for _, files := range [][]guestproto.File{{{Path: ".env", Data: []byte("A=1")}}, nil} {
			raw, _ := json.Marshal(api.Secrets{Environment: name, Files: files})
			res, err := v.s.secretsPut(t.Context(), raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := res.(api.Secrets).Warning != ""; got != (isolated && files != nil) {
				t.Errorf("%s, %d files: warned %v", name, len(files), got)
			}
		}
	}
}

// An isolated template isn't refreshed with other agents, which would take the
// network with its services running: a rebuild installs them.
func TestIsolatedTemplateKeepsItsAgents(t *testing.T) {
	v := newRepoVM(t)
	for name, isolated := range map[string]bool{"plain": false, "locked": true} {
		v.call(http.MethodPost, "/v1/environments", map[string]any{"name": name, "isolated": isolated}, http.StatusCreated)
		tmpl := v.template(name, map[string]any{})
		tmpl.Agents = "older"
		if got := v.s.agentsOutdated(tmpl); got == isolated {
			t.Errorf("%s: outdated = %v", name, got)
		}
	}
}

// Apply config takes away the secret files the environment no longer has, from
// a box made from a template version too.
func TestApplyConfigRemovesSecretFiles(t *testing.T) {
	v := newRepoVM(t, "app")
	v.environment("app", map[string]string{".": "app"})
	set := func(path string) {
		v.call(http.MethodPost, "/v1/environments/app/secrets/file", map[string]any{"path": path, "text": "A=1"}, http.StatusOK)
	}
	rm := func(path string) {
		v.call(http.MethodDelete, "/v1/environments/app/secrets/file?path="+path, nil, http.StatusOK)
	}
	set("old.env")
	v.template("app", map[string]any{})
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "work", "environment": "app"}, http.StatusCreated)
	apply := func(when string, have ...string) {
		t.Helper()
		var out applyConfigHTTPResponse
		_ = json.Unmarshal(v.call(http.MethodPost, "/v1/environments/app/apply-config", nil, http.StatusOK), &out)
		if len(out.Applied) != 1 || out.Applied[0].Error != "" || !slices.Equal(out.Applied[0].Changes, []string{"secrets"}) {
			t.Fatalf("%s: applied = %+v", when, out)
		}
		for _, name := range []string{"old.env", "new.env"} {
			_, err := os.Stat(v.ws("work") + "/" + name)
			if (err == nil) != slices.Contains(have, name) {
				t.Errorf("%s: %s: %v", when, name, err)
			}
		}
	}
	// Renamed: only the new path stays.
	set("new.env")
	rm("old.env")
	apply("renamed", "new.env")
	// The last one removed.
	rm("new.env")
	apply("none left")
	if m, err := v.s.store.meta("work"); err != nil || len(m.secrets) != 0 {
		t.Fatalf("recorded %v, %v", m.secrets, err)
	}
}

func TestApplyConfigAfterDiskRollback(t *testing.T) {
	for _, path := range []string{"VM crash", "renumbered fallback", "lost machine", "sleep and wake"} {
		for _, scenario := range []string{"before save", "after save", "edited file", "normal sleep"} {
			if (path == "sleep and wake") != (scenario == "normal sleep") ||
				path == "renumbered fallback" && scenario != "before save" {
				continue
			}
			t.Run(path+"/"+scenario, func(t *testing.T) {
				v := newRepoVM(t, "app")
				e := v.environment("app", map[string]string{".": "app"})
				set := func(path, text string) {
					v.call(http.MethodPost, "/v1/environments/app/secrets/file", map[string]any{"path": path, "text": text}, http.StatusOK)
				}
				apply := func() []appliedBoxConfig {
					var out applyConfigHTTPResponse
					if err := json.Unmarshal(v.call(http.MethodPost, "/v1/environments/app/apply-config", nil, http.StatusOK), &out); err != nil {
						t.Fatal(err)
					}
					return out.Applied
				}
				snapshot := func() map[string]string {
					files := map[string]string{}
					for _, name := range []string{"replace.env", "remove.env"} {
						data, err := os.ReadFile(v.ws("work") + "/" + name)
						if err == nil {
							files[name] = string(data)
						} else if !os.IsNotExist(err) {
							t.Fatal(err)
						}
					}
					return files
				}
				restore := func(saved map[string]string) error {
					for _, name := range []string{"replace.env", "remove.env"} {
						file := v.ws("work") + "/" + name
						if data, ok := saved[name]; ok {
							if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
								return err
							}
						} else if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
							return err
						}
					}
					return nil
				}
				gen := func(n int) api.Box {
					b, err := v.s.store.box("work")
					if err != nil {
						t.Fatal(err)
					}
					b.Generation = n
					if err := v.s.store.putBox(b); err != nil {
						t.Fatal(err)
					}
					return b
				}

				set("replace.env", "old")
				set("remove.env", "remove me")
				v.template("app", map[string]any{})
				v.fork(e.ID, "work")
				b := gen(1)
				if scenario == "edited file" {
					if err := os.WriteFile(v.ws("work")+"/replace.env", []byte("edited"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				saved := snapshot()
				if scenario == "edited file" {
					if err := os.WriteFile(v.ws("work")+"/replace.env", []byte("old"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				set("replace.env", "intermediate")
				if got := apply(); len(got) != 1 || got[0].Error != "" {
					t.Fatalf("first apply = %+v", got)
				}
				set("replace.env", "new")
				v.call(http.MethodDelete, "/v1/environments/app/secrets/file?path=remove.env", nil, http.StatusOK)
				if got := apply(); len(got) != 1 || got[0].Error != "" {
					t.Fatalf("second apply = %+v", got)
				}
				if got := snapshot(); len(got) != 1 || got["replace.env"] != "new" {
					t.Fatalf("files after apply = %v", got)
				}
				if scenario == "after save" {
					b = gen(2)
					saved = snapshot()
				}

				switch path {
				case "VM crash", "renumbered fallback":
					if err := restore(saved); err != nil {
						t.Fatal(err)
					}
					renumbered := path == "renumbered fallback"
					if renumbered {
						b.Generation = 3
					}
					b.State = api.BoxAsleep
					_, err := v.s.workerMux(b.Worker)[api.WorkerReport](t.Context(), mustJSON(api.Report{
						Boxes: []api.BoxReport{{Box: b}}, Crashed: []api.Crash{{Box: b.ID, State: b.State, Slept: renumbered}},
					}), nil)
					if err != nil {
						t.Fatal(err)
					}
					if renumbered {
						if _, err := v.s.awake(t.Context(), b.ID); err != nil {
							t.Fatal(err)
						}
					} else {
						eventually(t, "box didn't wake after crash", func() bool {
							got, err := v.s.store.box(b.ID)
							return err == nil && got.State == api.BoxRunning
						})
					}
				case "sleep and wake":
					v.call(http.MethodPost, "/v1/boxes/work/sleep", nil, http.StatusOK)
					if got := v.detail("app").OutdatedBoxes; len(got) != 0 {
						t.Fatalf("normal sleep marked boxes outdated: %v", got)
					}
					v.call(http.MethodPost, "/v1/boxes/work/wake", nil, http.StatusOK)
				case "lost machine":
					if scenario != "after save" {
						gen(2) // The newer local save never reached the bucket.
					}
					mem := bucket.NewMem()
					v.s.vault.Store(&vault{bucket: mem})
					at, err := v.s.storeOf(b)
					if err != nil {
						t.Fatal(err)
					}
					m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
					if err := (&durable.Store{Bucket: mem}).PutManifest(t.Context(), v.s.master.EnvironmentKey(at.Environment), durable.ManifestName(at.Prefix, b.Owner, b.Generation), m); err != nil {
						t.Fatal(err)
					}
					serveWorkerWithStreams(t, v.s, "w2", api.Worker{ID: "w2", Name: "m2", CPUs: 32, MemMiB: 65536}, rpc.Mux{
						api.BoxRestore: rpc.Typed(func(_ context.Context, p api.RestoreParams, _ *rpc.Out) (any, error) {
							return api.Box{ID: p.ID, State: api.BoxAsleep, Generation: p.Generation, Created: b.Created}, restore(saved)
						}),
						api.BoxFiles: rpc.Typed(v.files),
						api.BoxExec:  rpc.Typed(v.exec),
					}, rpc.Streams{api.BoxExecIn: v.execIn})
					v.s.mu.Lock()
					delete(v.s.workers, b.Worker)
					v.s.mu.Unlock()
					if err := v.s.lose(t.Context(), api.Worker{ID: b.Worker, Name: "m1"}, rpc.NewOutWriters(io.Discard, io.Discard)); err != nil {
						t.Fatal(err)
					}
					eventually(t, "box didn't wake on second machine", func() bool {
						got, err := v.s.store.box(b.ID)
						return err == nil && got.Worker == "w2" && got.State == api.BoxRunning
					})
				}

				outdated := v.detail("app").OutdatedBoxes
				got := apply()
				if scenario == "after save" || scenario == "normal sleep" {
					if len(outdated) != 0 || len(got) != 0 {
						t.Fatalf("after save, outdated = %v, applied = %+v", outdated, got)
					}
					if files := snapshot(); len(files) != 1 || files["replace.env"] != "new" {
						t.Fatalf("files after restoring the new save = %v", files)
					}
					return
				}
				if !slices.Equal(outdated, []string{"work"}) || len(got) != 1 {
					t.Fatalf("after rollback, outdated = %v, applied = %+v", outdated, got)
				}
				want := "new"
				if scenario == "edited file" {
					want = "edited"
					if !strings.Contains(got[0].Error, "was edited in the box") {
						t.Fatalf("applying over an edit = %+v", got)
					}
				} else if got[0].Error != "" || !slices.Equal(got[0].Changes, []string{"secrets"}) {
					t.Fatalf("repair apply = %+v", got)
				}
				if files := snapshot(); len(files) != 1 || files["replace.env"] != want {
					t.Fatalf("files after recovery apply = %v, want only replace.env=%s", files, want)
				}
			})
		}
	}
}

// A copy of a box whose disk went back is as uncertain as its source, also when
// that is only seen as the source is saved to be copied.
func TestCopyOfARolledBackBoxGetsRepaired(t *testing.T) {
	for _, dead := range []bool{false, true} {
		t.Run(fmt.Sprintf("found dead=%v", dead), func(t *testing.T) { testCopyOfARolledBackBox(t, dead) })
	}
}

func testCopyOfARolledBackBox(t *testing.T, dead bool) {
	v := newRepoVM(t, "app")
	e := v.environment("app", map[string]string{".": "app"})
	v.call(http.MethodPost, "/v1/environments/app/secrets/file", map[string]any{"path": "gone.env", "text": "leaked"}, http.StatusOK)
	v.template("app", map[string]any{})
	v.fork(e.ID, "work")
	b, err := v.s.store.box("work")
	if b.State, b.Generation = api.BoxRunning, 1; err != nil || v.s.store.putBox(b) != nil {
		t.Fatal(err)
	}
	v.call(http.MethodDelete, "/v1/environments/app/secrets/file?path=gone.env", nil, http.StatusOK)
	v.call(http.MethodPost, "/v1/environments/app/apply-config", nil, http.StatusOK)
	if v.dead = dead; !dead {
		if _, err := v.s.store.exec(invalidateSecrets+` WHERE box_id = ?`, "work"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(v.ws("work")+"/gone.env", []byte("leaked"), 0o600); err != nil {
		t.Fatal(err)
	}
	v.call(http.MethodPost, "/v1/boxes/work/fork", map[string]any{"name": "copy"}, http.StatusCreated)
	if err := os.MkdirAll(v.ws("copy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v.ws("copy")+"/gone.env", []byte("leaked"), 0o600); err != nil {
		t.Fatal(err)
	}
	v.call(http.MethodPost, "/v1/environments/app/apply-config", nil, http.StatusOK)
	if _, err := os.Stat(v.ws("copy") + "/gone.env"); err == nil {
		t.Error("the copy still has the removed secret")
	}
}

func TestSecretFilesAreLimited(t *testing.T) {
	v := newRepoVM(t)
	v.environment("app", nil)
	half := strings.Repeat("a", api.MaxSecretsSize/2)
	v.call(http.MethodPost, "/v1/environments/app/secrets/file", map[string]any{"path": "a", "text": half}, http.StatusOK)
	got := v.call(http.MethodPost, "/v1/environments/app/secrets/file", map[string]any{"path": "b", "text": half}, http.StatusBadRequest)
	if !strings.Contains(string(got), "1 MiB") {
		t.Fatalf("refused with %s", got)
	}
}

// A new box has the secret files its environment has now, whatever the template
// it starts from was built with, before on-create.sh runs; its services are
// restarted only when they differ.
func TestNewBoxGetsCurrentSecrets(t *testing.T) {
	for _, isolated := range []bool{false, true} {
		t.Run(fmt.Sprintf("isolated=%v", isolated), func(t *testing.T) {
			v := newRepoVM(t, "app")
			v.environment("app", map[string]string{".": "app"})
			v.call(http.MethodPatch, "/v1/environments/app", map[string]any{"isolated": isolated}, http.StatusOK)
			v.call(http.MethodPut, "/v1/environments/app/recipe/file", map[string]any{"path": "on-create.sh", "text": "cat .env old.env > \"$PWD.saw\" 2>&1 || true\n"}, http.StatusOK)
			set := func(path, text string) {
				v.call(http.MethodPost, "/v1/environments/app/secrets/file", map[string]any{"path": path, "text": text}, http.StatusOK)
			}
			set(".env", "v1\n")
			set("old.env", "old\n")
			v.template("app", map[string]any{})
			// made creates a box and reports what was done to it beyond its code:
			// whether files were sent and services restarted.
			made := func(id string) (sent, restarted bool) {
				t.Helper()
				v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": id, "environment": "app"}, http.StatusCreated)
				v.mu.Lock()
				defer v.mu.Unlock()
				for _, c := range v.ran {
					restarted = restarted || c.box == id && strings.Contains(c.argv, `kill -HUP 1`)
				}
				return slices.Contains(v.wrote[id], ".env"), restarted
			}
			if sent, restarted := made("same"); sent || restarted {
				t.Errorf("secrets unchanged: files sent %v, services restarted %v", sent, restarted)
			}
			set(".env", "v2\n")
			v.call(http.MethodDelete, "/v1/environments/app/secrets/file?path=old.env", nil, http.StatusOK)
			if sent, restarted := made("new"); !sent || !restarted {
				t.Errorf("secrets changed: files sent %v, services restarted %v", sent, restarted)
			}
			if got := readFile(t, v.ws("new")+"/.env"); got != "v2\n" {
				t.Errorf(".env = %q", got)
			}
			if _, err := os.Stat(v.ws("new") + "/old.env"); err == nil {
				t.Error("the removed secret is still there")
			}
			if got := readFile(t, v.ws("new")+".saw"); !strings.HasPrefix(got, "v2\n") || strings.Contains(got, "\nold") {
				t.Errorf("on-create.sh saw %q", got)
			}
			if m, err := v.s.store.meta("new"); err != nil || !m.secrets.equal(recordOf([]guestproto.File{{Path: ".env", Data: []byte("v2\n")}})) {
				t.Errorf("recorded %v, %v", m.secrets, err)
			}
			// The template is stale, and only the box from before is behind.
			if d := v.detail("app"); !d.TemplateStale || !slices.Equal(d.OutdatedBoxes, []string{"same"}) {
				t.Errorf("stale %v, outdated %v", d.TemplateStale, d.OutdatedBoxes)
			}
		})
	}
}
