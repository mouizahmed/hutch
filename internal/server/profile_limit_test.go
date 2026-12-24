package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const (
	limitEnvironment = "github.com/acme/app"
	limitCommit      = "0123456789abcdef0123456789abcdef01234567" // origin's HEAD
)

// limitServer is a machine with the credential profiles default and work, a
// environment with a template version, and for each of the two a box and an environment
// box on it ("on-work", "live-work"), next to "bare" with no logins.
type limitServer struct {
	*Server
	url    string
	key    string // idempotency key post sends, "" for none
	mu     sync.Mutex
	made   []string // boxes booted, forked, checkpointed or removed
	onBoot func()
	recipe string // the .hutch files at limitCommit; hutch.toml says credentials = []
}

func newLimitServer(t *testing.T) *limitServer {
	t.Helper()
	s := &limitServer{Server: newTestServer(t)}
	touched := func(raw json.RawMessage) api.Box {
		var p api.IDParams
		_ = json.Unmarshal(raw, &p)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.made = append(s.made, p.ID)
		return api.Box{ID: p.ID, State: api.BoxRunning, Image: "ubuntu", Created: time.Now().UTC()}
	}
	box := func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) { return touched(raw), nil }
	serveWorkerWithStreams(t, s.Server, "w1", api.Worker{ID: "w1", Name: "m1", Online: true, CPUs: 64, MemMiB: 65536}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			b := touched(raw)
			if s.onBoot != nil {
				s.onBoot()
			}
			return b, nil
		},
		api.BoxFork:         box,
		api.BoxSnapshot:     box,
		api.BoxRm:           box,
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxFiles:        func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxSleep:        box,
		api.ImageBuild:      func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return api.Image{Name: "img"}, nil },
		api.BoxRename: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.RenameParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.NewID, State: api.BoxAsleep, Created: time.Now().UTC()}, nil
		},
		api.BoxThreadOp: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return &guestproto.ThreadStatus{N: 1}, nil
		},
		api.BoxExec: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			_ = json.Unmarshal(raw, &p)
			stdout, _ := out.Writers()
			switch argv := strings.Join(p.Argv, " "); {
			case strings.Contains(argv, "refs/remotes/origin/HEAD"):
				_, _ = io.WriteString(stdout, limitCommit)
			case strings.HasPrefix(argv, "git ls-tree"):
				_, _ = io.WriteString(stdout, s.recipe)
			case strings.HasPrefix(argv, "git show"):
				_, _ = io.WriteString(stdout, "credentials = []\n")
			case strings.HasSuffix(argv, guestproto.InitStatusPath):
				_, _ = io.WriteString(stdout, "[]")
			}
			return rpc.ExitCode(0), nil
		},
	}, rpc.Streams{api.BoxExecIn: func(_ context.Context, _ json.RawMessage, conn net.Conn) error { return conn.Close() }})

	if _, err := s.createProfile(t.Context(), api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addTestEnvironment(limitEnvironment, "app"); err != nil {
		t.Fatal(err)
	}
	put := func(id string, state api.BoxState, meta boxMeta, creds ...string) {
		t.Helper()
		err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: state, Generation: 1, VCPUs: 1, MemMiB: 512, Created: time.Now().UTC()})
		if err == nil {
			err = s.store.putMeta(id, meta)
		}
		if err == nil {
			err = s.store.setBoxCredentials(id, append([]string{}, creds...))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	put("app-v1", api.BoxAsleep, boxMeta{environment: limitEnvironment, kind: api.BoxVersion}, "default:*")
	put("app-template", api.BoxAsleep, boxMeta{environment: limitEnvironment, kind: api.BoxTemplate}, "default:*")
	put("bare", api.BoxAsleep, boxMeta{})
	for _, p := range []string{"default", "work"} {
		put("on-"+p, api.BoxAsleep, boxMeta{}, p+":*")
		put("live-"+p, api.BoxRunning, boxMeta{environment: limitEnvironment}, p+":*")
	}
	if err := s.store.addTemplate(api.Template{Environment: limitEnvironment, Version: 1, Box: "app-v1", VCPUs: 1, MemMiB: 512, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	s.url = ts.URL
	return s
}

func (s *limitServer) token(t *testing.T, profiles []string, scopes ...string) api.TokenCreateResult {
	t.Helper()
	if len(scopes) == 0 {
		scopes = []string{"boxes:read", "boxes:write", "exec", "run", "logins"}
	}
	tok, err := s.createToken(api.TokenCreateParams{Name: "t", Scopes: scopes, Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// post sends a request, and returns its status and body.
func (s *limitServer) post(t *testing.T, secret, path string, body any) (int, string) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.url+path, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	if s.key != "" {
		req.Header.Set(idempotencyKeyHeader, s.key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// tool calls an MCP tool over HTTP, and returns what it said and whether it failed.
func (s *limitServer) tool(t *testing.T, secret, name string, args any) (string, bool) {
	t.Helper()
	status, body := s.post(t, secret, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil || status != http.StatusOK || len(resp.Result.Content) == 0 {
		t.Fatalf("%s: %d %s", name, status, body)
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

const refusedWork = `this token can't use credential profile "work"`

// A token limited to default is refused every box that would take work's
// logins, however the profile was chosen, over /v1 and MCP, before anything is
// made, checkpointed or replaced.
func TestTokenProfileLimitRefusals(t *testing.T) {
	type m = map[string]any
	all := []string{"*"}
	type request struct {
		path string // /v1 path
		body m
		tool string // MCP tool, when there is one
		args m      // its arguments, when not body
	}
	create := func(body m) []request {
		dry := m{"dry_run": true}
		for k, v := range body {
			dry[k] = v
		}
		out := []request{{path: "/v1/boxes", body: body, tool: "hutch_create_box"}}
		if body["environment"] != nil || body["from_box"] != nil {
			out = append(out, request{path: "/v1/boxes", body: dry, tool: "hutch_create_box"})
		}
		return out
	}
	run := func(body m) request {
		body["command"] = "true"
		return request{path: "/v1/run", body: body, tool: "hutch_run_once"}
	}
	fork := func(box string, body m) []request {
		args := m{"box": box}
		for k, v := range body {
			args[k] = v
		}
		return []request{
			{path: "/v1/boxes/" + box + "/fork", body: body, tool: "hutch_fork_box", args: args},
			{path: "/v1/snapshots/" + box + "@1/fork", body: body},
		}
	}
	scratch := slices.Concat(create(m{"image": "ubuntu", "credentials": all}), create(m{"credentials": []string{"claude"}}),
		[]request{run(m{"image": "ubuntu", "credentials": all})})
	inEnvironment := slices.Concat(create(m{"environment": limitEnvironment, "credentials": all}), []request{
		{path: "/v1/environments/app/template-box", body: m{}},
		{path: "/v1/environments/app/template-build", body: m{}},
		{path: "/v1/environments/app/template-snapshot", body: m{}},
	})

	for _, tc := range []struct {
		name     string
		choose   func(*limitServer) error
		requests []request
	}{
		{"named", nil, slices.Concat(
			create(m{"image": "ubuntu", "credentials": all, "profile": "work"}),
			create(m{"environment": limitEnvironment, "credentials": all, "profile": "work"}),
			create(m{"from": "on-default", "credentials": all, "profile": "work"}),
			create(m{"from_box": "live-default", "credentials": all, "profile": "work"}),
			[]request{run(m{"image": "ubuntu", "credentials": all, "profile": "work"})},
			fork("on-default", m{"credentials": all, "profile": "work"}),
			// The box is granted the provider its thread names.
			create(m{"image": "ubuntu", "profile": "work", "thread": m{"agent": "claude", "provider": "gw"}}),
			[]request{{path: "/v1/environments", body: m{"repos": []map[string]any{{"repo": "github.com/acme/new"}}, "profile": "work"}}},
		)},
		{"fork source", nil, slices.Concat(
			create(m{"from": "on-work", "credentials": all}),
			create(m{"from_box": "live-work", "credentials": all}),
			[]request{run(m{"from": "on-work", "credentials": all})},
			fork("on-work", m{"credentials": all}),
			fork("live-work", m{"credentials": all}),
		)},
		{"environment", func(s *limitServer) error {
			_, err := s.setEnvironmentProfile(limitEnvironment, "work")
			return err
		}, inEnvironment},
		{"GitHub account", func(s *limitServer) error {
			return s.changeGitHub(func(c *githubAccounts) error {
				c.Main = "acme-bot"
				c.Accounts = []githubAccount{{GitHubAccount: api.GitHubAccount{Login: "acme-bot", Profile: "work"}}}
				_, err := s.store.db.Exec(`UPDATE environments SET github = 'acme-bot'`)
				return err
			})
		}, slices.Concat(scratch, inEnvironment)},
		{"default", func(s *limitServer) error {
			_, err := s.setDefaultProfile("work")
			return err
		}, slices.Concat(scratch, inEnvironment, []request{
			// A box with no logins gets its provider from the default profile.
			{path: "/v1/boxes/bare/threads", body: m{"agent": "claude", "provider": "gw"}},
			{path: "/v1/boxes/bare/run", body: m{"agent": "claude", "provider": "gw", "prompt": "hi"}, tool: "hutch_run_agent",
				args: m{"box": "bare", "agent": "claude", "provider": "gw", "prompt": "hi"}},
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLimitServer(t)
			if tc.choose != nil {
				if err := tc.choose(s); err != nil {
					t.Fatal(err)
				}
			}
			// No template box, so the template endpoints have one to make.
			if err := s.store.deleteBox("app-template", "test"); err != nil {
				t.Fatal(err)
			}
			tok := s.token(t, []string{"default"}).Secret
			s.key = "k1"
			for _, r := range tc.requests {
				// Twice with one key: a refusal isn't kept as the key's result.
				for range 2 {
					status, body := s.post(t, tok, r.path, r.body)
					if status != http.StatusForbidden || !strings.Contains(body, `can't use credential profile \"work\"`) || !strings.Contains(body, `"code":"forbidden"`) {
						t.Errorf("POST %s %v = %d %s", r.path, r.body, status, body)
					}
				}
				if r.tool == "" {
					continue
				}
				args := r.args
				if args == nil {
					args = r.body
				}
				if text, failed := s.tool(t, tok, r.tool, args); !failed || !strings.Contains(text, refusedWork) {
					t.Errorf("%s %v = %s", r.tool, args, text)
				}
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.made) > 0 {
				t.Errorf("refused requests touched %v", s.made)
			}
		})
	}
}

// A refused template build leaves the template box there was.
func TestTokenProfileLimitKeepsTemplateBox(t *testing.T) {
	s := newLimitServer(t)
	if _, err := s.setEnvironmentProfile(limitEnvironment, "work"); err != nil {
		t.Fatal(err)
	}
	tok := s.token(t, []string{"default"}).Token
	ctx := limitLogins(t.Context(), &tok)
	raw, _ := json.Marshal(api.TemplateParams{Environment: limitEnvironment, Credentials: []string{"*"}, BuildTimeout: time.Minute})
	if _, err := s.templateBuild(ctx, raw, nil); rpc.KindOf(err) != rpc.Forbidden {
		t.Fatalf("build = %v", err)
	}
	if _, err := s.store.box("app-template"); err != nil {
		t.Fatalf("the template box is gone: %v", err)
	}
}

// What the list doesn't rule out still works: a box on a profile on it, one
// with no logins wherever it is, and everything for a token with no list.
func TestTokenProfileLimitAllows(t *testing.T) {
	s := newLimitServer(t)
	limited, free := s.token(t, []string{"default"}).Secret, s.token(t, nil).Secret
	for _, tc := range []struct {
		id, secret string
		body       map[string]any
		want       []string
	}{
		{"a1", limited, map[string]any{"image": "ubuntu", "credentials": []string{"*"}}, []string{"default:*"}},
		{"a2", limited, map[string]any{"from": "on-work", "credentials": []string{"*"}, "profile": "default"}, []string{"default:*"}},
		{"a3", limited, map[string]any{"image": "ubuntu", "profile": "work"}, []string{}},
		{"a4", s.token(t, []string{}).Secret, map[string]any{"image": "ubuntu", "credentials": []string{}}, []string{}},
		{"a5", free, map[string]any{"image": "ubuntu", "credentials": []string{"*"}, "profile": "work"}, []string{"work:*"}},
	} {
		tc.body["id"] = tc.id
		if status, body := s.post(t, tc.secret, "/v1/boxes", tc.body); status != http.StatusCreated {
			t.Fatalf("%v = %d %s", tc.body, status, body)
		}
		if got, _ := s.store.boxCredentials(tc.id); got == nil || !slices.Equal(got, tc.want) {
			t.Fatalf("%s's grants = %#v, want %#v", tc.id, got, tc.want)
		}
	}
	if text, failed := s.tool(t, limited, "hutch_create_box", map[string]any{"id": "a6", "image": "ubuntu", "credentials": []string{"*"}}); failed {
		t.Fatal(text)
	}
}

// The profiles change places while a box is being made: it doesn't end up on
// the one outside the list, whatever it's called now.
func TestTokenProfileLimitDuringCreate(t *testing.T) {
	s := newLimitServer(t)
	tok := s.token(t, []string{"default"}).Secret
	s.onBoot = func() {
		for _, r := range [][2]string{{"default", "old"}, {"work", "default"}} {
			if _, err := s.updateProfile(context.Background(), api.ProfileParams{Name: r[0], Rename: r[1]}); err != nil {
				t.Error(err)
			}
		}
	}
	status, body := s.post(t, tok, "/v1/boxes", map[string]any{"id": "b1", "image": "ubuntu", "credentials": []string{"*"}})
	if status != http.StatusForbidden || !strings.Contains(body, `credential profile \"default\"`) {
		t.Fatalf("create = %d %s", status, body)
	}
	if _, err := s.store.box("b1"); err == nil {
		t.Fatal("the box was left behind")
	}
}

// Lists show only the profiles on the token's list.
func TestTokenProfileLimitLists(t *testing.T) {
	s := newLimitServer(t)
	get := func(secret, path string) int {
		t.Helper()
		resp := doHTTPJSON(t, http.MethodGet, s.url+path, secret, nil)
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, tc := range []struct {
		profiles  []string
		names     []string
		def, work int
	}{
		{nil, []string{"default", "work"}, http.StatusOK, http.StatusOK},
		{[]string{"work"}, []string{"work"}, http.StatusForbidden, http.StatusOK},
		{[]string{}, nil, http.StatusForbidden, http.StatusForbidden},
	} {
		tok := s.token(t, tc.profiles).Secret
		text, failed := s.tool(t, tok, "hutch_list_profiles", map[string]any{})
		var infos []mcpserver.ProfileInfo
		if err := json.Unmarshal([]byte(text), &infos); err != nil || failed {
			t.Fatalf("%v: hutch_list_profiles = %s", tc.profiles, text)
		}
		var names []string
		for _, p := range infos {
			names = append(names, p.Name)
		}
		if !slices.Equal(names, tc.names) {
			t.Errorf("%v: hutch_list_profiles = %v", tc.profiles, names)
		}
		for _, path := range []string{"/v1/models", "/v1/agents"} {
			if def, work := get(tok, path), get(tok, path+"?profile=work"); def != tc.def || work != tc.work {
				t.Errorf("%v: GET %s = %d, for work %d; want %d, %d", tc.profiles, path, def, work, tc.def, tc.work)
			}
		}
		if text, failed := s.tool(t, tok, "hutch_list_models", map[string]any{"profile": "work"}); failed != (tc.work != http.StatusOK) {
			t.Errorf("%v: hutch_list_models for work = %s", tc.profiles, text)
		}
	}
}

// A token's list follows its profiles: a rename moves it, a delete takes the
// name off, the last one leaves a list that allows none, and a new profile
// with the name isn't on it.
func TestTokenProfilesFollowProfiles(t *testing.T) {
	s := newLimitServer(t)
	ctx := t.Context()
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "ci"}); err != nil {
		t.Fatal(err)
	}
	one, both, free := s.token(t, []string{"ci"}), s.token(t, []string{"ci", "work"}), s.token(t, nil)
	admin := s.token(t, nil, "admin").Secret
	lists := func() map[string]json.RawMessage {
		t.Helper()
		resp := doHTTPJSON(t, http.MethodGet, s.url+"/v1/tokens", admin, nil)
		var toks []map[string]json.RawMessage
		if err := json.Unmarshal(wantStatus(t, resp, http.StatusOK, "tokens"), &toks); err != nil {
			t.Fatal(err)
		}
		out := map[string]json.RawMessage{}
		for _, tok := range toks {
			var id string
			_ = json.Unmarshal(tok["id"], &id)
			out[id] = tok["profiles"]
		}
		return out
	}
	check := func(step, wantOne, wantBoth string) {
		t.Helper()
		got := lists()
		if string(got[one.Token.ID]) != wantOne || string(got[both.Token.ID]) != wantBoth || got[free.Token.ID] != nil {
			t.Fatalf("%s: lists = %s, %s, %s; want %s, %s and none", step, got[one.Token.ID], got[both.Token.ID], got[free.Token.ID], wantOne, wantBoth)
		}
	}
	check("made", `["ci"]`, `["ci","work"]`)
	if _, err := s.updateProfile(ctx, api.ProfileParams{Name: "ci", Rename: "build"}); err != nil {
		t.Fatal(err)
	}
	check("renamed", `["build"]`, `["build","work"]`)
	if err := s.removeProfile(ctx, "build"); err != nil {
		t.Fatal(err)
	}
	check("deleted", `[]`, `["work"]`)
	for _, name := range []string{"ci", "build"} {
		if _, err := s.createProfile(ctx, api.ProfileParams{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	check("names used again", `[]`, `["work"]`)
	for _, p := range []string{"build", "ci", "default"} {
		if status, body := s.post(t, one.Secret, "/v1/boxes", map[string]any{"image": "ubuntu", "credentials": []string{"*"}, "profile": p}); status != http.StatusForbidden {
			t.Errorf("a token whose only profile was deleted made a box on %s: %d %s", p, status, body)
		}
	}
}

func TestTokenProfilesValidation(t *testing.T) {
	s := newLimitServer(t)
	admin := s.token(t, nil, "admin").Secret
	for _, tc := range []struct {
		body map[string]any
		want int
		say  string
	}{
		{map[string]any{"name": "a", "scopes": []string{"logins"}, "profiles": []string{" work ", "work", ""}}, http.StatusCreated, `"profiles":["work"]`},
		{map[string]any{"name": "a", "scopes": []string{"logins"}, "profiles": []string{}}, http.StatusCreated, `"profiles":[]`},
		{map[string]any{"name": "a", "scopes": []string{"logins"}, "profiles": []string{"nope"}}, http.StatusNotFound, "nope"},
		{map[string]any{"name": "a", "scopes": []string{"admin"}, "profiles": []string{"work"}}, http.StatusBadRequest, "admin token can't be limited"},
		{map[string]any{"name": "a", "profiles": []string{}}, http.StatusBadRequest, "admin token can't be limited"},
	} {
		if status, body := s.post(t, admin, "/v1/tokens", tc.body); status != tc.want || !strings.Contains(body, tc.say) {
			t.Errorf("%v = %d %s; want %d %s", tc.body, status, body, tc.want, tc.say)
		}
	}
}

// A database from before tokens had lists: its tokens use every profile.
func TestTokensFromBeforeProfileLists(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.createToken(api.TokenCreateParams{Name: "old", Scopes: []string{"boxes:write", "logins"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`ALTER TABLE api_tokens DROP COLUMN profiles`); err != nil {
		t.Fatal(err)
	}
	s.keyProxy.Shutdown()
	s.store.db.Close()

	if s, err = New(Config{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	defer s.store.db.Close()
	defer s.keyProxy.Shutdown()
	got, err := s.authenticateToken(tok.Secret)
	if err != nil || got.Profiles != nil {
		t.Fatalf("token = %+v, %v; want no list", got, err)
	}
	if err := s.allowProfile(limitLogins(t.Context(), got), "default"); err != nil {
		t.Fatal(err)
	}
}
