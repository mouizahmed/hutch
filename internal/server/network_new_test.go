package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/mcpserver"
)

// template gives an environment a version to make boxes from.
func (e *copyEnv) template(t *testing.T, slug, text string, isolated bool) string {
	t.Helper()
	env := e.environment(t, slug, text, isolated)
	box := slug + "-v1"
	githubBox(t, e.s, box, env, api.BoxAsleep)
	if err := e.s.store.setBoxCredentials(box, []string{}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.putMeta(box, boxMeta{environment: env, kind: api.BoxVersion, isolated: isolated}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.addTemplate(api.Template{Environment: env, Version: 1, Box: box, VCPUs: 1, MemMiB: 512, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return env
}

func (e *copyEnv) settings(t *testing.T, user string) {
	t.Helper()
	d, err := e.s.store.config("user")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.s.store.putConfig("user", d.Version, "version = 1\n"+user); err != nil {
		t.Fatal(err)
	}
}

// Every way of making a box of an environment gets the environment's egress,
// domains and granted network.allow, and records them.
func TestEveryNewBoxGetsItsEnvironmentsNetwork(t *testing.T) {
	e := newCopyEnv(t)
	denies := e.template(t, "denies", "network.egress = \"deny\"\nnetwork.allow = [\"10.0.0.5:5432\", \"10.0.0.6:22\"]\n", false)
	lists := e.template(t, "lists", "network.egress = \"allowlist\"\nnetwork.domains = [\"go.dev\"]\n", false)
	isolated := e.template(t, "isolated", "", true)
	e.settings(t, "[grants.\"env_denies\"]\nnetwork.allow = [\"10.0.0.5:5432\"]\n")
	admin := &tokenMCPBackend{s: e.s, tok: &e.admin.Token}
	n := 0
	for env, want := range map[string]string{
		denies:   "deny [] proxy [10.0.0.5:5432]",
		lists:    "allowlist [go.dev] proxy []",
		isolated: "deny [] proxy []",
	} {
		n++
		name := func(way string) string { return way + "-" + string(rune('a'+n)) }
		check := func(way, id string) {
			t.Helper()
			if got := e.policy(id); got != want {
				t.Errorf("%s in %s: %s, want %s", way, env, got, want)
			}
		}
		if code, got := e.post(t, e.writer.Secret, "/v1/boxes", map[string]any{"id": name("v1"), "environment": env, "credentials": []string{}}); code != 201 {
			t.Errorf("POST /v1/boxes in %s: %d %s", env, code, got)
		} else {
			check("POST /v1/boxes", got)
		}
		if _, err := admin.CreateBox(t.Context(), mcpserver.CreateBoxRequest{ID: name("mcp"), Environment: env}); err != nil {
			t.Errorf("hutch_create_box in %s: %v", env, err)
		} else {
			check("hutch_create_box", name("mcp"))
		}
		// hutch new, hutch run --push and hutch cloud.
		if _, err := e.s.boxFork(t.Context(), mustJSON(api.ForkParams{ID: name("cli"), Environment: env}), nil); err != nil {
			t.Errorf("box.fork in %s: %v", env, err)
		} else {
			check("box.fork", name("cli"))
		}
		res := doHTTPJSON(t, http.MethodPost, e.url+"/v1/boxes", e.writer.Secret, map[string]any{"environment": env, "credentials": []string{}, "dry_run": true})
		var plan boxPlanHTTPResponse
		err := json.NewDecoder(res.Body).Decode(&plan)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("dry run in %s: %d %v", env, res.StatusCode, err)
		}
		if got, _, _ := e.s.store.boxNetwork(name("v1")); plan.Egress != got {
			t.Errorf("dry run in %s says %s, the box got %s", env, plan.Egress, got)
		}
	}
}

// A box outside an environment gets the network your settings ask for.
func TestNewBoxGetsYourNetworkSetting(t *testing.T) {
	e := newCopyEnv(t)
	e.settings(t, "network.egress = \"deny\"\n")
	for _, image := range []string{"base", "ubuntu"} {
		code, got := e.post(t, e.writer.Secret, "/v1/boxes", map[string]any{"id": "on-" + image, "image": image})
		if code != 201 {
			t.Fatalf("%s: %d %s", image, code, got)
		}
		if egress, _, _ := e.s.store.boxNetwork(got); egress != keys.EgressDeny {
			t.Errorf("a box from %s: %s", image, egress)
		}
	}
	code, got := e.post(t, e.writer.Secret, "/v1/boxes", map[string]any{"id": "looser", "image": "ubuntu", "egress": "open"})
	if code != 403 {
		t.Fatalf("a writer opening past the setting: %d %s", code, got)
	}
}

// A new box may be asked to be stricter than its environment by anyone, and
// looser only by admin.
func TestNewBoxNetworkRequests(t *testing.T) {
	e := newCopyEnv(t)
	open := e.template(t, "open", "", false)
	denies := e.template(t, "denies", "network.egress = \"deny\"\n", false)
	isolated := e.template(t, "isolated", "", true)
	writer, admin := e.writer.Secret, e.admin.Secret
	for i, tc := range []struct {
		secret, env, egress string
		domains             []string
		code                int
		want                keys.EgressMode
	}{
		{writer, open, "deny", nil, 201, keys.EgressDeny},
		{writer, open, "allowlist", []string{"go.dev"}, 201, keys.EgressAllowlist},
		{writer, denies, "open", nil, 403, ""},
		{writer, denies, "allowlist", []string{"go.dev"}, 403, ""},
		{admin, denies, "open", nil, 201, keys.EgressOpen},
		{writer, isolated, "open", nil, 403, ""},
		{admin, isolated, "open", nil, 201, keys.EgressOpen},
		// Domains that would limit nothing are refused, not dropped.
		{writer, open, "", []string{"go.dev"}, 400, ""},
		{admin, open, "open", []string{"go.dev"}, 400, ""},
	} {
		id := "r" + string(rune('a'+i))
		body := map[string]any{"id": id, "environment": tc.env, "egress": tc.egress, "credentials": []string{}}
		if tc.domains != nil {
			body["domains"] = tc.domains
		}
		code, got := e.post(t, tc.secret, "/v1/boxes", body)
		if code != tc.code {
			t.Errorf("%d: %d %s, want %d", i, code, got, tc.code)
		}
		egress, domains, _ := e.s.store.boxNetwork(id)
		if egress != tc.want || tc.code == 201 && !slices.Equal(domains, tc.domains) {
			t.Errorf("%d: recorded %q %v, want %q %v", i, egress, domains, tc.want, tc.domains)
		}
	}
	// A bad network.allow entry fails the create rather than being dropped.
	bad := e.template(t, "bad", "network.allow = [\"nonsense\"]\n", false)
	e.settings(t, "[grants.\"env_bad\"]\nnetwork.allow = [\"nonsense\"]\n")
	if _, err := e.s.boxFork(context.Background(), mustJSON(api.ForkParams{ID: "bad-1", Environment: bad}), nil); err == nil {
		t.Error("a box was made with a network.allow entry that isn't host:port")
	}
}

// Changing a box's network follows the same rule: a token without admin can't
// make a blocked box and then open it.
func TestNetworkChangeNeedsAdminToLoosen(t *testing.T) {
	e := newCopyEnv(t)
	e.source(t, "denied", "", keys.EgressDeny)
	e.source(t, "listed", "", keys.EgressAllowlist, "npmjs.org", "go.dev")
	writer, admin := e.writer.Secret, e.admin.Secret
	for i, tc := range []struct {
		secret, box, body string
		code              int
		want              string
	}{
		{writer, "denied", `{"egress":"open"}`, 403, "deny []"},
		{writer, "denied", `{"egress":"allowlist","domains":["go.dev"]}`, 403, "deny []"},
		{writer, "denied", `{"inbound":"locked"}`, 200, "deny []"},
		{writer, "listed", `{"domains":["go.dev","example.com"]}`, 403, "allowlist [npmjs.org go.dev]"},
		{writer, "listed", `{"domains":["go.dev"]}`, 200, "allowlist [go.dev]"},
		{writer, "listed", `{"egress":"deny"}`, 200, "deny []"},
		{admin, "listed", `{"egress":"open"}`, 200, "open []"},
	} {
		res := doHTTPJSON(t, http.MethodPatch, e.url+"/v1/boxes/"+tc.box+"/network", tc.secret, json.RawMessage(tc.body))
		res.Body.Close()
		egress, domains, _ := e.s.store.boxNetwork(tc.box)
		if got := fmt.Sprintf("%s %v", egress, domains); res.StatusCode != tc.code || got != tc.want {
			t.Errorf("%d: %s %s = %d, now %s; want %d, %s", i, tc.box, tc.body, res.StatusCode, got, tc.code, tc.want)
		}
	}
}

// A box's network is shown as its own where it isn't what a new box like it
// would get, an isolated environment's opened box included.
func TestNetworkSource(t *testing.T) {
	e := newCopyEnv(t)
	isolated := e.template(t, "isolated", "", true)
	for i, tc := range []struct{ egress, want string }{{"", "default"}, {"open", "box"}} {
		id := "s" + string(rune('a'+i))
		if code, got := e.post(t, e.admin.Secret, "/v1/boxes", map[string]any{"id": id, "environment": isolated, "egress": tc.egress}); code != 201 {
			t.Fatalf("%d %s", code, got)
		}
		res := doHTTPJSON(t, http.MethodGet, e.url+"/v1/boxes/"+id+"/network", e.admin.Secret, nil)
		var n networkHTTPResponse
		err := json.NewDecoder(res.Body).Decode(&n)
		res.Body.Close()
		if err != nil || n.Source["egress"] != tc.want {
			t.Errorf("asked %q: %+v %v, want source %s", tc.egress, n, err, tc.want)
		}
	}
}

// A copy keeps only the network.allow entries its environment and your grants
// still give a new box, and never gains one its source hadn't.
func TestCopyKeepsOnlyAllowedTargets(t *testing.T) {
	e := newCopyEnv(t)
	env := e.environment(t, "app", "network.allow = [\"10.0.0.5:5432\", \"10.0.0.6:22\", \"10.0.0.7:80\"]\n", false)
	// The grant for 10.0.0.6 is gone since the source was made.
	e.settings(t, "[grants.\"env_app\"]\nnetwork.allow = [\"10.0.0.5:5432\", \"10.0.0.7:80\"]\n")
	e.source(t, "src", env, keys.EgressDeny)
	if err := e.s.store.setBoxAllow("src", []string{"10.0.0.5:5432", "10.0.0.6:22"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.boxFork(t.Context(), mustJSON(api.ForkParams{ID: "copy", Source: "src"}), nil); err != nil {
		t.Fatal(err)
	}
	if got := e.s.store.boxAllow("copy"); !slices.Equal(got, []string{"10.0.0.5:5432"}) {
		t.Fatalf("copy allows %q", got)
	}
}

// setBoxAllow changes a test box's recorded network.allow.
func (s *store) setBoxAllow(id string, allow []string) error {
	egress, domains, inbound := s.boxNetwork(id)
	return s.recordBoxNetwork(id, egress, domains, allow, inbound)
}

// logins_hosts is what the box's own logins reach, as its keys proxy has them.
func TestNetworkLoginHosts(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "none", []string{}...)
	m.box(t, "one", "work:codex")
	m.box(t, "other", "personal:*")
	m.s.pushKeys(t.Context(), nil)
	hosts := func(id string) []string {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/boxes/"+id+"/network", nil)
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		m.s.httpBoxNetworkGet(rec, req, nil)
		var n networkHTTPResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil || rec.Code != http.StatusOK || n.LoginsHosts == nil {
			t.Fatalf("%s: %d %s", id, rec.Code, rec.Body)
		}
		return n.LoginsHosts
	}
	if got := hosts("none"); len(got) != 0 {
		t.Errorf("a box with no logins: %q", got)
	}
	if got := hosts("one"); !slices.Contains(got, "chatgpt.com") || slices.Contains(got, "anthropic.com") {
		t.Errorf("a box with the Codex login: %q", got)
	}
	if got := hosts("other"); !slices.Contains(got, "anthropic.com") || slices.Contains(got, "chatgpt.com") {
		t.Errorf("a box of another profile, with Claude's login only: %q", got)
	}
}
