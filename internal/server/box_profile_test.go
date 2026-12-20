package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// moveBoxes is a worker whose boxes have real home directories, with the
// profiles work (logins of Claude and Codex, and an OpenCode key) and personal
// (Claude's only).
type moveBoxes struct {
	*boxHomes
	s      *Server
	env    map[string]string // the environment file last written, by box
	ops    []guestproto.ThreadOp
	failAt string // a box.files path that can't be written
	// stopped is the boxes told to stop another profile's agent servers.
	stopped []string
}

func newMoveBoxes(t *testing.T) *moveBoxes {
	m := &moveBoxes{boxHomes: newBoxHomes(t), s: newTestServer(t), env: map[string]string{}}
	serveWorkerWithStreams(t, m.s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxExec:         m.exec,
		api.BoxFiles:        m.files,
		api.BoxWake: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			b, err := m.s.store.box(p.ID)
			b.State = api.BoxRunning
			return b, err
		},
		api.BoxThreadOp: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			_ = json.Unmarshal(raw, &p)
			m.ops = append(m.ops, p.Op)
			return &guestproto.ThreadStatus{N: cmp.Or(p.Op.N, 9)}, nil
		},
	}, nil)
	for _, p := range []string{"work", "personal"} {
		if _, err := m.s.createProfile(t.Context(), api.ProfileParams{Name: p}); err != nil {
			t.Fatal(err)
		}
	}
	m.login(t, "work", "claude", map[string]string{
		"~/.claude/.credentials.json": `{"claudeAiOauth":{"accessToken":"sk-ant-oat01-work-access-0001","refreshToken":"sk-ant-ort01-work-refresh-0001"}}`,
		"~/.claude.json":              `{"oauthAccount":{"emailAddress":"me@acme.example","org":"Acme"},"userID":"acme-user"}`,
	})
	m.login(t, "work", "codex", map[string]string{"~/.codex/auth.json": `{"tokens":{"access_token":"made-up-access","refresh_token":"made-up-refresh"}}`})
	m.login(t, "personal", "claude", map[string]string{
		"~/.claude/.credentials.json": `{"claudeAiOauth":{"accessToken":"sk-ant-oat01-personal-access-1","refreshToken":"sk-ant-ort01-personal-refresh-1"}}`,
		"~/.claude.json":              `{"oauthAccount":{"emailAddress":"me@example.com"}}`,
	})
	if err := m.s.storeProviderKey(t.Context(), "work", "anthropic", "sk-ant-work-key-00001", []string{"api.anthropic.com"}); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *moveBoxes) login(t *testing.T, profile, adapter string, content map[string]string) {
	t.Helper()
	set, err := m.s.adapters()
	if err != nil {
		t.Fatal(err)
	}
	var files []guestproto.File
	for _, p := range slices.Sorted(maps.Keys(content)) {
		files = append(files, guestproto.File{Path: p, Mode: 0o600, Data: []byte(content[p])})
	}
	data, _ := json.Marshal(files)
	if _, _, err := m.s.store.putLayerPart(loginFilesPart(profile, adapter), -1, data); err != nil {
		t.Fatal(err)
	}
	if err := m.s.syncSecrets(profile, set[adapter], files); err != nil {
		t.Fatal(err)
	}
}

// box makes a box in work, with its logins written.
func (m *moveBoxes) box(t *testing.T, id string, creds ...string) {
	t.Helper()
	githubBox(t, m.s, id, "", api.BoxRunning, creds...)
	w, err := m.s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.s.applyUserLayer(t.Context(), w, id, creds); err != nil {
		t.Fatal(err)
	}
}

func (m *moveBoxes) state(t *testing.T, id string, state api.BoxState) {
	t.Helper()
	b, err := m.s.store.box(id)
	if err != nil {
		t.Fatal(err)
	}
	b.State = state
	if err := m.s.store.putBox(b); err != nil {
		t.Fatal(err)
	}
}

func (m *moveBoxes) exec(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
	var p api.ExecParams
	_ = json.Unmarshal(raw, &p)
	if p.User == "root" {
		if len(p.Argv) > 5 {
			m.env[p.ID] = p.Argv[5]
		}
		return rpc.ExitCode(0), nil
	}
	if p.Argv[len(p.Argv)-1] == stopServersScript { // never for real: it kills processes
		m.stopped = append(m.stopped, p.ID)
		return rpc.ExitCode(0), nil
	}
	if len(p.Argv) >= 4 && p.Argv[0] == "bash" && p.Argv[1] == "-o" { // background sign-in model listing
		return rpc.ExitCode(0), nil
	}
	if len(p.Argv) < 4 { // which command there is
		return rpc.ExitCode(0), nil
	}
	got, err := m.run(p.ID, p.Argv...)
	if err != nil {
		m.t.Errorf("%q in %s: %v: %s", p.Argv, p.ID, err, got)
	}
	stdout, _ := out.Writers()
	_, _ = stdout.Write([]byte(got))
	return rpc.ExitCode(0), nil
}

func (m *moveBoxes) files(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.FilesParams
	_ = json.Unmarshal(raw, &p)
	for _, f := range p.Files.Files {
		rel, ok := strings.CutPrefix(f.Path, "~/")
		if !ok {
			continue
		}
		if f.Path == m.failAt {
			return nil, errors.New("disk full")
		}
		path := filepath.Join(m.home(p.ID), rel)
		if f.Merge {
			var base, patch map[string]any
			cur, _ := os.ReadFile(path)
			_ = json.Unmarshal(cur, &base)
			if json.Unmarshal(f.Data, &patch) != nil {
				continue // a TOML seed
			}
			f.Data, _ = json.Marshal(mergeMaps(base, patch))
		}
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, f.Data, 0o600); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// mergeMaps merges as hutch-guest does.
func mergeMaps(base, patch map[string]any) map[string]any {
	if base == nil {
		base = map[string]any{}
	}
	for k, v := range patch {
		if pm, ok := v.(map[string]any); ok {
			if bm, ok := base[k].(map[string]any); ok {
				v = mergeMaps(bm, pm)
			}
		}
		base[k] = v
	}
	return base
}

func (m *moveBoxes) read(id, path string) string {
	data, _ := os.ReadFile(filepath.Join(m.home(id), path))
	return string(data)
}

func (m *moveBoxes) write(t *testing.T, id, path, data string) {
	t.Helper()
	p := filepath.Join(m.home(id), path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (m *moveBoxes) move(t *testing.T, id, profile string) (api.BoxProfileResult, error) {
	t.Helper()
	res, err := m.s.setBoxProfile(t.Context(), api.BoxProfileParams{ID: id, Profile: profile}, nil)
	r, _ := res.(api.BoxProfileResult)
	return r, err
}

func (m *moveBoxes) placeholder(t *testing.T, profile, adapter string) string {
	t.Helper()
	secs, err := m.s.loginSecrets(profile, adapter)
	if err != nil || len(secs) == 0 {
		t.Fatalf("%s's %s login: %v, %v", profile, adapter, secs, err)
	}
	return secs[0].Placeholders[0]
}

// wantPersonal checks a box holds personal's logins and nothing of work's.
func (m *moveBoxes) wantPersonal(t *testing.T, id string) {
	t.Helper()
	creds, account := m.read(id, ".claude/.credentials.json"), m.read(id, ".claude.json")
	if !strings.Contains(creds, m.placeholder(t, "personal", "claude")) || strings.Contains(creds, m.placeholder(t, "work", "claude")) {
		t.Errorf("%s's Claude login = %s", id, creds)
	}
	if !strings.Contains(account, "me@example.com") || strings.Contains(strings.ToLower(account), "acme") {
		t.Errorf("%s's Claude account = %s", id, account)
	}
	if got := m.read(id, ".codex/auth.json"); got != "" {
		t.Errorf("%s still has work's Codex login: %s", id, got)
	}
	if strings.Contains(m.env[id], "ANTHROPIC_API_KEY") {
		t.Errorf("%s still has work's key in its environment: %s", id, m.env[id])
	}
}

func TestMoveRunningBox(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "b1", "work:*")
	m.write(t, "b1", ".gemini/antigravity-cli/antigravity-oauth-token", `{"access_token":"by-hand"}`)
	if !strings.Contains(m.read("b1", ".claude.json"), "hasCompletedOnboarding") || !strings.Contains(m.env["b1"], "ANTHROPIC_API_KEY") {
		t.Fatalf("setup: %s, %s", m.read("b1", ".claude.json"), m.env["b1"])
	}
	// What you changed in the box since it was made.
	m.write(t, "b1", ".claude/settings.json", `{"mine":true}`)
	m.write(t, "b1", ".codex/auth.json", `{"another_format":"by-hand"}`)
	if err := m.s.store.setThreads("b1", []api.Thread{
		{Box: "b1", N: 1, Agent: "claude", State: api.ThreadWorking},
		{Box: "b1", N: 2, Title: "bash"},
		{Box: "b1", N: 3, Agent: "codex", State: api.ThreadExited},
	}); err != nil {
		t.Fatal(err)
	}
	old := m.placeholder(t, "work", "claude")
	if got := swapped(t, m.s, "b1", old); got == old {
		t.Fatal("work's login doesn't work before the move")
	}

	res, err := m.move(t, "b1", "personal")
	if err != nil {
		t.Fatal(err)
	}
	if res.Profile != "personal" || res.Asleep || len(res.Restart) != 1 || res.Restart[0].N != 1 {
		t.Errorf("result = %+v, want terminal 1 to restart", res)
	}
	if got := m.read("b1", ".codex/auth.json"); !strings.Contains(got, "by-hand") {
		t.Errorf("a login made by hand, in a form Hutch doesn't know, is gone: %q", got)
	}
	m.write(t, "b1", ".codex/auth.json", "")
	m.wantPersonal(t, "b1")
	if got := swapped(t, m.s, "b1", old); got != old {
		t.Errorf("work's placeholder is still swapped, for %s", got)
	}
	if now := m.placeholder(t, "personal", "claude"); swapped(t, m.s, "b1", now) == now {
		t.Error("personal's placeholder isn't swapped")
	}
	if got := m.read("b1", ".claude/settings.json"); got != `{"mine":true}` {
		t.Errorf("your settings = %s", got)
	}
	if got := m.read("b1", ".claude.json"); !strings.Contains(got, "hasCompletedOnboarding") {
		t.Errorf("Claude's other settings are gone: %s", got)
	}
	if got := m.read("b1", ".gemini/antigravity-cli/antigravity-oauth-token"); !strings.Contains(got, "by-hand") {
		t.Errorf("a login made by hand is gone: %q", got)
	}
}

// A box keeps which logins it's granted; only their profile changes.
func TestMoveKeepsGrants(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "b1", "work:codex", "work:gh")
	if _, err := m.move(t, "b1", "personal"); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.s.store.boxCredentials("b1"); !slices.Equal(got, []string{"personal:codex", "personal:gh"}) {
		t.Fatalf("grants = %v", got)
	}
	if got := m.read("b1", ".claude/.credentials.json"); got != "" {
		t.Errorf("a login it isn't granted: %s", got)
	}
	// A provider picked for work can't bring work back.
	if err := m.s.addGrant(t.Context(), "b1", "work:provider/x"); rpc.KindOf(err) != rpc.Conflict {
		t.Errorf("a grant of the first profile = %v", err)
	}
}

func TestMoveSleepingBox(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "b1", "work:*")
	if err := m.s.store.setThreads("b1", []api.Thread{{Box: "b1", N: 1, Agent: "claude", State: api.ThreadWaiting}}); err != nil {
		t.Fatal(err)
	}
	m.state(t, "b1", api.BoxAsleep)
	before := m.read("b1", ".claude/.credentials.json")
	res, err := m.move(t, "b1", "personal")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := m.s.store.box("b1")
	if !res.Asleep || len(res.Restart) != 1 || b.State != api.BoxAsleep || m.read("b1", ".claude/.credentials.json") != before {
		t.Fatalf("result = %+v, box is %s", res, b.State)
	}
	if old := m.placeholder(t, "work", "claude"); swapped(t, m.s, "b1", old) != old {
		t.Error("work's placeholder is still swapped")
	}
	if _, err := m.s.awake(t.Context(), "b1"); err != nil {
		t.Fatal(err)
	}
	m.wantPersonal(t, "b1")
}

// A move that can't write the box's files leaves it in the new profile, with
// nothing of the first one working; the same move again, or a wake, finishes.
func TestMoveFailsPartWay(t *testing.T) {
	for _, finish := range []string{"again", "wake"} {
		for _, path := range []string{"~/.claude.json", "~/.claude/.credentials.json"} {
			t.Run(finish+" "+filepath.Base(path), func(t *testing.T) {
				m := newMoveBoxes(t)
				m.box(t, "b1", "work:*")
				m.failAt = path
				if _, err := m.move(t, "b1", "personal"); err == nil || !strings.Contains(err.Error(), "disk full") || !strings.Contains(err.Error(), "is in profile personal now") {
					t.Fatalf("move = %v", err)
				}
				if got := m.s.boxProfile("b1"); got != "personal" {
					t.Fatalf("profile = %q", got)
				}
				for _, a := range []string{"claude", "codex"} {
					if old := m.placeholder(t, "work", a); swapped(t, m.s, "b1", old) != old {
						t.Errorf("work's %s login still works", a)
					}
				}
				m.failAt = ""
				if finish == "again" {
					if _, err := m.move(t, "b1", "personal"); err != nil {
						t.Fatal(err)
					}
				} else {
					m.state(t, "b1", api.BoxAsleep)
					if _, err := m.s.awake(t.Context(), "b1"); err != nil {
						t.Fatal(err)
					}
				}
				m.wantPersonal(t, "b1")
			})
		}
	}
}

func TestMoveRefused(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "b1", "work:*")
	m.box(t, "bare")
	m.box(t, "tpl", "work:*")
	if err := m.s.store.putMeta("tpl", boxMeta{kind: api.BoxTemplate}); err != nil {
		t.Fatal(err)
	}
	// A running box whose machine is away isn't moved by half.
	if err := m.s.store.ensureWorker("w2", "away"); err != nil {
		t.Fatal(err)
	}
	if err := m.s.store.putBox(api.Box{ID: "far", Worker: "w2", State: api.BoxRunning, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := m.s.store.setBoxCredentials("far", []string{"work:*"}); err != nil {
		t.Fatal(err)
	}
	// As when it's deleted between the choice and the move.
	if _, err := m.s.createProfile(t.Context(), api.ProfileParams{Name: "gone"}); err != nil {
		t.Fatal(err)
	}
	if err := m.s.removeProfile(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ box, profile, want string }{
		{"b1", "gone", "no credential profile"},
		{"b1", " ", "profile is required"},
		{"bare", "personal", "made without logins"},
		{"tpl", "personal", "template box"},
		{"far", "personal", "offline"},
		{"nobody", "personal", "nobody"},
	} {
		before, _ := m.s.store.boxCredentials(tc.box)
		if _, err := m.move(t, tc.box, tc.profile); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s to %q = %v, want %q", tc.box, tc.profile, err, tc.want)
		}
		if after, _ := m.s.store.boxCredentials(tc.box); !slices.Equal(after, before) {
			t.Errorf("%s's grants went from %v to %v", tc.box, before, after)
		}
	}
	if got := m.read("b1", ".claude/.credentials.json"); !strings.Contains(got, m.placeholder(t, "work", "claude")) {
		t.Errorf("b1 lost its login: %s", got)
	}
}

// A profile deleted while a box moves to it: either the move or the deletion is
// refused, so no box is left in a profile that isn't there.
func TestMoveWhileProfileDeleted(t *testing.T) {
	m := newMoveBoxes(t)
	for range 20 {
		githubBox(t, m.s, "b1", "", api.BoxAsleep, "work:*")
		if _, err := m.s.createProfile(t.Context(), api.ProfileParams{Name: "brief"}); err != nil {
			t.Fatal(err)
		}
		removed := make(chan error, 1)
		go func() { removed <- m.s.removeProfile(context.Background(), "brief") }()
		_, moveErr := m.move(t, "b1", "brief")
		rmErr := <-removed
		if (moveErr == nil) == (rmErr == nil) {
			t.Fatalf("move = %v, deletion = %v", moveErr, rmErr)
		}
		want := "work"
		if moveErr == nil {
			want = "brief"
		}
		if got := m.s.boxProfile("b1"); got != want {
			t.Fatalf("box is in %q, want %q", got, want)
		}
		githubBox(t, m.s, "b1", "", api.BoxAsleep, "work:*")
		if rmErr != nil {
			if err := m.s.removeProfile(t.Context(), "brief"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestBoxProfileHTTP(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "b1", "work:*")
	put := func(scopes ...string) *httptest.ResponseRecorder {
		t.Helper()
		tok, err := m.s.createToken(api.TokenCreateParams{Name: "t", Scopes: scopes})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPut, "/v1/boxes/b1/profile", strings.NewReader(`{"profile":"personal"}`))
		req.Host = "127.0.0.1"
		req.Header.Set("Authorization", "Bearer "+tok.Secret)
		rec := httptest.NewRecorder()
		m.s.HTTPHandler().ServeHTTP(rec, req)
		return rec
	}
	if rec := put("boxes:write", "exec"); rec.Code != http.StatusForbidden || m.s.boxProfile("b1") != "work" {
		t.Fatalf("without admin: %d %s", rec.Code, rec.Body)
	}
	rec := put("admin")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"restart":[]`) || m.s.boxProfile("b1") != "personal" {
		t.Fatalf("with admin: %d %s", rec.Code, rec.Body)
	}
}

// A running agent is only restarted when asked: on its conversation picker, in a
// new terminal, with the box's logins as they are now.
func TestRestartThread(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "b1", "work:*")
	if err := m.s.store.setThreads("b1", []api.Thread{{Box: "b1", N: 4, Agent: "claude", Autonomy: "full", Title: "Fix the tests", State: api.ThreadWorking}}); err != nil {
		t.Fatal(err)
	}
	resume := func(restart bool) api.Thread {
		t.Helper()
		m.ops = nil
		raw, _ := json.Marshal(api.ThreadTarget{Box: "b1", N: 4, Restart: restart})
		th, err := m.s.threadResume(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return th.(api.Thread)
	}
	if th := resume(false); th.N != 4 || len(m.ops) != 1 || m.ops[0].Op != guestproto.ThreadResume {
		t.Fatalf("plain resume = %+v, %+v", th, m.ops)
	}
	// Claude doesn't see OpenCode's key, as in a new terminal.
	want := "env -u ANTHROPIC_API_KEY claude --resume --dangerously-skip-permissions"
	if got := strings.Join(m.ops[0].Argv, " "); got != want {
		t.Errorf("resumed %q, want %q", got, want)
	}
	th := resume(true)
	if th.N != 9 || len(m.ops) != 2 || m.ops[0].Op != guestproto.ThreadNew || m.ops[1].Op != guestproto.ThreadRm || m.ops[1].N != 4 {
		t.Fatalf("restart = %+v, %+v", th, m.ops)
	}
	if got := strings.Join(m.ops[0].Argv, " "); got != want || m.ops[0].Prompt != "Fix the tests" {
		t.Errorf("restarted %q titled %q", got, m.ops[0].Prompt)
	}
	if b, _ := m.s.store.box("b1"); len(b.Threads) != 1 || b.Threads[0].N != 9 {
		t.Errorf("threads = %+v", b.Threads)
	}
}

// Claude Code empties its tokens once they're refused: what's left of the login
// goes as well, on a move to a profile without one.
func TestMoveDropsEmptiedLogin(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "b1", "work:*")
	m.write(t, "b1", ".claude/.credentials.json", `{"claudeAiOauth":{"accessToken":"","refreshToken":""},"mcpOAuth":{"mine":1}}`)
	if _, err := m.s.createProfile(t.Context(), api.ProfileParams{Name: "bare"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.move(t, "b1", "bare"); err != nil {
		t.Fatal(err)
	}
	if got := m.read("b1", ".claude/.credentials.json"); strings.Contains(got, "claudeAiOauth") || !strings.Contains(got, "mine") {
		t.Errorf("Claude's credentials = %s", got)
	}
	if got := m.read("b1", ".claude.json"); strings.Contains(got, "acme") || !strings.Contains(got, "hasCompletedOnboarding") {
		t.Errorf("Claude's account = %s", got)
	}
}

// Codex and OpenCode leave a server running with the login it started with, so
// processes carry their profile's ID, and starting either agent checks it.
func TestAgentServersOfOtherProfile(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "b1", "work:*")
	id := func() string {
		_, rest, _ := strings.Cut(m.env["b1"], "HUTCH_PROFILE_ID=")
		v, _, _ := strings.Cut(rest, "\n")
		return v
	}
	work := id()
	if _, err := m.s.updateProfile(t.Context(), api.ProfileParams{Name: "work", Rename: "job"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.move(t, "b1", "job"); err != nil || id() != work || work == "" {
		t.Fatalf("renamed profile's ID = %q, want %q (%v)", id(), work, err)
	}
	if _, err := m.move(t, "b1", "personal"); err != nil || id() == work {
		t.Fatalf("ID after the move = %q (%v)", id(), err)
	}
	for agent, want := range map[string]int{"claude": 0, "codex": 1, "opencode": 1} {
		m.stopped = nil
		raw, _ := json.Marshal(api.ThreadParams{Box: "b1", Agent: agent})
		if _, err := m.s.threadNew(t.Context(), raw, nil); err != nil {
			t.Fatal(err)
		}
		if len(m.stopped) != want {
			t.Errorf("starting %s checked for old servers %d times, want %d", agent, len(m.stopped), want)
		}
	}
}

// A fork's files can be older than its source's grants, as with a snapshot
// taken before the source moved: they're told by what they hold.
func TestDropOtherLogins(t *testing.T) {
	m := newMoveBoxes(t)
	m.box(t, "b1", "work:*")
	w, err := m.s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.s.dropOtherLogins(t.Context(), w, "b1", []string{"work:*"}); err != nil || m.read("b1", ".codex/auth.json") == "" {
		t.Fatalf("its own profile's login is gone: %v", err)
	}
	if err := m.s.dropOtherLogins(t.Context(), w, "b1", []string{"personal:*"}); err != nil {
		t.Fatal(err)
	}
	left := m.read("b1", ".claude/.credentials.json") + m.read("b1", ".claude.json") + m.read("b1", ".codex/auth.json")
	if strings.Contains(left, "hutch") || strings.Contains(strings.ToLower(left), "acme") {
		t.Fatalf("left of work's logins: %s", left)
	}
	if !keys.IsPlaceholder(m.placeholder(t, "work", "codex")) || keys.IsPlaceholder("sk-ant-oat01-made-up") {
		t.Error("IsPlaceholder")
	}
}

// OpenCode keeps its login in a database: a box that lost the login file is
// logged out of it when OpenCode next starts, once.
func TestOpenCodeLogsOutWithoutFile(t *testing.T) {
	h := newBoxHomes(t)
	home := h.home("b1")
	if err := os.WriteFile(filepath.Join(h.bin, "opencode"), []byte("#!"+filepath.Join(h.bin, "sh")+"\necho \"$@\" >> \"$HOME/calls\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	imported := filepath.Join(home, ".config/hutch/opencode-auth.json.imported")
	if err := os.MkdirAll(filepath.Dir(imported), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imported, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if out, err := h.run("b1", "sh", "-c", openCodeImportScript); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if calls, _ := os.ReadFile(filepath.Join(home, "calls")); string(calls) != "auth logout openai "+openCodeLoginID+"\n" {
		t.Errorf("opencode ran %q", calls)
	}
}
