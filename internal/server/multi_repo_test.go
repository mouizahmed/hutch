package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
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
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

func TestNormalizeReposPaths(t *testing.T) {
	repos := func(paths ...string) []api.EnvironmentRepo {
		out := make([]api.EnvironmentRepo, len(paths))
		for i, p := range paths {
			out[i] = api.EnvironmentRepo{Repo: fmt.Sprintf("github.com/me/r%d", i), Path: p}
		}
		return out
	}
	paths := func(in []api.EnvironmentRepo) []string {
		var out []string
		for _, r := range in {
			out = append(out, r.Path)
		}
		return out
	}
	got, err := normalizeRepos(repos("zed", "docs/private", ".", "a"))
	if err != nil || !slices.Equal(paths(got), []string{".", "zed", "docs/private", "a"}) {
		t.Fatalf("normalized = %v, %v", paths(got), err)
	}
	if got := paths(cloneOrder(got)); !slices.Equal(got, []string{".", "a", "docs/private", "zed"}) {
		t.Fatalf("clone order = %v", got)
	}
	for _, bad := range [][]string{
		{"/abs"}, {".."}, {"../x"}, {"a/../b"}, {"a/"}, {".git"}, {"a/.git/b"}, {".hutch"}, {"x/.hutch"},
		{"a*"}, {"a\nb"}, {`a\b`}, {"a", "a"}, {".", "."}, {"a", "a/b"}, {".", "a/b", "a"}, {"", "b"},
	} {
		if _, err := normalizeRepos(repos(bad...)); rpc.KindOf(err) != rpc.Invalid {
			t.Errorf("paths %q = %v, want invalid", bad, err)
		}
	}
}

func TestHTTPEnvironmentRepos(t *testing.T) {
	s := newTestServer(t)
	g := newFakeGitHub(t)
	g.allow("acme/app", aliceToken, "push")
	g.allow("acme/private", aliceToken, "pull")
	g.allow("acme/app", bobToken, "push")
	signIn(t, s, aliceToken)
	signIn(t, s, bobToken)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	call := func(method, p string, body any, want int) api.Environment {
		t.Helper()
		data := wantStatus(t, doHTTPJSON(t, method, ts.URL+p, admin.Secret, body), want, method+" "+p)
		var e api.Environment
		_ = json.Unmarshal(data, &e)
		return e
	}

	if _, err := s.addEnvironment(t.Context(), api.EnvironmentParams{Slug: "multi", GitHub: "Bob-Work"}); err != nil {
		t.Fatal(err)
	}
	base := "/v1/environments/multi/repos"
	// The first one, without a path, is the root.
	e := call(http.MethodPost, base, map[string]any{"repo": "github.com/acme/app"}, http.StatusOK)
	if len(e.Repos) != 1 || e.Repos[0].Path != "." || e.ConfigVersion != 2 {
		t.Fatalf("after first add = %+v", e)
	}
	// Bob can't see the private one.
	call(http.MethodPost, base, map[string]any{"repo": "github.com/acme/private"}, http.StatusBadRequest)
	call(http.MethodPut, base, map[string]any{"repos": []map[string]any{{"repo": "github.com/acme/app", "path": "."}, {"repo": "github.com/acme/private", "path": "private"}}}, http.StatusBadRequest)
	if _, err := s.setEnvironmentGitHub(t.Context(), e.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e = call(http.MethodPost, base, map[string]any{"repo": "github.com/acme/private"}, http.StatusOK)
	if len(e.Repos) != 2 || e.Repos[1].Path != "private" || e.ConfigVersion != 4 {
		t.Fatalf("after second add = %+v", e)
	}
	// Bob can't see all of them now.
	if _, err := s.setEnvironmentGitHub(t.Context(), e.ID, "Bob-Work"); rpc.KindOf(err) != rpc.Invalid {
		t.Fatalf("switch to an account that can't see one = %v", err)
	}
	list := readBody[environmentGitHubHTTPResponse](t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/environments/multi/github", admin.Secret, nil))
	access := map[string]repoAccess{}
	for _, a := range list.Accounts {
		access[a.Login] = a.Access
	}
	if access["alice"] != accessRead || access["Bob-Work"] != accessNone {
		t.Fatalf("accounts = %+v", list.Accounts)
	}

	call(http.MethodPost, base, map[string]any{"repo": "github.com/acme/app", "path": "private/nested"}, http.StatusBadRequest)
	call(http.MethodPost, base, map[string]any{"repo": "github.com/acme/app", "path": "private"}, http.StatusBadRequest)
	call(http.MethodPost, base, map[string]any{"repo": "github.com/acme/app", "path": "../up"}, http.StatusBadRequest)
	call(http.MethodPut, base, map[string]any{}, http.StatusBadRequest)

	repos := readBody[httpGitReposResp](t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/github/repos", admin.Secret, nil))
	for _, r := range repos.Repos {
		if !slices.Equal(r.UsedBy, []string{"multi"}) || r.Registered != (r.Name == "app") {
			t.Errorf("%s: used_by %v registered %v", r.ID, r.UsedBy, r.Registered)
		}
	}

	e = call(http.MethodDelete, base+"?path=.", nil, http.StatusOK)
	if len(e.Repos) != 1 || e.Repos[0].Path != "private" || e.ConfigVersion != 5 {
		t.Fatalf("after delete = %+v", e)
	}
	call(http.MethodDelete, base+"?path=nope", nil, http.StatusNotFound)
	call(http.MethodDelete, base, nil, http.StatusBadRequest)
}

// repoVM is a worker whose boxes are directories here, each one's /workspace,
// with github.com/acme/* served from bare repositories: the Git scripts run as
// they would in a box, and everything else succeeds.
type repoVM struct {
	dead            bool // a box is found dead as it is saved, and goes back
	t               *testing.T
	s               *Server
	tmp, url, token string

	mu       sync.Mutex
	services []string // the services installs asked for
	wrote    map[string][]string
	egress   map[string]keys.EgressMode // as booted, forked or changed
	idents   map[string]string          // the git name and email each box was last given
	marks    map[string]string          // and the account it was marked with
	ran      []boxCommand
	proxied  bool // a blocked box reaches the origins anyway, through a login

	handed func(api.ExecParams)      // called as the lead hands a box something
	flood  func(api.ExecParams) bool // a command that writes without end

	hold func(context.Context, api.ExecParams) // called before a command runs

	fingerprints int // taken so far; each finds another node

	boots   map[string]api.BootParams
	idles   map[string]api.Idle // each box's idle policy, as a worker holds it
	started map[string][]string // the command of each box's terminals, in order
}

// saw reports whether a file ending in suffix was written into box.
func (v *repoVM) saw(box, suffix string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.ContainsFunc(v.wrote[box], func(p string) bool { return strings.HasSuffix(p, suffix) })
}

func (v *repoVM) network(box string, mode keys.EgressMode) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.egress[box] = mode
}

func newRepoVM(t *testing.T, names ...string) *repoVM {
	t.Helper()
	tmp := t.TempDir()
	v := &repoVM{t: t, tmp: tmp, wrote: map[string][]string{}, egress: map[string]keys.EgressMode{}, idents: map[string]string{}, marks: map[string]string{},
		boots: map[string]api.BootParams{}, idles: map[string]api.Idle{}, started: map[string][]string{}}
	cfg := filepath.Join(tmp, "gitconfig")
	if err := os.WriteFile(cfg, []byte("[url \""+tmp+"/origins/\"]\n\tinsteadOf = https://github.com/\n[user]\n\tname = dev\n\temail = dev@box\n[init]\n\tdefaultBranch = main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	// gitIn ignores the global config, which names the box's user.
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		t.Setenv(k+"_NAME", "dev")
		t.Setenv(k+"_EMAIL", "dev@box")
	}
	for _, name := range names {
		gitIn(t, tmp, "init", "-q", "--bare", "-b", "main", v.origin(name))
		v.push(name, "README", name+"\n")
	}
	// What the lead fetches for a box that can't is read from the same origins.
	remote, protocols := remoteURL, leadProtocols
	leadProtocols = "https:file"
	remoteURL = func(repo string) string {
		return filepath.Join(tmp, "origins", strings.TrimPrefix(repo, "github.com/")+".git")
	}
	t.Cleanup(func() { remoteURL, leadProtocols = remote, protocols })
	s := newTestServer(t)
	v.s = s
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.ImageBuild:      func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return api.Image{Name: "base"}, nil },
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return guestproto.Version, nil },
		api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
			v.network(p.ID, p.Egress)
			v.mu.Lock()
			v.boots[p.ID], v.idles[p.ID] = p, p.Idle
			v.mu.Unlock()
			return api.Box{ID: p.ID, State: api.BoxRunning, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, os.MkdirAll(v.ws(p.ID), 0o755)
		}),
		api.BoxExec:    rpc.Typed(v.exec),
		api.ImageSweep: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxFiles:   rpc.Typed(v.files),
		api.BoxSave: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			b, err := s.store.box(p.ID)
			if v.dead {
				b.State = api.BoxAsleep // at the save it had
			}
			return b, err
		}),
		api.BoxStatus: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return guestproto.Status{}, nil },
		api.BoxWake: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			b, err := s.store.box(p.ID)
			b.State, b.Generation = api.BoxRunning, b.Generation+1
			return b, err
		}),
		api.BoxSleep: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			b, err := s.store.box(p.ID)
			b.State, b.Generation = api.BoxAsleep, b.Generation+1
			return b, err
		}),
		api.BoxRename: rpc.Typed(func(_ context.Context, p api.RenameParams, _ *rpc.Out) (any, error) {
			b, err := s.store.box(p.ID)
			if err == nil {
				err = os.Rename(v.ws(p.ID), v.ws(p.NewID))
			}
			if _, e := os.Stat(v.recipeDir(p.ID)); err == nil && e == nil {
				err = os.Rename(v.recipeDir(p.ID), v.recipeDir(p.NewID))
			}
			v.mu.Lock()
			v.idles[p.NewID] = v.idles[p.ID]
			v.mu.Unlock()
			b.ID, b.State = p.NewID, api.BoxAsleep
			return b, err
		}),
		api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
			out, err := exec.Command("cp", "-a", v.ws(p.Source), v.ws(p.ID)).CombinedOutput()
			if err != nil {
				t.Errorf("cp: %s", out)
			}
			if _, e := os.Stat(v.recipeDir(p.Source)); err == nil && e == nil {
				out, err = exec.Command("cp", "-a", v.recipeDir(p.Source), v.recipeDir(p.ID)).CombinedOutput()
				if err != nil {
					t.Errorf("cp: %s", out)
				}
			}
			v.network(p.ID, p.Egress)
			v.mu.Lock()
			// As a worker's fork: given none, the copy keeps its source's.
			if v.idles[p.ID] = p.Idle; p.Idle == (api.Idle{}) {
				v.idles[p.ID] = v.idles[p.Source]
			}
			v.mu.Unlock()
			if p.Snapshot {
				return api.Box{ID: p.ID, State: api.BoxAsleep, Kind: api.BoxSnapshot, Generation: 1, VCPUs: 1, MemMiB: 1024, Created: time.Now().UTC(), Size: 5 << 20}, err
			}
			return api.Box{ID: p.ID, State: api.BoxRunning, VCPUs: 1, MemMiB: 1024, Created: time.Now().UTC()}, err
		}),
		api.BoxThreadOp: rpc.Typed(func(_ context.Context, p api.ThreadOpParams, _ *rpc.Out) (any, error) {
			v.mu.Lock()
			defer v.mu.Unlock()
			if p.Op.Op == guestproto.ThreadNew {
				v.started[p.ID] = append(v.started[p.ID], strings.Join(p.Op.Argv, " "))
			}
			return &guestproto.ThreadStatus{N: len(v.started[p.ID])}, nil
		}),
		api.BoxNetwork: rpc.Typed(func(_ context.Context, p api.NetworkParams, _ *rpc.Out) (any, error) {
			v.network(p.ID, p.Egress)
			return api.Box{ID: p.ID, State: api.BoxRunning}, nil
		}),
		api.BoxRm: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			return nil, errors.Join(os.RemoveAll(v.ws(p.ID)), os.RemoveAll(v.recipeDir(p.ID)))
		}),
	}, rpc.Streams{api.BoxExecIn: v.execIn})
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	v.url, v.token = ts.URL, admin.Secret
	return v
}

func (v *repoVM) files(_ context.Context, p api.FilesParams, _ *rpc.Out) (any, error) {
	var conflicts []error
	for _, f := range p.Files.Files {
		v.mu.Lock()
		v.wrote[p.ID] = append(v.wrote[p.ID], f.Path)
		v.mu.Unlock()
		to := ""
		if p.Files.Root == workspace {
			to = filepath.Join(v.ws(p.ID), f.Path)
		} else if rel, ok := strings.CutPrefix(f.Path, workspace+"/"); ok {
			to = filepath.Join(v.ws(p.ID), rel)
		} else if rel, ok := strings.CutPrefix(f.Path, recipeDir+"/"); ok && f.Mode == 0o644 {
			to = filepath.Join(v.recipeDir(p.ID), rel)
		}
		if to != "" && p.Files.Keep {
			have, err := os.ReadFile(to)
			if err == nil && !f.Remove && slices.Equal(f.Was, []string{fmt.Sprintf("%x", sha256.Sum256(f.Data))}) {
				continue
			}
			if err == nil && (f.Remove || !bytes.Equal(have, f.Data)) && !slices.Contains(f.Was, fmt.Sprintf("%x", sha256.Sum256(have))) {
				conflicts = append(conflicts, fmt.Errorf("%s was edited in the box", f.Path))
				continue
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		if to != "" && f.Remove {
			if err := os.Remove(to); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		} else if to != "" {
			if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(to, f.Data, 0o600); err != nil {
				return nil, err
			}
		}
	}
	return nil, errors.Join(conflicts...)
}

func (v *repoVM) ws(box string) string        { return filepath.Join(v.tmp, "box-"+box) }
func (v *repoVM) recipeDir(box string) string { return filepath.Join(v.tmp, "recipe-"+box) }
func (v *repoVM) origin(name string) string {
	return filepath.Join(v.tmp, "origins", "acme", name+".git")
}

// push commits file to name's main and returns the commit.
func (v *repoVM) push(name, file, content string) string {
	v.t.Helper()
	dir := filepath.Join(v.tmp, "work", name)
	if _, err := os.Stat(dir); err != nil {
		gitIn(v.t, v.tmp, "clone", "-q", v.origin(name), dir)
	}
	to := filepath.Join(dir, file)
	_ = os.MkdirAll(filepath.Dir(to), 0o755)
	if err := os.WriteFile(to, []byte(content), 0o644); err != nil {
		v.t.Fatal(err)
	}
	gitIn(v.t, dir, "add", "-A")
	gitIn(v.t, dir, "commit", "-qm", file)
	gitIn(v.t, dir, "push", "-q", "origin", "HEAD:main")
	return gitIn(v.t, dir, "rev-parse", "HEAD")
}

// boxCommand is a command a box ran and the network it had then.
type boxCommand struct {
	box, argv string
	egress    keys.EgressMode
}

func (v *repoVM) exec(ctx context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
	v.mu.Lock()
	hold := v.hold
	v.ran = append(v.ran, boxCommand{p.ID, strings.Join(p.Argv, " "), v.egress[p.ID]})
	mark := v.marks[p.ID]
	v.mu.Unlock()
	if hold != nil {
		hold(ctx, p)
	}
	if p.Argv[len(p.Argv)-1] == githubMarkScript {
		return rpc.ExitCode(0), out.Stdout([]byte(mark))
	}
	// Never run here: installing services signals PID 1.
	if strings.Contains(strings.Join(p.Argv, " "), guestproto.ServicesPath) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.services = append(v.services, p.Argv[len(p.Argv)-1])
		return rpc.ExitCode(0), nil
	}
	if p.Argv[0] == "/usr/local/bin/hutch-guest" && len(p.Argv) > 1 {
		switch p.Argv[1] {
		case "mcp-check":
			return rpc.ExitCode(0), out.Stdout([]byte("[]"))
		case "fingerprint":
			v.mu.Lock()
			defer v.mu.Unlock()
			v.fingerprints++
			return rpc.ExitCode(0), out.Stdout(fmt.Appendf(nil, `{"working files":%q,"tool node":"v%d"}`, strings.Repeat("a", 64), v.fingerprints))
		}
	}
	if len(p.Argv) == 9 && p.Argv[2] == githubScript {
		v.mu.Lock()
		v.idents[p.ID] = p.Argv[5] + p.Argv[6]
		v.marks[p.ID] = p.Argv[7]
		v.mu.Unlock()
	}
	real := strings.HasPrefix(p.Dir, workspace) || p.Argv[0] == "git" || strings.Contains(strings.Join(p.Argv, " "), workspace)
	if !real {
		if len(p.Argv) == 2 && p.Argv[1] == guestproto.InitStatusPath {
			return rpc.ExitCode(0), out.Stdout([]byte("[]"))
		}
		return rpc.ExitCode(0), nil
	}
	ws := v.ws(p.ID)
	args := make([]string, len(p.Argv))
	for i, a := range p.Argv {
		a = strings.ReplaceAll(a, recipeDir, v.recipeDir(p.ID))
		a = strings.ReplaceAll(a, "chown dev:dev", "true")
		args[i] = strings.ReplaceAll(a, workspace, ws)
	}
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	c.Dir = ws
	// A box without a network reaches no remote: the origins here are files.
	v.mu.Lock()
	if v.egress[p.ID] == keys.EgressDeny && !v.proxied {
		c.Env = append(os.Environ(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=protocol.file.allow", "GIT_CONFIG_VALUE_0=never")
	}
	v.mu.Unlock()
	if p.Dir != "" {
		c.Dir = strings.Replace(p.Dir, workspace, ws, 1)
	}
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	code, err := exitOf(c.Run())
	if err != nil {
		return nil, err
	}
	_ = out.Stdout(stdout.Bytes())
	_ = out.Stderr(stderr.Bytes())
	return rpc.ExitCode(code), nil
}

// execIn is exec with the caller's input: what the lead hands a box.
func (v *repoVM) execIn(_ context.Context, raw json.RawMessage, conn net.Conn) error {
	defer conn.Close()
	var p api.ExecParams
	if err := rpc.Decode(raw, &p); err != nil {
		return err
	}
	var in bytes.Buffer
	for {
		var msg guestproto.Input
		if err := wire.Read(conn, &msg); err != nil {
			return err
		}
		if msg.Type == guestproto.InputEOF {
			break
		}
		in.Write(msg.Data)
	}
	v.mu.Lock()
	v.ran = append(v.ran, boxCommand{p.ID, strings.Join(p.Argv, " "), v.egress[p.ID]})
	handed, flood := v.handed, v.flood
	v.mu.Unlock()
	if flood != nil && flood(p) {
		line := guestproto.Response{Type: guestproto.RespStdout, Data: bytes.Repeat([]byte("x"), 1<<20)}
		for wire.Write(conn, line) == nil {
		}
		return nil
	}
	if handed != nil {
		handed(p)
	}
	args := make([]string, len(p.Argv))
	for i, a := range p.Argv {
		args[i] = strings.ReplaceAll(a, workspace, v.ws(p.ID))
	}
	c := exec.Command(args[0], args[1:]...)
	c.Dir = strings.Replace(p.Dir, workspace, v.ws(p.ID), 1)
	var stdout, stderr bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = &in, &stdout, &stderr
	code, err := exitOf(c.Run())
	if err != nil {
		return err
	}
	for _, r := range []guestproto.Response{{Type: guestproto.RespStdout, Data: stdout.Bytes()}, {Type: guestproto.RespStderr, Data: stderr.Bytes()}, {Type: guestproto.RespExit, ExitCode: int(code)}} {
		if err := wire.Write(conn, r); err != nil {
			return err
		}
	}
	return nil
}

// environment registers one with acme's repositories at the paths.
func (v *repoVM) environment(slug string, at map[string]string) api.Environment {
	v.t.Helper()
	var repos []api.EnvironmentRepo
	for p, name := range at {
		repos = append(repos, api.EnvironmentRepo{Repo: "github.com/acme/" + name, Path: p})
	}
	slices.SortFunc(repos, func(a, b api.EnvironmentRepo) int { return strings.Compare(a.Path, b.Path) })
	e, err := v.s.addEnvironment(v.t.Context(), api.EnvironmentParams{Slug: slug, Repos: repos})
	if err != nil {
		v.t.Fatal(err)
	}
	return e
}

func (v *repoVM) template(slug string, body any) api.Template {
	v.t.Helper()
	done := readBody[opDoneHTTPResponse](v.t, doHTTPJSON(v.t, http.MethodPost, v.url+"/v1/environments/"+slug+"/template-publish", v.token, body))
	if done.Template == nil {
		v.t.Fatalf("publish: %+v", done)
	}
	return *done.Template
}

func (v *repoVM) status(box, query string) gitStatus {
	v.t.Helper()
	body := wantStatus(v.t, doHTTPJSON(v.t, http.MethodGet, v.url+"/v1/boxes/"+box+"/git/status"+query, v.token, nil), http.StatusOK, "status "+query)
	var st gitStatus
	if err := json.Unmarshal(body, &st); err != nil {
		v.t.Fatal(err)
	}
	return st
}

func (v *repoVM) excludes(dir string) string {
	data, _ := os.ReadFile(filepath.Join(dir, ".git", "info", "exclude"))
	return string(data)
}

func (v *repoVM) fork(environment, id string) api.Box {
	v.t.Helper()
	var stderr bytes.Buffer
	b, err := v.s.forkEnvironment(v.t.Context(), api.ForkParams{ID: id, Environment: environment, Credentials: []string{"*"}}, api.Box{}, io.Discard, &stderr)
	if err != nil {
		v.t.Fatalf("fork: %v %s", err, stderr.String())
	}
	return b
}

func TestNestedReposBuildForkAndGit(t *testing.T) {
	v := newRepoVM(t, "app", "private")
	e := v.environment("app", map[string]string{".": "app", "docs/private": "private"})
	raw, _ := json.Marshal(api.Secrets{Environment: e.ID, Files: []guestproto.File{
		{Path: ".env", Mode: 0o600, Data: []byte("A=1")},
		{Path: "docs/private/.env", Mode: 0o600, Data: []byte("B=2")},
	}})
	if _, err := v.s.secretsPut(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	t1 := v.template("app", map[string]any{})
	want := map[string]string{
		".":            gitIn(t, v.origin("app"), "rev-parse", "main"),
		"docs/private": gitIn(t, v.origin("private"), "rev-parse", "main"),
	}
	stored, err := v.s.store.templates(e.ID)
	if err != nil || len(stored) != 1 {
		t.Fatalf("templates = %+v, %v", stored, err)
	}
	meta, err := v.s.store.meta(t1.Box)
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []map[string]string{t1.Commits, stored[0].Commits, meta.commits} {
		if got["."] != want["."] || got["docs/private"] != want["docs/private"] || len(got) != 2 {
			t.Fatalf("commits = %v, want %v", got, want)
		}
	}
	root := v.ws(t1.Box)
	if got := v.excludes(root); !strings.Contains(got, "\n/docs/private/\n") || !strings.Contains(got, "\n/.env\n") {
		t.Fatalf("root exclude = %q", got)
	}
	if got := v.excludes(filepath.Join(root, "docs/private")); !strings.Contains(got, "\n/.env\n") {
		t.Fatalf("nested exclude = %q", got)
	}
	for _, dir := range []string{root, filepath.Join(root, "docs/private")} {
		if got := gitIn(t, dir, "status", "--porcelain", "--untracked-files=all"); got != "" {
			t.Fatalf("%s is dirty: %q", dir, got)
		}
	}

	v.fork(e.ID, "work")
	for _, dir := range []string{v.ws("work"), filepath.Join(v.ws("work"), "docs/private")} {
		if got := gitIn(t, dir, "branch", "--show-current"); got != "hutch/work" {
			t.Fatalf("%s is on %q", dir, got)
		}
	}

	st := v.status("work", "")
	if st.Branch != "hutch/work" || st.Base != "main" || len(st.Files) != 0 || !slices.Equal(st.Repos, []string{".", "docs/private"}) {
		t.Fatalf("root status = %+v", st)
	}
	nested := filepath.Join(v.ws("work"), "docs/private")
	_ = os.WriteFile(filepath.Join(nested, "new.txt"), []byte("x\n"), 0o644)
	st = v.status("work", "?repo=docs/private")
	if st.Branch != "hutch/work" || st.Base != "main" || len(st.Files) != 1 || st.Files[0].Path != "new.txt" {
		t.Fatalf("nested status = %+v", st)
	}
	if st := v.status("work", ""); len(st.Files) != 0 {
		t.Fatalf("root sees the nested change: %+v", st.Files)
	}
	git := func(method, p string, body any, code int) []byte {
		t.Helper()
		return wantStatus(t, doHTTPJSON(t, method, v.url+"/v1/boxes/work/git"+p, v.token, body), code, p)
	}
	git(http.MethodPost, "/stage?repo=docs/private", map[string]any{"paths": []string{"new.txt"}}, http.StatusOK)
	if got := gitIn(t, nested, "diff", "--cached", "--name-only"); got != "new.txt" {
		t.Fatalf("staged = %q", got)
	}
	if body := git(http.MethodGet, "/text?repo=docs/private&path=new.txt&rev=worktree", nil, http.StatusOK); !strings.Contains(string(body), `"x\n"`) {
		t.Fatalf("text = %s", body)
	}
	for _, bad := range []string{"?repo=../etc", "?repo=/etc", "?repo=docs/../../x"} {
		git(http.MethodGet, "/status"+bad, nil, http.StatusBadRequest)
	}
	git(http.MethodPost, "/stage?repo=../etc", map[string]any{"all": true}, http.StatusBadRequest)
	git(http.MethodGet, "/status?repo=docs", nil, http.StatusNotFound)
	git(http.MethodGet, "/status?repo=nope", nil, http.StatusNotFound)
	if err := os.Symlink(v.tmp, filepath.Join(v.ws("work"), "out")); err != nil {
		t.Fatal(err)
	}
	git(http.MethodGet, "/status?repo=out", nil, http.StatusUnprocessableEntity)
	_ = os.Remove(filepath.Join(v.ws("work"), "out"))

	// A nested repository's worktree is named from /workspace, like any.
	added := readBody[gitWorktreeAddHTTPResponse](t, doHTTPJSON(t, http.MethodPost, v.url+"/v1/boxes/work/git/worktrees?repo=docs/private", v.token, map[string]any{"branch": "side", "create": true}))
	const wt = "docs/private/.hutch/worktrees/side"
	if added.Path != wt || len(added.Worktrees) != 2 || added.Worktrees[1].Path != wt {
		t.Fatalf("worktree = %+v", added)
	}
	if st := v.status("work", "?wt="+wt+"&repo=."); st.Branch != "side" {
		t.Fatalf("wt takes precedence: %+v", st)
	}
	git(http.MethodPost, "/worktrees/remove?repo=docs/private", map[string]any{"path": wt}, http.StatusOK)

	// An unchanged template box is reused; one behind in any repository isn't.
	v.template("app", map[string]any{})
	box := e.Slug + "-template"
	tp := func() api.TemplateParams {
		t.Helper()
		var out *rpc.Out
		p, err := v.s.resolveWebTemplateParams(t.Context(), e, environmentTemplateHTTPRequest{}, out)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	build := func(p api.TemplateParams) {
		t.Helper()
		raw, _ := json.Marshal(p)
		if _, err := v.s.templateBuild(t.Context(), raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	snap := func(p api.TemplateParams) (string, api.Template) {
		t.Helper()
		_ = os.WriteFile(filepath.Join(v.ws(box), ".git", "marker"), nil, 0o644)
		raw, _ := json.Marshal(p)
		res, err := v.s.templatePublish(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := res.(api.Template)
		_, err = os.Stat(filepath.Join(v.ws(tmpl.Box), ".git", "marker"))
		if err != nil {
			return "rebuilt", tmpl
		}
		return "reused", tmpl
	}
	// As the CLI sends it: the root commit alone.
	partial := tp()
	partial.Commits = map[string]string{".": partial.Commits["."]}
	build(partial)
	if how, got := snap(partial); how != "reused" || len(got.Commits) != 2 {
		t.Fatalf("unchanged: %s %v", how, got.Commits)
	}
	build(partial)
	head := v.push("private", "more", "more\n")
	if how, got := snap(partial); how != "rebuilt" || got.Commits["docs/private"] != head {
		t.Fatalf("advanced: %s %v", how, got.Commits)
	}
}

// A new box starts from the ref each repository has in its environment.
func TestNewBoxStartsFromSavedRefs(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	for _, name := range []string{"app", "lib"} {
		gitIn(t, v.origin(name), "tag", "v1", "main")
		tree := gitIn(t, v.origin(name), "rev-parse", "main^{tree}")
		gitIn(t, v.origin(name), "branch", "dev", gitIn(t, v.origin(name), "commit-tree", tree, "-p", "main", "-m", "dev"))
	}
	e := v.environment("app", map[string]string{".": "app", "lib": "lib"})
	for _, tc := range []struct{ ref, base string }{{"dev", "dev"}, {"v1", "main"}} {
		for i := range e.Repos {
			e.Repos[i].Ref = tc.ref
		}
		if err := v.s.store.setEnvironmentRepos(e.ID, e.Repos); err != nil {
			t.Fatal(err)
		}
		v.template("app", map[string]any{})
		id := "from-" + tc.ref
		if b := v.fork(e.ID, id); b.Base != tc.base {
			t.Errorf("%s: base %q, want %q", tc.ref, b.Base, tc.base)
		}
		for dir, name := range map[string]string{"": "app", "lib": "lib"} {
			if got, want := gitIn(t, filepath.Join(v.ws(id), dir), "rev-parse", "HEAD"), gitIn(t, v.origin(name), "rev-parse", tc.ref); got != want {
				t.Errorf("%s: %s is at %s, want %s", tc.ref, name, got, want)
			}
		}
	}
}

// A power cut can leave Git's lock files in the template box, whose processes
// are then gone; the next build goes through.
func TestBuildAfterGitWasCutOff(t *testing.T) {
	v := newRepoVM(t, "app")
	e := v.environment("app", map[string]string{".": "app"})
	v.template("app", map[string]any{})
	build := func() {
		t.Helper()
		p, err := v.s.resolveWebTemplateParams(t.Context(), e, environmentTemplateHTTPRequest{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.s.templateBuild(t.Context(), mustJSON(p), nil); err != nil {
			t.Fatal(err)
		}
	}
	build()
	git := filepath.Join(v.ws(templateBoxID(e)), ".git")
	for _, lock := range []string{"index.lock", "refs/hutch/HEAD.lock", "refs/remotes/origin/main.lock"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(git, lock)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(git, lock), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	build()
}

func TestSiblingRepos(t *testing.T) {
	v := newRepoVM(t, "web", "api")
	gitIn(t, v.origin("api"), "branch", "dev", "main")
	e := v.environment("pair", map[string]string{"frontend": "web", "backend": "api"})
	raw, _ := json.Marshal(api.Secrets{Environment: e.ID, Files: []guestproto.File{{Path: "backend/.env", Mode: 0o600, Data: []byte("B=2")}, {Path: "shared.env", Mode: 0o600, Data: []byte("C=3")}}})
	if _, err := v.s.secretsPut(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	tmpl := v.template("pair", map[string]any{"refs": map[string]string{"backend": "dev"}})
	if len(tmpl.Commits) != 2 || tmpl.Commits["frontend"] == "" {
		t.Fatalf("commits = %v", tmpl.Commits)
	}
	root := v.ws(tmpl.Box)
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		t.Fatal("a root repository appeared")
	}
	if got := v.excludes(filepath.Join(root, "backend")); !strings.Contains(got, "\n/.env\n") {
		t.Fatalf("exclude = %q", got)
	}
	v.fork(e.ID, "work")
	for _, p := range []string{"frontend", "backend"} {
		if got := gitIn(t, filepath.Join(v.ws("work"), p), "branch", "--show-current"); got != "hutch/work" {
			t.Fatalf("%s is on %q", p, got)
		}
	}
	// Without a root repository, the first is the one.
	if st := v.status("work", ""); st.Branch != "hutch/work" || !slices.Equal(st.Repos, []string{"backend", "frontend"}) {
		t.Fatalf("status = %+v", st)
	}
	src, err := v.s.store.box("work")
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.s.forkEnvironment(t.Context(), api.ForkParams{ID: "copy", Environment: e.ID, Credentials: []string{"*"}}, src, io.Discard, io.Discard)
	if rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "copy of box work") {
		t.Fatalf("from box = %v", err)
	}
	// A fork of the box's disk branches every repository.
	w, err := v.s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.s.forkEnvironmentBox(t.Context(), w, src, api.ForkParams{Source: "work", ID: "disk"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"frontend", "backend"} {
		if got := gitIn(t, filepath.Join(v.ws("disk"), p), "branch", "--show-current"); got != "hutch/disk" {
			t.Fatalf("%s is on %q", p, got)
		}
	}
}

func TestNestedRepoNeverOverwritesFiles(t *testing.T) {
	v := newRepoVM(t, "app", "private")
	v.push("app", "private/keep.txt", "mine\n")
	e := v.environment("app", map[string]string{".": "app", "private": "private"})
	body := wantStatus(t, doHTTPJSON(t, http.MethodPost, v.url+"/v1/environments/app/template-build", v.token, map[string]any{}), http.StatusBadRequest, "build")
	if !strings.Contains(string(body), "private") {
		t.Fatalf("error = %s", body)
	}
	for _, c := range v.ran {
		if strings.Contains(c.argv, "git clone") && strings.Contains(c.argv, "/private.git") {
			t.Fatalf("cloned over the repository's own files: %s", c.argv)
		}
	}
	if _, err := v.s.store.box(e.Slug + "-template"); err == nil {
		t.Error("the half-made template box is still there")
	}
}

func TestRepositoriesAreDistinctAndNeverNull(t *testing.T) {
	_, err := normalizeRepos([]api.EnvironmentRepo{{Repo: "github.com/bob/app", Path: "."}, {Repo: "https://github.com/Bob/App.git", Path: "copy"}})
	if rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "twice") {
		t.Errorf("the same repository twice: %v", err)
	}
	s := newTestServer(t)
	e, err := s.addEnvironment(t.Context(), api.EnvironmentParams{Slug: "blank"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(e); !strings.Contains(string(raw), `"repos":[]`) {
		t.Errorf("an environment without repositories is %s, want repos []", raw)
	}
}

// cloned is the box of each clone run since it was last asked.
func (v *repoVM) cloned() (boxes []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, c := range v.ran {
		if strings.HasPrefix(c.argv, "git clone ") {
			boxes = append(boxes, c.box)
		}
	}
	v.ran = nil
	return boxes
}

// nothingLeft fails when environment e has a box or a version.
func (v *repoVM) nothingLeft(e api.Environment) {
	v.t.Helper()
	boxes, err := v.s.store.boxes()
	if err != nil {
		v.t.Fatal(err)
	}
	for _, b := range boxes {
		if b.Environment == e.ID {
			v.t.Errorf("box %s is left", b.ID)
		}
	}
	if templates, err := v.s.store.templates(e.ID); err != nil || len(templates) > 0 {
		v.t.Errorf("versions = %+v, %v", templates, err)
	}
}

// publish posts body and returns the status and the answer.
func (v *repoVM) publish(path string, body any) (int, string) {
	v.t.Helper()
	resp := doHTTPJSON(v.t, http.MethodPost, v.url+path, v.token, body)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		v.t.Error(err)
	}
	return resp.StatusCode, string(data)
}

func TestFirstPublishBuildsOnce(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	main, dev := map[string]string{}, map[string]string{}
	for _, name := range []string{"app", "lib"} {
		main[name] = gitIn(t, v.origin(name), "rev-parse", "main")
		tree := gitIn(t, v.origin(name), "rev-parse", "main^{tree}")
		dev[name] = gitIn(t, v.origin(name), "commit-tree", tree, "-p", "main", "-m", "dev")
		gitIn(t, v.origin(name), "branch", "dev", dev[name])
	}
	for _, tc := range []struct {
		slug  string
		repos map[string]string
		body  map[string]any
		want  map[string]string
	}{
		{"one", map[string]string{".": "app"}, map[string]any{}, map[string]string{".": main["app"]}},
		// As the CLI sends it.
		{"ref", map[string]string{".": "app"}, map[string]any{"ref": "dev", "vcpus": 0}, map[string]string{".": dev["app"]}},
		{"nested", map[string]string{".": "app", "docs/lib": "lib"}, map[string]any{"refs": map[string]string{"docs/lib": "dev"}}, map[string]string{".": main["app"], "docs/lib": dev["lib"]}},
		{"siblings", map[string]string{"web": "app", "api": "lib"}, map[string]any{}, map[string]string{"web": main["app"], "api": main["lib"]}},
		{"none", nil, map[string]any{}, map[string]string{}},
	} {
		e := v.environment(tc.slug, tc.repos)
		v.cloned()
		// The second publish has no template box either.
		for n := 1; n <= 2; n++ {
			got := v.template(tc.slug, tc.body)
			if got.Version != n || !maps.Equal(got.Commits, tc.want) {
				t.Fatalf("%s: v%d commits = %v, want %v", tc.slug, got.Version, got.Commits, tc.want)
			}
			if boxes := v.cloned(); !slices.Equal(boxes, slices.Repeat([]string{e.Slug + "-template"}, len(tc.repos))) {
				t.Fatalf("%s: cloned in %v", tc.slug, boxes)
			}
			for p, commit := range tc.want {
				if at := gitIn(t, filepath.Join(v.ws(got.Box), p), "rev-parse", "HEAD"); at != commit {
					t.Fatalf("%s: %s is at %s, want %s", tc.slug, p, at, commit)
				}
			}
		}
	}

	// The console's create flow, and a build alone.
	created := readBody[opDoneHTTPResponse](t, doHTTPJSON(t, http.MethodPost, v.url+"/v1/environments", v.token,
		map[string]any{"slug": "console", "mode": "publish", "ref": "dev", "repos": []api.EnvironmentRepo{{Repo: "github.com/acme/app", Path: "."}}}))
	if created.Template == nil || created.Template.Commits["."] != dev["app"] {
		t.Fatalf("created = %+v", created)
	}
	if boxes := v.cloned(); !slices.Equal(boxes, []string{"console-template"}) {
		t.Fatalf("console: cloned in %v", boxes)
	}
	v.environment("build", map[string]string{".": "app"})
	built := readBody[opDoneHTTPResponse](t, doHTTPJSON(t, http.MethodPost, v.url+"/v1/environments/build/template-build", v.token, map[string]any{"ref": "dev"}))
	if built.Commit != dev["app"] {
		t.Fatalf("build commit = %q", built.Commit)
	}
	if boxes := v.cloned(); !slices.Equal(boxes, []string{"build-template"}) {
		t.Fatalf("build: cloned in %v", boxes)
	}
}

func TestHTTPBuildReplacesFailedTemplate(t *testing.T) {
	v := newRepoVM(t, "app")
	e := v.environment("app", map[string]string{api.RootPath: "app"})
	id := templateBoxID(e)
	if err := v.s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxFailed, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := v.s.store.putMeta(id, boxMeta{environment: e.ID, kind: api.BoxTemplate}); err != nil {
		t.Fatal(err)
	}
	const route = "/v1/environments/app/"
	if code, body := v.publish(route+"template-publish", map[string]any{}); code != http.StatusConflict || !strings.Contains(body, "build app's template again") {
		t.Errorf("publish failed template = %d %s, want rebuild instructions", code, body)
	}
	resp := doHTTPJSON(t, http.MethodPost, v.url+route+"template-build", v.token, map[string]any{})
	var built opDoneHTTPResponse
	if err := json.Unmarshal(wantStatus(t, resp, http.StatusOK, "rebuild"), &built); err != nil {
		t.Fatal(err)
	}
	want := gitIn(t, v.origin("app"), "rev-parse", "main")
	if built.Box == nil || built.Box.ID != id || built.Box.State != api.BoxRunning || built.Commit != want {
		t.Fatalf("build = %+v, want running %s at %s", built, id, want)
	}
	if got := gitIn(t, v.ws(id), "rev-parse", "HEAD"); got != want {
		t.Fatalf("template HEAD = %s, want %s", got, want)
	}
}

// A first publish that stops before its checkout leaves nothing to clean up.
func TestFirstPublishStoppedEarly(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	e := v.environment("app", map[string]string{".": "app", "lib": "lib"})
	const backup = "/v1/environments/app/template-publish"
	for _, body := range []map[string]any{{"ref": "nope"}, {"refs": map[string]string{"lib": "nope"}}} {
		for _, path := range []string{backup, "/v1/environments/app/template-build"} {
			if code, got := v.publish(path, body); code == http.StatusOK || !strings.Contains(got, "could not resolve ref nope") {
				t.Fatalf("%s %v: %d %s", path, body, code, got)
			}
			v.nothingLeft(e)
		}
	}
	if code, got := v.publish("/v1/environments", map[string]any{"slug": "console", "mode": "publish", "ref": "nope", "repos": []api.EnvironmentRepo{{Repo: "github.com/acme/app", Path: "."}}}); !strings.Contains(got, "could not resolve ref nope") {
		t.Fatalf("create: %d %s", code, got)
	}
	console, err := v.s.lookupEnvironment("console")
	if err != nil {
		t.Fatal(err)
	}
	v.nothingLeft(console)

	// A ref whose code tracks the path another repository is cloned to.
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", v.origin("app"), "w")
	work = filepath.Join(work, "w")
	gitIn(t, work, "checkout", "-q", "-b", "tracks-lib")
	if err := os.MkdirAll(filepath.Join(work, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "lib", "mine"), []byte("root's"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "lib")
	gitIn(t, work, "commit", "-qm", "track lib")
	gitIn(t, work, "push", "-q", "origin", "tracks-lib")
	if code, got := v.publish(backup, map[string]any{"ref": "tracks-lib"}); code == http.StatusOK || !strings.Contains(got, "the repository at . tracks lib") {
		t.Fatalf("a ref that tracks lib: %d %s", code, got)
	}
	v.nothingLeft(e)

	// A repository that can't be cloned.
	away := v.origin("lib") + ".away"
	if err := os.Rename(v.origin("lib"), away); err != nil {
		t.Fatal(err)
	}
	if code, got := v.publish(backup, map[string]any{}); code == http.StatusOK || !strings.Contains(got, "clone") {
		t.Fatalf("no origin: %d %s", code, got)
	}
	v.nothingLeft(e)
	if err := os.Rename(away, v.origin("lib")); err != nil {
		t.Fatal(err)
	}

	// Canceled while it clones.
	cloning := make(chan struct{})
	var once sync.Once
	v.mu.Lock()
	v.hold = func(ctx context.Context, p api.ExecParams) {
		if len(p.Argv) > 1 && p.Argv[1] == "clone" {
			once.Do(func() { close(cloning) })
			<-ctx.Done()
		}
	}
	v.mu.Unlock()
	answered := make(chan string)
	go func() {
		_, got := v.publish(backup, map[string]any{})
		answered <- got
	}()
	<-cloning
	v.s.ops.mu.Lock()
	var running []string
	for id, o := range v.s.ops.ops {
		if o.snapshot().State == api.OperationRunning {
			running = append(running, id)
		}
	}
	v.s.ops.mu.Unlock()
	if len(running) != 1 {
		t.Fatalf("running = %v", running)
	}
	if _, err := v.s.cancelOp(t.Context(), running[0], false); err != nil {
		t.Fatal(err)
	}
	if got := <-answered; !strings.Contains(got, "cancel") {
		t.Fatalf("canceled: %s", got)
	}
	v.nothingLeft(e)
	v.mu.Lock()
	v.hold = nil
	v.mu.Unlock()
	v.template("app", map[string]any{})
}

// A build that fails after its checkout leaves its box, and the next publish
// takes the code there is then. A version records what was checked out, though
// origin has moved by the time it's made.
func TestFirstPublishRetriedAndOvertaken(t *testing.T) {
	v := newRepoVM(t, "app")
	e := v.environment("app", map[string]string{".": "app"})
	recipe := func(script string) {
		t.Helper()
		if _, err := v.s.store.editRecipe(e.ID, "test", func(files map[string][]byte) error {
			files["on-create.sh"] = []byte(script)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	recipe("test -e fixed\n")
	if code, got := v.publish("/v1/environments/app/template-publish", map[string]any{}); code == http.StatusOK || !strings.Contains(got, "left running to look into") {
		t.Fatalf("failing build: %d %s", code, got)
	}
	if _, err := v.s.store.box("app-template"); err != nil {
		t.Fatalf("the failed build's box: %v", err)
	}
	head := v.push("app", "fixed", "")
	if got := v.template("app", map[string]any{}); got.Commits["."] != head {
		t.Fatalf("retried: %v, want %s", got.Commits, head)
	}

	tree := gitIn(t, v.origin("app"), "rev-parse", "main^{tree}")
	next := gitIn(t, v.origin("app"), "commit-tree", tree, "-p", "main", "-m", "next")
	recipe(fmt.Sprintf("git --git-dir='%s' update-ref refs/heads/main %s\n", v.origin("app"), next))
	got := v.template("app", map[string]any{})
	if now := gitIn(t, v.origin("app"), "rev-parse", "main"); now != next || got.Commits["."] != head {
		t.Fatalf("overtaken: recorded %v, built %s, origin %s", got.Commits, head, now)
	}
	if raw, err := v.s.store.templateParams(e.ID, got.Version); err != nil || !strings.Contains(raw, head) {
		t.Fatalf("params = %q, %v", raw, err)
	}
}
