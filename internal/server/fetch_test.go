package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
)

// fetched is how box's origin was brought up to date: in it, for it, both, or not at all.
func (v *repoVM) fetched(box string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	var by []string
	for _, c := range v.ran {
		how := ""
		switch {
		case c.box != box:
		case strings.Contains(c.argv, "fetch -q --prune --no-recurse-submodules origin"):
			how = "itself"
		case strings.Contains(c.argv, " update-ref "):
			how = "lead"
		}
		if how != "" && !slices.Contains(by, how) {
			by = append(by, how)
		}
	}
	return strings.Join(by, " ")
}

// limited fails unless box's network is egress now.
func (v *repoVM) limited(box string, egress keys.EgressMode) {
	v.t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.egress[box] != egress {
		v.t.Errorf("%s: egress %q, want %q", box, v.egress[box], egress)
	}
}

// However a box of a limited environment is made, it starts on origin's newest
// commit, fetched for it by the lead, and is never open.
func TestLimitedBoxesAreFetchedFor(t *testing.T) {
	for _, egress := range []keys.EgressMode{keys.EgressDeny, keys.EgressAllowlist} {
		t.Run(string(egress), func(t *testing.T) {
			v := newRepoVM(t, "app", "lib")
			toml := "network.egress = \"" + string(egress) + "\"\n"
			v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "lim",
				"repos":  []map[string]any{{"repo": "github.com/acme/app", "path": "."}, {"repo": "github.com/acme/lib", "path": "lib"}},
				"recipe": map[string]string{"hutch.toml": toml, "services": "web: true\n", "on-create.sh": "true\n", "verify.sh": "true\n"}}, http.StatusCreated)
			v.call(http.MethodPost, "/v1/environments/lim/secrets/file", map[string]any{"path": ".env", "text": "A=1"}, http.StatusOK)
			t1 := v.snapshot("lim", map[string]any{})
			v.limited("lim-template", egress)

			// The build is open for Hutch's own setup alone.
			for part, want := range map[string]keys.EgressMode{
				"git clone": keys.EgressOpen, string(agents.Tools): keys.EgressOpen,
				excludeSecretsScript: egress, guestproto.ServicesPath: egress, "on-create.sh": egress, "verify.sh": egress,
			} {
				n := 0
				for _, c := range v.ran {
					if strings.Contains(c.argv, part) {
						n++
						if c.egress != want {
							t.Errorf("%.40q ran with egress %q, want %q", part, c.egress, want)
						}
					}
				}
				if n == 0 {
					t.Errorf("%.40q never ran", part)
				}
			}

			heads := map[string]string{"app": v.push("app", "NEW", "x\n"), "lib": v.push("lib", "NEW", "y\n")}
			gitIn(t, v.origin("app"), "tag", "v1", "main")
			opened := len(v.ran)
			check := func(way, id string) {
				t.Helper()
				for name, dir := range map[string]string{"app": v.ws(id), "lib": v.ws(id) + "/lib"} {
					if got := gitIn(t, dir, "rev-parse", "HEAD"); got != heads[name] {
						t.Errorf("%s: %s is at %s, want origin's %s", way, name, got, heads[name])
					}
				}
				if got := gitIn(t, v.ws(id), "tag", "--list"); got != "v1" {
					t.Errorf("%s: tags %q", way, got)
				}
				if got := v.fetched(id); got != "lead" {
					t.Errorf("%s: fetched by %q, want the lead", way, got)
				}
			}
			v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "api", "environment": "lim"}, http.StatusCreated)
			check("POST /v1/boxes", "api")
			if text, failed := v.mcpCall(v.token, "hutch_create_box", map[string]any{"id": "tool", "environment": "lim"}); failed != "" {
				t.Fatalf("hutch_create_box: %s %v", failed, text)
			}
			check("hutch_create_box", "tool")
			// hutch new, hutch run --push and schedules.
			env := v.detail("lim").Environment.ID
			if _, err := v.s.boxFork(t.Context(), mustJSON(api.ForkParams{ID: "cli", Environment: env, Credentials: []string{"*"}}), nil); err != nil {
				t.Fatalf("box.fork: %v", err)
			}
			check("box.fork", "cli")
			// hutch cloud takes over a branch.
			if _, err := v.s.boxFork(t.Context(), mustJSON(api.ForkParams{ID: "cloud", Environment: env, Credentials: []string{"*"}, Branch: "mine", Commit: t1.Commits["."], Delta: &api.Delta{}}), nil); err != nil {
				t.Fatalf("cloud: %v", err)
			}
			if got := gitIn(t, v.ws("cloud"), "rev-parse", "origin/main"); got != heads["app"] || v.fetched("cloud") != "lead" {
				t.Errorf("cloud: origin/main %s, fetched by %q", got, v.fetched("cloud"))
			}
			// --work-from: the source's work, and its other repositories fetched.
			if _, err := v.s.boxFork(t.Context(), mustJSON(api.ForkParams{ID: "moved", FromBox: "api", Credentials: []string{"*"}}), nil); err != nil {
				t.Fatalf("work from a box: %v", err)
			}
			if got := gitIn(t, v.ws("moved")+"/lib", "rev-parse", "HEAD"); got != heads["lib"] || v.fetched("moved") != "lead" {
				t.Errorf("work from a box: lib at %s, fetched by %q", got, v.fetched("moved"))
			}
			// A copy of a box keeps its code and fetches nothing.
			v.call(http.MethodPost, "/v1/boxes/api/fork", map[string]any{"name": "copy", "from": "snapshot"}, http.StatusCreated)
			if got := v.fetched("copy"); got != "" {
				t.Errorf("fork: fetched by %q", got)
			}
			v.limited("moved", egress)
			v.limited("copy", egress)
			// The template box of the newest version.
			if _, err := v.s.store.box("lim-template"); err == nil {
				if err := v.s.removeBox(t.Context(), "lim-template"); err != nil {
					t.Fatal(err)
				}
			}
			v.call(http.MethodPost, "/v1/environments/lim/template-box", map[string]any{}, http.StatusOK)
			check("template box", "lim-template")

			for _, c := range v.ran[opened:] {
				if c.egress == keys.EgressOpen {
					t.Errorf("%s ran %.60q while open", c.box, c.argv)
				}
			}
			// The next build resolves what's newest in the limited template box.
			heads["app"] = v.push("app", "NEWER", "x\n")
			if t2 := v.snapshot("lim", map[string]any{}); t2.Commits["."] != heads["app"] {
				t.Errorf("rebuilt at %v, want %s", t2.Commits, heads["app"])
			}

			// Mirrors go with their environment.
			for _, id := range []string{"api", "tool", "cli", "cloud", "moved", "copy"} {
				if err := v.s.removeBox(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
			mirrors := v.s.mirrorDir(env)
			if _, err := os.Stat(mirrors); err != nil {
				t.Fatal(err)
			}
			v.call(http.MethodDelete, "/v1/environments/lim", nil, http.StatusOK)
			if _, err := os.Stat(mirrors); !os.IsNotExist(err) {
				t.Errorf("mirrors left: %v", err)
			}
		})
	}
}

// A box whose network reaches its repository fetches for itself: an open one,
// an allowlist naming the host, and a blocked one with the GitHub login a
// private repository needs.
func TestBoxesThatReachTheirRepositoryFetchThemselves(t *testing.T) {
	for name, toml := range map[string]string{
		"open":   "",
		"listed": "network.egress = \"allowlist\"\nnetwork.domains = [\"github.com\"]\n",
		"login":  "network.egress = \"deny\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			v := newRepoVM(t, "app")
			if name == "login" {
				v.operator()
				v.proxied = true
			}
			v.call(http.MethodPost, "/v1/environments", map[string]any{"name": name,
				"repos": []map[string]any{{"repo": "github.com/acme/app", "path": "."}}, "recipe": map[string]string{"hutch.toml": toml}}, http.StatusCreated)
			v.snapshot(name, map[string]any{})
			v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "work", "environment": name, "credentials": []string{"*"}}, http.StatusCreated)
			if got := v.fetched("work"); got != "itself" {
				t.Errorf("fetched by %q", got)
			}
		})
	}
}

// A repository the lead can't read without a login fails the create, naming the
// host that's blocked, and leaves no box.
func TestFetchForBoxFailsNamingTheHost(t *testing.T) {
	v := newRepoVM(t, "app")
	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "private",
		"repos": []map[string]any{{"repo": "github.com/acme/app", "path": "."}}, "recipe": map[string]string{"hutch.toml": "network.egress = \"deny\"\n"}}, http.StatusCreated)
	v.snapshot("private", map[string]any{})
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="private"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer private.Close()
	remoteURL = func(string) string { return private.URL + "/acme/app.git" }
	body := v.refused("private", "work")
	for _, want := range []string{"network.egress = deny", "blocks github.com", "without a login"} {
		if !strings.Contains(body, want) {
			t.Errorf("error %s lacks %q", body, want)
		}
	}
}

// A build of a limited environment that stops in Hutch's setup leaves no box,
// and one that stops in the recipe's scripts a limited one, saying that the
// limit may be why.
func TestLimitedBuildThatFailsIsNotLeftOpen(t *testing.T) {
	v := newRepoVM(t)
	for name, repo := range map[string]string{"setup": "github.com/acme/missing", "script": ""} {
		body := map[string]any{"name": name, "recipe": map[string]string{"hutch.toml": "network.egress = \"deny\"\n", "verify.sh": "false\n"}}
		if repo != "" {
			body["repos"] = []map[string]any{{"repo": repo, "path": "."}}
		}
		v.call(http.MethodPost, "/v1/environments", body, http.StatusCreated)
		resp := doHTTPJSON(t, http.MethodPost, v.url+"/v1/environments/"+name+"/template-snapshot", v.token, map[string]any{})
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got := string(raw)
		if name == "script" {
			v.limited(name+"-template", keys.EgressDeny)
		} else if _, err := v.s.store.box(name + "-template"); err == nil {
			t.Error("the half-made template box is still there")
		}
		if said := strings.Contains(got, "network.egress = deny"); said != (name == "script") {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// A version with a limited network keeps its agents: installing others in a
// fork would need the network, with its services running.
func TestLimitedVersionKeepsItsAgents(t *testing.T) {
	v := newRepoVM(t)
	for egress, outdated := range map[keys.EgressMode]bool{keys.EgressDeny: false, keys.EgressAllowlist: false, keys.EgressOpen: true} {
		name := "agents-" + string(egress)
		v.call(http.MethodPost, "/v1/environments", map[string]any{"name": name,
			"recipe": map[string]string{"hutch.toml": "network.egress = \"" + string(egress) + "\"\n"}}, http.StatusCreated)
		version := v.snapshot(name, map[string]any{})
		version.Agents = "others"
		if got := v.s.agentsOutdated(version); got != outdated {
			t.Errorf("%s: outdated %v, want %v", egress, got, outdated)
		}
	}
}
