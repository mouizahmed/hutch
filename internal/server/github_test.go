package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const (
	aliceToken = "gho_realalicetoken1234567890abcdef"
	bobToken   = "gho_realbobtoken1234567890abcdef"
)

// fakeGitHub answers as GitHub does for alice and bob. access is what each can
// do with a repository ("push" or "pull"); one that isn't there is a 404.
type fakeGitHub struct {
	mu     sync.Mutex
	users  map[string]string            // token → its GET /user answer
	access map[string]map[string]string // owner/name → token → access
	asked  []string                     // "token path", in order
	// recipes is the names in .hutch/, by owner/name@ref ("" for the default branch).
	recipes map[string][]string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{
		users: map[string]string{
			aliceToken: `{"id":11,"login":"alice","name":"Alice A"}`,
			bobToken:   `{"id":22,"login":"Bob-Work","name":""}`,
		},
		access: map[string]map[string]string{},
	}
	srv := httptest.NewServer(g)
	old := githubAPIBase
	githubAPIBase = srv.URL
	t.Cleanup(func() { srv.Close(); githubAPIBase = old })
	return g
}

func (g *fakeGitHub) allow(repo, token, access string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.access[repo] == nil {
		g.access[repo] = map[string]string{}
	}
	g.access[repo][token] = access
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked = append(g.asked, token+" "+r.URL.Path)
	user, known := g.users[token]
	if !known {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("X-OAuth-Scopes", "gist, repo")
	if r.URL.Path == "/user" {
		_, _ = io.WriteString(w, user)
		return
	}
	if r.URL.Path == "/user/repos" {
		repos := []string{}
		for repo, by := range g.access {
			if by[token] != "" {
				owner, name, _ := strings.Cut(repo, "/")
				repos = append(repos, fmt.Sprintf(`{"id":7,"full_name":%q,"name":%q,"private":true,"pushed_at":"2026-01-01T00:00:00Z","owner":{"login":%q}}`, repo, name, owner))
			}
		}
		slices.Sort(repos)
		_, _ = io.WriteString(w, "["+strings.Join(repos, ",")+"]")
		return
	}
	repo, rest := strings.TrimPrefix(r.URL.Path, "/repos/"), ""
	if parts := strings.SplitN(repo, "/", 3); len(parts) == 3 {
		repo, rest = parts[0]+"/"+parts[1], parts[2]
	}
	access := g.access[repo][token]
	if access != "" && rest == "commits/dev/x" {
		_, _ = io.WriteString(w, `{"sha":"abc"}`)
		return
	}
	if names, ok := g.recipes[repo+"@"+r.URL.Query().Get("ref")]; access != "" && rest == "contents/.hutch" && ok {
		entries := []string{}
		for _, n := range names {
			entries = append(entries, fmt.Sprintf(`{"name":%q,"type":"file"}`, n))
		}
		_, _ = io.WriteString(w, "["+strings.Join(entries, ",")+"]")
		return
	}
	if access == "" || rest != "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	fmt.Fprintf(w, `{"private":true,"permissions":{"push":%v,"pull":true}}`, access == "push")
}

func signIn(t *testing.T, s *Server, token string) api.GitHubSignIn {
	t.Helper()
	in, err := s.addGitHubAccount(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// boxHomes runs what hutchd runs in a box as its user in a directory of its
// own on this computer, so a test sees what's left in a box.
type boxHomes struct {
	t    *testing.T
	root string
	bin  string
}

func newBoxHomes(t *testing.T) *boxHomes {
	t.Helper()
	h := &boxHomes{t: t, root: t.TempDir(), bin: t.TempDir()}
	// Without gh, as some images are, and whatever this computer has.
	for _, tool := range []string{"sh", "git", "grep", "mkdir", "mv", "rm", "sed", "head", "cat"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("no %s here", tool)
		}
		if err := os.Symlink(p, filepath.Join(h.bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func (h *boxHomes) home(box string) string {
	dir := filepath.Join(h.root, box)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Error(err)
	}
	return dir
}

func (h *boxHomes) run(box string, argv ...string) (string, error) {
	cmd := exec.Command(filepath.Join(h.bin, argv[0]), argv[1:]...)
	cmd.Dir, cmd.Env = h.home(box), []string{"HOME=" + h.home(box), "PATH=" + h.bin, "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (h *boxHomes) hosts(box string) string {
	data, _ := os.ReadFile(filepath.Join(h.home(box), ".config/gh/hosts.yml"))
	return string(data)
}

// identity is who the box commits as.
func (h *boxHomes) identity(box string) string {
	name, _ := h.run(box, "git", "config", "--global", "user.name")
	email, _ := h.run(box, "git", "config", "--global", "user.email")
	return name + " <" + email + ">"
}

// exec is a worker's box.exec: the GitHub script runs for real, the rest succeed.
func (h *boxHomes) exec(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ExecParams
	_ = json.Unmarshal(raw, &p)
	if len(p.Argv) > 2 && p.Argv[2] == githubScript {
		if out, err := h.run(p.ID, p.Argv...); err != nil {
			h.t.Errorf("github script in %s: %v: %s", p.ID, err, out)
			return rpc.ExitCode(1), nil
		}
	}
	return rpc.ExitCode(0), nil
}

func githubServer(t *testing.T) (*Server, *fakeGitHub, *boxHomes) {
	t.Helper()
	s, g, h := newTestServer(t), newFakeGitHub(t), newBoxHomes(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxExec:         h.exec,
	}, nil)
	return s, g, h
}

func githubBox(t *testing.T, s *Server, id, environment string, state api.BoxState, creds ...string) {
	t.Helper()
	if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: state, VCPUs: 1, MemMiB: 1024, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta(id, boxMeta{environment: environment}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials(id, creds); err != nil {
		t.Fatal(err)
	}
}

// swapped is a placeholder as the keys proxy sends it on from box: the real
// value, or the placeholder itself when box isn't granted its login.
func swapped(t *testing.T, s *Server, box, placeholder string) string {
	t.Helper()
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	table, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range table.Logins {
		if !keys.Granted(table.Grants[box], l.Adapter) {
			continue
		}
		for _, sec := range l.Secrets {
			if slices.Contains(sec.Placeholders, placeholder) {
				return sec.Real
			}
		}
	}
	return placeholder
}

func placeholderOf(t *testing.T, s *Server, login string) string {
	t.Helper()
	c, err := s.githubAccounts()
	if err != nil {
		t.Fatal(err)
	}
	return c.find(login).Secret.Placeholders[0]
}

func TestGitHubAccounts(t *testing.T) {
	s := newTestServer(t)
	newFakeGitHub(t)
	ctx := t.Context()
	if _, err := s.putUserLayer(ctx, api.UserPutConfigParams{Layer: api.UserLayer{GitName: "Global Me", GitEmail: "me@home.example"}}); err != nil {
		t.Fatal(err)
	}
	// The main account commits as the global identity, others as GitHub knows them.
	if a := signIn(t, s, aliceToken); a.Login != "alice" || !a.Main || a.GitName != "Global Me" || a.GitEmail != "me@home.example" {
		t.Fatalf("first account = %+v", a)
	}
	if b := signIn(t, s, bobToken); b.Login != "Bob-Work" || b.Main || b.GitName != "Bob-Work" || b.GitEmail != "22+Bob-Work@users.noreply.github.com" {
		t.Fatalf("second account = %+v", b)
	}
	if _, err := s.addGitHubAccount(ctx, "gho_unknowntoken1234567890"); rpc.KindOf(err) != rpc.Invalid {
		t.Fatalf("a rejected token = %v", err)
	}
	if _, err := s.githubUpdate(ctx, api.GitHubParams{Login: "bob-work", GitName: ptr("Bob B"), GitEmail: ptr("bob@work.example")}, nil); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]api.GitHubParams{
		"email without an @": {Login: "alice", GitEmail: ptr("me")},
		"two-line name":      {Login: "alice", GitName: ptr("a\nb")},
		"empty name":         {Login: "alice", GitName: ptr(" ")},
		"missing profile":    {Login: "alice", Profile: ptr("nope")},
		"missing account":    {Login: "carol", GitName: ptr("C")},
	} {
		if _, err := s.githubUpdate(ctx, p, nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}

	// Signing in again replaces the login only: boxes' placeholder stands for it.
	before := placeholderOf(t, s, "Bob-Work")
	g := newFakeGitHub(t)
	g.users["gho_realbobsecondtoken1234567890"] = `{"id":22,"login":"bob-work","name":"Other"}`
	if b := signIn(t, s, "gho_realbobsecondtoken1234567890"); b.Login != "Bob-Work" || b.GitName != "Bob B" || b.GitEmail != "bob@work.example" {
		t.Fatalf("signed in again = %+v", b)
	}
	c, _ := s.githubAccounts()
	if len(c.Accounts) != 2 || c.find("Bob-Work").Secret.Real != "gho_realbobsecondtoken1234567890" || placeholderOf(t, s, "Bob-Work") != before {
		t.Fatalf("accounts after signing in again = %+v", c)
	}

	if _, err := s.githubRm(ctx, api.GitHubParams{Login: "alice"}, nil); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("removing the main account = %v", err)
	}
	if res, err := s.githubMain(ctx, api.GitHubParams{Login: "BOB-WORK"}, nil); err != nil || res.(api.GitHubAccounts).Main != "Bob-Work" {
		t.Fatalf("main = %+v, %v", res, err)
	}

	// An account an environment uses stays, and the error names the environment.
	if _, err := s.store.addTestEnvironment("github.com/acme/app", "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.setEnvironmentGitHub(ctx, "github.com/acme/app", "nope"); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("a missing account = %v", err)
	}
	g.allow("acme/app", aliceToken, "push")
	if p, err := s.setEnvironmentGitHub(ctx, "github.com/acme/app", "ALICE"); err != nil || p.GitHub != "alice" {
		t.Fatalf("environment = %+v, %v", p, err)
	}
	if _, err := s.githubRm(ctx, api.GitHubParams{Login: "alice"}, nil); rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "used by app;") {
		t.Fatalf("removing an account in use = %v", err)
	}
	if _, err := s.setEnvironmentGitHub(ctx, "github.com/acme/app", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.githubRm(ctx, api.GitHubParams{Login: "alice"}, nil); err != nil {
		t.Fatal(err)
	}
	if list, err := s.listGitHub(); err != nil || len(list.Accounts) != 1 || !list.Accounts[0].Main {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

// An account's default profile moves with a rename, in the same write, and
// keeps the profile from being deleted.
func TestGitHubAccountProfile(t *testing.T) {
	s := newTestServer(t)
	newFakeGitHub(t)
	ctx := t.Context()
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	signIn(t, s, aliceToken)
	if _, err := s.githubUpdate(ctx, api.GitHubParams{Login: "alice", Profile: ptr("work")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.removeProfile(ctx, "work"); rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "GitHub account alice") {
		t.Fatalf("deleting the account's profile = %v", err)
	}
	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "work", Rename: "job"}); err != nil {
		t.Fatal(err)
	}
	c, _ := s.githubAccounts()
	if a := c.find("alice"); a.Profile != "job" || a.Secret.Real != aliceToken {
		t.Fatalf("account after the rename = %+v", a)
	}
}

// A box gets its environment's account, or the main one without an environment, and
// never a credential profile's or another account's.
func TestGitHubGrants(t *testing.T) {
	s, _, _ := githubServer(t)
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	for id, login := range map[string]string{"acme/a": "alice", "acme/b": "Bob-Work", "acme/none": ""} {
		if _, err := s.store.addTestEnvironment("github.com/"+id, slugFor(id)); err != nil {
			t.Fatal(err)
		}
		if err := s.store.setEnvironmentGitHub("github.com/"+id, login); err != nil {
			t.Fatal(err)
		}
	}
	githubBox(t, s, "a", "github.com/acme/a", api.BoxAsleep, "default:*")
	githubBox(t, s, "b", "github.com/acme/b", api.BoxAsleep, "default:gh")
	githubBox(t, s, "main", "", api.BoxAsleep, "default:*")
	githubBox(t, s, "unlinked", "github.com/acme/none", api.BoxAsleep, "default:*")
	githubBox(t, s, "claude-only", "github.com/acme/b", api.BoxAsleep, "default:claude")
	githubBox(t, s, "no-logins", "github.com/acme/b", api.BoxAsleep)
	alice, bob := placeholderOf(t, s, "alice"), placeholderOf(t, s, "Bob-Work")
	list, err := s.boxList(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range list.([]api.Box) {
		want := map[string]string{"a": "alice", "b": "Bob-Work", "main": "alice"}[b.ID]
		if b.GitHub != want || s.enrichBox(b).GitHub != want {
			t.Errorf("%s reports the account %q, want %q", b.ID, b.GitHub, want)
		}
		for login, ph := range map[string]string{"alice": alice, "Bob-Work": bob} {
			got := swapped(t, s, b.ID, ph)
			if login == want && (got == ph || !strings.HasPrefix(got, "gho_real")) {
				t.Errorf("%s's own placeholder isn't swapped", b.ID)
			}
			if login != want && got != ph {
				t.Errorf("%s's placeholder is swapped for %s", login, b.ID)
			}
		}
	}
	// Nor can a box ask for an account by its grant.
	for _, profile := range []string{"", "default"} {
		got, err := s.grantsFor(t.Context(), []string{"github/Bob-Work:gh"}, profile, "", "github.com/acme/a")
		if profile == "" && err == nil || slices.Contains(got, "github/Bob-Work:gh") {
			t.Errorf("asking for bob's account with profile %q = %v, %v", profile, got, err)
		}
	}
	// Nothing about an account goes in a box's environment.
	if env := boxEnv(t, s, "default:*"); len(env) != 0 {
		t.Fatalf("env = %v", env)
	}
	// A worker gets only the logins its boxes use, never the CA's key.
	s.keysMu.Lock()
	table, err := s.keysTable()
	s.keysMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	part := workerTable(table, []api.Box{{ID: "b", Worker: "w1"}}, &workerConn{id: "w1"})
	if len(part.Logins) != 1 || part.Logins[0].Name != "github/Bob-Work" {
		t.Fatalf("worker with only b gets %+v", part.Logins)
	}
}

// Changing an environment's account switches its running boxes at once and sleeping
// ones when they wake, and leaves nothing of the first one.
func TestGitHubAccountChangeReachesBoxes(t *testing.T) {
	s, g, h := githubServer(t)
	g.allow("acme/app", aliceToken, "push")
	g.allow("acme/app", bobToken, "push")
	ctx := t.Context()
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	const environment = "github.com/acme/app"
	if _, err := s.store.addTestEnvironment(environment, "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.setEnvironmentGitHub(ctx, environment, "alice"); err != nil {
		t.Fatal(err)
	}
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	for id, p := range map[string]string{"run": environment, "nap": environment, "other": ""} {
		githubBox(t, s, id, p, api.BoxRunning, "default:*")
		if err := s.applyUserLayer(ctx, w, id, []string{"default:*"}); err != nil {
			t.Fatal(err)
		}
		if got := h.hosts(id); !strings.Contains(got, "user: alice") || !strings.Contains(got, placeholderOf(t, s, "alice")) || strings.Contains(got, "real") {
			t.Fatalf("%s's hosts.yml = %s", id, got)
		}
		if got := h.identity(id); got != "Alice A <11+alice@users.noreply.github.com>" {
			t.Fatalf("%s commits as %s", id, got)
		}
		if got, _ := h.run(id, "git", "config", "--global", "credential.https://github.com.helper"); !strings.Contains(got, "hosts.yml") {
			t.Fatalf("%s's git helper = %q", id, got)
		}
	}
	// A name set by hand stays over a sleep, while the account is the same.
	githubBox(t, s, "nap", environment, api.BoxAsleep, "default:*")
	if _, err := h.run("nap", "git", "config", "--global", "user.name", "By Hand"); err != nil {
		t.Fatal(err)
	}
	s.refreshCredentials(ctx, w, "nap")
	if got := h.identity("nap"); got != "By Hand <11+alice@users.noreply.github.com>" {
		t.Fatalf("after a sleep nap commits as %s", got)
	}

	if p, err := s.setEnvironmentGitHub(ctx, environment, "bob-work"); err != nil || p.GitHub != "Bob-Work" {
		t.Fatalf("environment = %+v, %v", p, err)
	}
	isBob := func(id string) {
		t.Helper()
		all, _ := os.ReadFile(filepath.Join(h.home(id), ".gitconfig"))
		if got := h.hosts(id) + string(all); !strings.Contains(got, "user: Bob-Work") || strings.Contains(strings.ToLower(got), "alice") || strings.Contains(got, "By Hand") || strings.Contains(got, placeholderOf(t, s, "alice")) {
			t.Fatalf("%s after the change:\n%s", id, got)
		}
		if got := h.identity(id); got != "Bob-Work <22+Bob-Work@users.noreply.github.com>" {
			t.Fatalf("%s commits as %s", id, got)
		}
	}
	isBob("run")
	if got := h.hosts("nap"); !strings.Contains(got, "alice") {
		t.Fatalf("a sleeping box was written to: %s", got)
	}
	if got := h.hosts("other"); !strings.Contains(got, "alice") {
		t.Fatalf("a box outside the environment changed: %s", got)
	}
	if got := swapped(t, s, "run", placeholderOf(t, s, "alice")); strings.Contains(got, "real") {
		t.Fatal("the first account still works in the box")
	}
	githubBox(t, s, "nap", environment, api.BoxRunning, "default:*")
	s.refreshCredentials(ctx, w, "nap")
	isBob("nap")

	// With no account, the box has no login, and nobody's name.
	if _, err := s.setEnvironmentGitHub(ctx, environment, ""); err != nil {
		t.Fatal(err)
	}
	if got := h.hosts("run") + h.identity("run"); got != " <>" {
		t.Fatalf("after clearing the account: %q", got)
	}
	// A login made by hand in a box without an account stays.
	if err := os.WriteFile(filepath.Join(h.home("run"), ".config/gh/hosts.yml"), []byte("github.com:\n    oauth_token: gho_byhand\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.refreshCredentials(ctx, w, "run")
	if got := h.hosts("run"); !strings.Contains(got, "gho_byhand") {
		t.Fatalf("a login made by hand was removed: %q", got)
	}

	// A new main account reaches boxes without an environment.
	if _, err := s.githubMain(ctx, api.GitHubParams{Login: "Bob-Work"}, nil); err != nil {
		t.Fatal(err)
	}
	isBob("other")
	// So does an edited name.
	if _, err := s.githubUpdate(ctx, api.GitHubParams{Login: "Bob-Work", GitName: ptr("Bob B")}, nil); err != nil {
		t.Fatal(err)
	}
	if got := h.identity("other"); !strings.HasPrefix(got, "Bob B <") {
		t.Fatalf("after an edit it commits as %s", got)
	}
}

// A running box whose machine is away for the change gets it when the machine
// is back.
func TestGitHubChangeWhileMachineAway(t *testing.T) {
	s, _, h := githubServer(t)
	signIn(t, s, aliceToken)
	githubBox(t, s, "b", "", api.BoxRunning, "default:*")
	s.mu.Lock()
	w := s.workers["w1"]
	delete(s.workers, "w1")
	s.mu.Unlock()
	signIn(t, s, bobToken)
	if _, err := s.githubMain(t.Context(), api.GitHubParams{Login: "Bob-Work"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, missed := s.githubMissed.Load("b"); !missed || h.hosts("b") != "" {
		t.Fatalf("missed = %v, hosts.yml = %q", missed, h.hosts("b"))
	}
	s.mu.Lock()
	s.workers["w1"] = w
	s.mu.Unlock()
	s.pushMissedGitHub(t.Context(), "w1")
	if _, missed := s.githubMissed.Load("b"); missed || !strings.Contains(h.hosts("b"), "user: Bob-Work") {
		t.Fatalf("missed = %v, hosts.yml = %q", missed, h.hosts("b"))
	}
}

// A new environment is linked to an account that can push, the main one first, and
// says which; signing in links the environments that have none.
func TestGitHubLinksEnvironments(t *testing.T) {
	s := newTestServer(t)
	g := newFakeGitHub(t)
	ctx := t.Context()
	add := func(repo, account string) api.Environment {
		t.Helper()
		p, err := s.initEnvironment(ctx, api.EnvironmentParams{Environment: "github.com/" + repo, GitHub: account})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, repo := range []string{"acme/old", "acme/older", "acme/both"} {
		g.allow(repo, aliceToken, "push")
	}
	g.allow("acme/older", aliceToken, "pull")
	if p := add("acme/old", ""); p.GitHub != "" || !strings.Contains(p.GitHubNote, "hutch login gh") {
		t.Fatalf("with no account signed in = %+v", p)
	}
	add("acme/older", "")
	if _, err := s.store.addTestEnvironment("gitlab.com/acme/old", "lab"); err != nil {
		t.Fatal(err)
	}
	if in := signIn(t, s, aliceToken); !slices.Equal(in.Linked, []string{"old"}) {
		t.Fatalf("alice's sign-in linked %v", in.Linked)
	}
	g.allow("acme/both", bobToken, "push")
	g.allow("acme/bobs", bobToken, "push")
	g.allow("acme/bobs", aliceToken, "pull")
	g.allow("acme/old", bobToken, "push")
	g.allow("acme/older", bobToken, "push")
	if in := signIn(t, s, bobToken); !slices.Equal(in.Linked, []string{"older"}) {
		t.Fatalf("bob's sign-in linked %v; acme/old is alice's", in.Linked)
	}
	for repo, want := range map[string]string{"acme/both": "alice", "acme/bobs": "Bob-Work", "acme/nobodys": ""} {
		p := add(repo, "")
		if p.GitHub != want || (want != "" && !strings.Contains(p.GitHubNote, want)) || (want == "" && !strings.Contains(p.GitHubNote, "no signed-in GitHub account")) {
			t.Errorf("%s = %+v, want %q", repo, p, want)
		}
	}
	// The one asked for wins, and adding an environment again changes nothing.
	g.allow("acme/picked", aliceToken, "push")
	g.allow("acme/picked", bobToken, "pull")
	if p := add("acme/picked", "bob-work"); p.GitHub != "Bob-Work" || p.GitHubNote != "" {
		t.Fatalf("picked = %+v", p)
	}
	if p := add("acme/picked", ""); p.GitHub != "Bob-Work" {
		t.Fatalf("added again = %+v", p)
	}
	if _, err := s.setEnvironmentGitHub(ctx, add("acme/both", "").ID, ""); err != nil {
		t.Fatal(err)
	}
	if p := add("acme/both", ""); p.GitHub != "" {
		t.Fatalf("an unlinked environment was linked again by adding it: %+v", p)
	}
	// Another profile leaves the account alone.
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	if p, err := s.setEnvironmentProfile(add("acme/picked", "").ID, "work"); err != nil || p.GitHub != "Bob-Work" || p.ProfileFrom != api.ProfileFromEnvironment {
		t.Fatalf("on work = %+v, %v", p, err)
	}
}

func TestGitHubRepoAccess(t *testing.T) {
	var scopes, body string
	status := http.StatusOK
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if scopes != "" {
			w.Header().Set("X-OAuth-Scopes", scopes)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer gh.Close()
	old := githubAPIBase
	githubAPIBase = gh.URL
	t.Cleanup(func() { githubAPIBase = old })
	const canPush, canPull = `"permissions":{"push":true,"pull":true}`, `"permissions":{"push":false,"pull":true}`
	for _, c := range []struct {
		name, scopes, body string
		status             int
		want               repoAccess
	}{
		{"push", "gist, repo", `{"private":true,` + canPush + `}`, 200, accessPush},
		{"push, scopes not listed", "", `{"private":true,` + canPush + `}`, 200, accessPush},
		{"read", "repo", `{"private":false,` + canPull + `}`, 200, accessRead},
		{"no scope to push", "read:org", `{"private":false,` + canPush + `}`, 200, accessRead},
		{"public scope, public", "public_repo", `{"private":false,` + canPush + `}`, 200, accessPush},
		{"public scope, private", "public_repo", `{"private":true,` + canPush + `}`, 200, accessRead},
		{"can't see it", "repo", `{"message":"Not Found"}`, 404, accessNone},
		{"rejected", "", `{"message":"Bad credentials"}`, 401, ""},
		{"rate limited", "", `{}`, 403, ""},
	} {
		scopes, body, status = c.scopes, c.body, c.status
		got, err := githubRepoAccess(t.Context(), aliceToken, "acme/app")
		if got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%s = %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	if _, err := githubRepoAccess(t.Context(), aliceToken, "acme/app/extra"); err == nil {
		t.Error("acme/app/extra isn't a repository")
	}
}

// A build of an environment whose account can't see its private repository fails,
// and only that account's login was sent.
func TestCloneUsesOnlyTheEnvironmentsAccount(t *testing.T) {
	s, g, h := newTestServer(t), newFakeGitHub(t), newBoxHomes(t)
	g.allow("acme/secret", aliceToken, "push")
	var sent []string
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.ImageBuild: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return api.Image{Name: "img", Sources: []string{"base"}}, nil
		},
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxExec: func(ctx context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			_ = json.Unmarshal(raw, &p)
			if len(p.Argv) < 2 || p.Argv[0] != "git" || p.Argv[1] != "clone" {
				return h.exec(ctx, raw, out)
			}
			// As git does: the login in the box, through the keys proxy.
			_, ph, _ := strings.Cut(h.hosts(p.ID), "oauth_token: ")
			ph, _, _ = strings.Cut(ph, "\n")
			token := swapped(t, s, p.ID, ph)
			sent = append(sent, token)
			if a, _ := githubRepoAccess(ctx, token, "acme/secret"); a == accessNone || a == "" {
				_, stderr := out.Writers()
				fmt.Fprintln(stderr, "remote: Repository not found.")
				return rpc.ExitCode(128), nil
			}
			return rpc.ExitCode(0), nil
		},
	}, nil)
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	// Bob could see it when it was added, and no longer can.
	g.allow("acme/secret", bobToken, "pull")
	environment, err := s.initEnvironment(t.Context(), api.EnvironmentParams{Environment: "github.com/acme/secret", GitHub: "Bob-Work"})
	if err != nil {
		t.Fatal(err)
	}
	g.allow("acme/secret", bobToken, "")
	clone := func(id string) error {
		_, _, err := s.bootTemplateBuild(t.Context(), environment, api.TemplateParams{Environment: environment.ID, CloneURL: "https://github.com/acme/secret.git", VCPUs: 1, MemMiB: 1024, Credentials: []string{"*"}, Commits: map[string]string{api.RootPath: "abc"}, BuildTimeout: time.Minute, QuietTimeout: time.Minute}, id, io.Discard, io.Discard, true)
		return err
	}
	if err := clone("as-bob"); err == nil || !strings.Contains(err.Error(), "the environment's GitHub account is Bob-Work") {
		t.Fatalf("clone as bob = %v", err)
	}
	if !slices.Equal(sent, []string{bobToken}) {
		t.Fatalf("the clone sent %v, want bob's login only", sent)
	}
	if _, err := s.setEnvironmentGitHub(t.Context(), environment.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := clone("as-alice"); err != nil {
		t.Fatalf("clone as alice = %v", err)
	}
}

// The whole order, for everything that says which profile a box takes.
func TestBoxProfileOrder(t *testing.T) {
	s := profileEnvironment(t)
	g := newFakeGitHub(t)
	ctx := t.Context()
	const environment = "github.com/me/app"
	g.allow("me/app", bobToken, "pull")
	for _, p := range []string{"fork", "account", "main"} {
		if _, err := s.createProfile(ctx, api.ProfileParams{Name: p}); err != nil {
			t.Fatal(err)
		}
	}
	// A plan needs a machine with room, and a template with a size.
	if _, err := s.store.db.Exec(`UPDATE templates SET vcpus = 1, mem_mib = 1024`); err != nil {
		t.Fatal(err)
	}
	if err := s.store.workerSeen("w1", api.Worker{CPUs: 8, MemMiB: 16384}); err != nil {
		t.Fatal(err)
	}
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	if _, err := s.setEnvironmentGitHub(ctx, environment, "Bob-Work"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"src", "bare-src"} {
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxRunning, Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(id, boxMeta{environment: environment}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.setBoxCredentials("src", []string{"fork:*"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("bare-src", []string{}); err != nil {
		t.Fatal(err)
	}
	account := func(login, profile string) {
		t.Helper()
		if _, err := s.githubUpdate(ctx, api.GitHubParams{Login: login, Profile: &profile}, nil); err != nil {
			t.Fatal(err)
		}
	}
	own := func(profile string) {
		t.Helper()
		if _, err := s.setEnvironmentProfile(environment, profile); err != nil {
			t.Fatal(err)
		}
	}
	admin := &api.APIToken{Scopes: []string{"admin"}}
	check := func(step string, req createBoxHTTPRequest, want string) {
		t.Helper()
		source := req.From
		if source == "" {
			source = req.FromBox
		}
		if got, err := s.grantsFor(t.Context(), []string{"*"}, req.Profile, source, req.Environment); err != nil || !slices.Equal(got, []string{want + ":*"}) {
			t.Errorf("%s: the box gets %v, %v; want %s", step, got, err, want)
		}
		if got := s.requestProfile(req); got != want {
			t.Errorf("%s: its thread is checked in %q, want %s", step, got, want)
		}
		if req.Environment == "" || req.From != "" {
			return
		}
		if plan, _, err := s.planBoxFromReq(ctx, admin, req); err != nil || plan.Profile != want || plan.GitHub != "Bob-Work" {
			t.Errorf("%s: /v1's dry run says %q, %q, %v; want %s", step, plan.Profile, plan.GitHub, err, want)
		}
		raw, _ := json.Marshal(api.ForkParams{Environment: req.Environment, Profile: req.Profile, Credentials: []string{"*"}})
		if plan, err := s.boxPlan(ctx, raw, nil); err != nil || plan.(api.Plan).Profile != want {
			t.Errorf("%s: the CLI's dry run says %+v, %v; want %s", step, plan, err, want)
		}
	}
	says := func(profile string, from api.ProfileSource) {
		t.Helper()
		if p, err := s.environment(environment); err != nil || p.BoxProfile != profile || p.ProfileFrom != from {
			t.Errorf("environment says %q from %q, %v; want %q from %q", p.BoxProfile, p.ProfileFrom, err, profile, from)
		}
	}
	inEnvironment := createBoxHTTPRequest{Environment: environment}

	check("nothing set", inEnvironment, "default")
	says("default", api.ProfileFromDefault)
	account("alice", "main")
	check("only the main account's", inEnvironment, "default")
	check("no environment", createBoxHTTPRequest{Image: "base"}, "main")
	account("Bob-Work", "account")
	check("the account's", inEnvironment, "account")
	says("account", api.ProfileFromGitHub)
	own("work")
	check("the environment's", inEnvironment, "work")
	says("work", api.ProfileFromEnvironment)
	check("the fork source's", createBoxHTTPRequest{From: "src", Environment: environment}, "fork")
	check("a source without logins", createBoxHTTPRequest{From: "bare-src"}, "work")
	check("the one asked for", createBoxHTTPRequest{From: "src", Environment: environment, Profile: "ci"}, "ci")
	check("the one asked for, no source", createBoxHTTPRequest{Environment: environment, Profile: "ci"}, "ci")
	own("")
	check("cleared", inEnvironment, "account")
	if err := s.store.setEnvironmentGitHub(environment, ""); err != nil {
		t.Fatal(err)
	}
	says("default", api.ProfileFromDefault)
}

// Over /v1: accounts, the one repository list, adding an environment, and who may.
func TestHTTPGitHub(t *testing.T) {
	s := newTestServer(t)
	g := newFakeGitHub(t)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := s.createToken(api.TokenCreateParams{Name: "r", Scopes: []string{"boxes:read", "boxes:write", "logins"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	var said strings.Builder
	do := func(secret, method, path string, body, v any) int {
		t.Helper()
		resp := doHTTPJSON(t, method, ts.URL+path, secret, body)
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		said.Write(data)
		if v != nil {
			if err := json.Unmarshal(data, v); err != nil {
				t.Fatalf("%s %s = %d %s", method, path, resp.StatusCode, data)
			}
		}
		return resp.StatusCode
	}
	g.allow("acme/a", aliceToken, "push")
	g.allow("acme/shared", aliceToken, "pull")
	g.allow("acme/shared", bobToken, "push")
	for _, token := range []string{aliceToken, bobToken} {
		if code := do(reader.Secret, "POST", "/v1/github/accounts", map[string]any{"token": token}, nil); code != http.StatusForbidden {
			t.Fatalf("sign-in without admin = %d", code)
		}
		if code := do(admin.Secret, "POST", "/v1/github/accounts", map[string]any{"token": token}, nil); code != http.StatusCreated {
			t.Fatalf("sign-in = %d", code)
		}
	}
	// Not in a credential profile.
	if code := do(admin.Secret, "POST", "/v1/providers/gh/oauth", map[string]any{}, nil); code != http.StatusBadRequest {
		t.Fatalf("gh in a profile = %d", code)
	}

	var repos httpGitReposResp
	do(admin.Secret, "GET", "/v1/github/repos", nil, &repos)
	var got []string
	for _, r := range repos.Repos {
		got = append(got, r.ID+" "+r.Owner+" "+r.Account)
	}
	slices.Sort(got)
	if want := []string{"github.com/acme/a acme alice", "github.com/acme/shared acme Bob-Work", "github.com/acme/shared acme alice"}; !repos.Connected || repos.Error != "" || !slices.Equal(got, want) {
		t.Fatalf("repositories = %v %q, want %v", got, repos.Error, want)
	}
	var done opDoneHTTPResponse
	if code := do(admin.Secret, "POST", "/v1/environments", map[string]any{"repos": []map[string]any{{"repo": "github.com/acme/shared"}}, "github": "bob-work"}, &done); code != http.StatusCreated || done.Environment.GitHub != "Bob-Work" {
		t.Fatalf("picked bob's = %d %+v", code, done.Environment)
	}
	done = opDoneHTTPResponse{}
	if code := do(admin.Secret, "POST", "/v1/environments", map[string]any{"repos": []map[string]any{{"repo": "https://github.com/acme/a.git"}}}, &done); code != http.StatusCreated || done.Environment.GitHub != "alice" || !strings.Contains(done.Environment.GitHubNote, "alice") {
		t.Fatalf("pasted a URL = %d %+v", code, done.Environment)
	}
	if code := do(admin.Secret, "POST", "/v1/environments", map[string]any{"repos": []map[string]any{{"repo": "github.com/acme/b"}}, "github": "carol"}, nil); code != http.StatusNotFound {
		t.Fatalf("a missing account = %d", code)
	}
	if code := do(reader.Secret, "PATCH", "/v1/environments/a", map[string]any{"github": "bob-work"}, nil); code != http.StatusForbidden {
		t.Fatalf("change without admin = %d", code)
	}
	var environment api.Environment
	g.allow("acme/a", bobToken, "pull")
	if code := do(admin.Secret, "PATCH", "/v1/environments/a", map[string]any{"github": "bob-work"}, &environment); code != http.StatusOK || environment.GitHub != "Bob-Work" {
		t.Fatalf("change = %d %+v", code, environment)
	}
	var list []httpEnvironmentSummary
	do(admin.Secret, "GET", "/v1/environments", nil, &list)
	for _, p := range list {
		if p.GitHub != "Bob-Work" || p.BoxProfile != "default" || p.ProfileFrom != api.ProfileFromDefault {
			t.Errorf("listed %+v", p)
		}
	}
	var acct api.GitHubAccount
	if code := do(admin.Secret, "PATCH", "/v1/github/accounts/Bob-Work", map[string]any{"git_name": "B", "profile": "default"}, &acct); code != http.StatusOK || acct.GitName != "B" || acct.Profile != "default" {
		t.Fatalf("edit = %d %+v", code, acct)
	}
	if code := do(admin.Secret, "DELETE", "/v1/github/accounts/Bob-Work", nil, nil); code != http.StatusConflict {
		t.Fatalf("remove one in use = %d", code)
	}
	var accounts api.GitHubAccounts
	if code := do(admin.Secret, "POST", "/v1/github/accounts/Bob-Work/main", nil, &accounts); code != http.StatusOK || accounts.Main != "Bob-Work" {
		t.Fatalf("main = %d %+v", code, accounts)
	}
	if code := do(admin.Secret, "DELETE", "/v1/github/accounts/alice", nil, nil); code != http.StatusOK {
		t.Fatalf("remove = %d", code)
	}

	// One account's failure leaves the other's list.
	signIn(t, s, aliceToken)
	g.mu.Lock()
	delete(g.users, bobToken)
	g.mu.Unlock()
	repos = httpGitReposResp{}
	do(admin.Secret, "GET", "/v1/github/repos", nil, &repos)
	if len(repos.Repos) != 2 || !strings.Contains(repos.Error, "Bob-Work: ") {
		t.Fatalf("with bob rejected = %+v", repos)
	}
	if strings.Contains(said.String(), "gho_") {
		t.Fatal("a response has a token or placeholder in it")
	}
}

// A database main made: a profile's Git name is dropped, and its environments have
// no account until a sign-in.
func TestUpgradeToGitHubAccounts(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	const environment = "github.com/acme/app"
	if _, err := s.store.addTestEnvironment(environment, "app"); err != nil {
		t.Fatal(err)
	}
	put := map[string][]byte{
		profilesPart: []byte(`{"default":"default","profiles":[{"name":"default"},{"name":"work","git_name":"Work Me","git_email":"me@work.example","default_agent":"codex"}]}`),
	}
	if err := s.store.putLayerParts(put); err != nil {
		t.Fatal(err)
	}
	if err := s.storeProviderKey(t.Context(), "work", "anthropic", "sk-ant-made-up", []string{"api.anthropic.com"}); err != nil {
		t.Fatal(err)
	}
	s.keyProxy.Shutdown()
	s.store.db.Close()

	if s, err = New(Config{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.keyProxy.Shutdown(); s.store.db.Close() })
	if env := boxEnv(t, s, "work:*"); len(env) != 1 || !strings.HasPrefix(env[0], "ANTHROPIC_API_KEY=") {
		t.Fatalf("work's environment = %v, want its claude key and no GH_TOKEN", env)
	}
	if list, _ := s.credentialProfiles(); len(list.Profiles) != 2 || list.Profiles[1].DefaultAgent != "codex" {
		t.Fatalf("profiles = %+v", list)
	}
	if p, err := s.environment(environment); err != nil || p.GitHub != "" {
		t.Fatalf("environment = %+v, %v", p, err)
	}
	g := newFakeGitHub(t)
	g.allow("acme/app", aliceToken, "push")
	if in := signIn(t, s, aliceToken); !slices.Equal(in.Linked, []string{"app"}) {
		t.Fatalf("signing in again linked %v", in.Linked)
	}
}

// An environment is offered, and takes, only an account that can see its repository.
// One GitHub can't be asked about is let through.
func TestEnvironmentGitHubAccess(t *testing.T) {
	s := newTestServer(t)
	g := newFakeGitHub(t)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	g.allow("acme/app", aliceToken, "push")
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	if p, err := s.initEnvironment(t.Context(), api.EnvironmentParams{Environment: "github.com/acme/app"}); err != nil || p.GitHub != "alice" {
		t.Fatalf("added = %+v, %v", p, err)
	}
	accounts := func() string {
		t.Helper()
		resp := doHTTPJSON(t, "GET", ts.URL+"/v1/environments/app/github", admin.Secret, nil)
		defer resp.Body.Close()
		var out environmentGitHubHTTPResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("list = %d, %v", resp.StatusCode, err)
		}
		var got []string
		for _, a := range out.Accounts {
			got = append(got, fmt.Sprintf("%s %s %v", a.Login, a.Access, a.Main))
		}
		return strings.Join(got, ", ")
	}
	set := func(login string) (int, string) {
		t.Helper()
		resp := doHTTPJSON(t, "PATCH", ts.URL+"/v1/environments/app", admin.Secret, map[string]any{"github": login})
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	if got := accounts(); got != "alice push true, Bob-Work none false" {
		t.Fatalf("accounts = %s", got)
	}
	if code, body := set("bob-work"); code != http.StatusBadRequest || !strings.Contains(body, "Bob-Work can't see github.com/acme/app") {
		t.Fatalf("an account that can't see it = %d %s", code, body)
	}
	if p, _ := s.lookupEnvironment("app"); p.GitHub != "alice" {
		t.Fatalf("after the refusal it uses %q", p.GitHub)
	}
	// Nor is an environment added with one.
	if _, err := s.initEnvironment(t.Context(), api.EnvironmentParams{Environment: "github.com/acme/new", GitHub: "Bob-Work"}); rpc.KindOf(err) != rpc.Invalid {
		t.Fatalf("add = %v", err)
	}
	if _, err := s.store.environment("github.com/acme/new"); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("a refused environment was added: %v", err)
	}
	// Reading is enough, as for a public repository.
	g.allow("acme/app", bobToken, "pull")
	if got := accounts(); got != "alice push true, Bob-Work read false" {
		t.Fatalf("accounts = %s", got)
	}
	if code, body := set("Bob-Work"); code != http.StatusOK {
		t.Fatalf("one that can read = %d %s", code, body)
	}
	if code, _ := set(""); code != http.StatusOK {
		t.Fatalf("none = %d", code)
	}

	old := githubAPIBase
	githubAPIBase = "http://127.0.0.1:1"
	defer func() { githubAPIBase = old }()
	if got := accounts(); got != "alice unknown true, Bob-Work unknown false" {
		t.Fatalf("with GitHub away, accounts = %s", got)
	}
	if code, body := set("Bob-Work"); code != http.StatusOK {
		t.Fatalf("with GitHub away = %d %s", code, body)
	}
}

func TestRecipeOnGitHub(t *testing.T) {
	s, g, _ := githubServer(t)
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	g.allow("bob/app", bobToken, "push")
	g.allow("bob/bare", bobToken, "pull")
	g.mu.Lock()
	g.recipes = map[string][]string{
		"bob/app@":      {"Dockerfile", "SETUP_PROMPT.md", "on-create.sh"},
		"bob/app@dev/x": {"SETUP_PROMPT.md"},
	}
	g.mu.Unlock()
	for _, tc := range []struct {
		environment, ref, login string
		want                    []string
		err                     string
	}{
		{"github.com/bob/app", "", "", []string{"Dockerfile", "on-create.sh"}, ""},
		{"github.com/bob/app", "dev/x", "", []string{}, ""}, // a setup prompt is no recipe
		{"github.com/bob/app", "gone", "", nil, "no branch, tag or commit"},
		{"github.com/bob/bare", "", "Bob-Work", []string{}, ""},
		{"github.com/bob/app", "", "alice", nil, "can see github.com/bob/app"},
		{"gitlab.com/bob/app", "", "", nil, "isn't on github.com"},
	} {
		got, err := s.recipeOnGitHub(t.Context(), tc.environment, tc.ref, tc.login)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s@%s as %q: error %v, want %q", tc.environment, tc.ref, tc.login, err, tc.err)
			}
			continue
		}
		if err != nil || got == nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s@%s as %q = %v, %v; want %v", tc.environment, tc.ref, tc.login, got, err, tc.want)
		}
	}
}
