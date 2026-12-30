package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// An admin /v1 caller picks a box's logins: unset is all for a new box and the
// source's for a fork, [] is none, and a fork is never granted more than its
// source had or less than its backup may hold.
func TestRequestLogins(t *testing.T) {
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{}, nil)
	for id, creds := range map[string][]string{"all": {"*"}, "none": {}, "gh": {"gh"}} {
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxRunning, Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		recordOpen(t, s, id)
		if err := s.store.setBoxCredentials(id, creds); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name      string
		requested []string
		source    string
		want      []string
		ok        bool
	}{
		{"new box unset is left to the setting", nil, "", nil, true},
		{"new box none", []string{}, "", []string{}, true},
		{"new box some", []string{"gh"}, "", []string{"gh"}, true},
		{"fork unset keeps all", nil, "all", []string{"*"}, true},
		{"fork unset keeps none", nil, "none", []string{}, true},
		{"fork unset keeps some", nil, "gh", []string{"gh"}, true},
		{"fork of unknown history unset", nil, "legacy", []string{"*"}, true},
		{"fork none of none", []string{}, "none", []string{}, true},
		{"fork widens none to all", []string{"*"}, "none", nil, false},
		{"fork widens none to gh", []string{"gh"}, "none", nil, false},
		{"fork widens gh to all", []string{"*"}, "gh", nil, false},
		{"fork widens gh to claude", []string{"gh", "claude"}, "gh", nil, false},
		{"fork narrows all to none", []string{}, "all", nil, false},
		{"fork narrows all to gh", []string{"gh"}, "all", nil, false},
		{"fork same", []string{"gh"}, "gh", []string{"gh"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, _, err := s.requestLogins(&api.APIToken{Scopes: []string{"admin"}}, tt.requested, tt.source)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
			if tt.ok && (!slices.Equal(got, tt.want) || (got == nil) != (tt.want == nil)) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

// The grants are what the box stores,
// through create, run and fork.
func TestV1CredentialsReachBoxes(t *testing.T) {
	s := newTestServer(t)
	// More boxes than the default limit lets run at once, copies among them.
	if _, _, err := s.store.putConfig("machine", 0, "version = 1\nlimits.awake_boxes = 100\n"); err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		boots = map[string]api.BootParams{}
		forks = map[string]api.ForkParams{}
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			boots[p.ID] = p
			mu.Unlock()
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, Created: time.Now().UTC()}, nil
		},
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			forks[p.ID] = p
			mu.Unlock()
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: "base", Created: time.Now().UTC()}, nil
		},
		api.BoxSave: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxFiles:        func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxRm:           func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
	}, nil)
	tok := &api.APIToken{Scopes: []string{"boxes:write", "exec", "logins"}}
	ctx := t.Context()

	// Non-admin omission grants none even with the logins scope.
	for _, tt := range []struct {
		id    string
		creds []string
		want  []string
	}{
		{"c-none", []string{}, []string{}},
		{"c-gh", []string{"gh"}, []string{"default:gh"}},
		{"c-default", nil, []string{}},
		{"c-all", []string{"*"}, []string{"default:*"}},
	} {
		if _, status, err := s.createBoxFromReq(ctx, tok, createBoxHTTPRequest{ID: tt.id, Image: "ubuntu", Egress: "deny", Credentials: tt.creds}); err != nil {
			t.Fatalf("%s: %d %v", tt.id, status, err)
		}
		if stored, _ := s.store.boxCredentials(tt.id); stored == nil || !slices.Equal(stored, tt.want) {
			t.Fatalf("%s: stored grants = %#v, want %#v", tt.id, stored, tt.want)
		}
	}

	// run: its box takes the same field.
	// The test worker serves no exec stream, so the command fails after the box exists.
	ran, _, _ := s.runOnce(ctx, tok, runOnceHTTPRequest{Command: "true", Image: "ubuntu", Egress: "deny", Keep: true})
	mu.Lock()
	var runBoots int
	for id, p := range boots {
		if id == ran.Box {
			runBoots++
			stored, _ := s.store.boxCredentials(id)
			if stored == nil || len(stored) != 0 || p.Egress != "deny" {
				t.Fatalf("run box %s: grants=%#v egress=%q; want [] and deny", id, stored, p.Egress)
			}
		}
	}
	mu.Unlock()
	if runBoots != 1 {
		t.Fatalf("run made %d boxes", runBoots)
	}

	// fork: a source with no logins gives a fork with none, and that fork can't
	// be widened by asking or by default; a source with logins can't be narrowed.
	if err := s.store.putBox(api.Box{ID: "src-none", Worker: "w1", State: api.BoxRunning, Generation: 1, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	recordOpen(t, s, "src-none")
	if err := s.store.setBoxCredentials("src-none", []string{}); err != nil {
		t.Fatal(err)
	}
	for _, req := range []forkHTTPRequest{{Name: "f-none-default"}, {Name: "f-none", Credentials: []string{}}} {
		if _, _, err := s.forkBoxFromReq(ctx, tok, "src-none", req); err != nil {
			t.Fatalf("%+v: %v", req, err)
		}
		mu.Lock()
		got := forks[req.Name].Credentials
		mu.Unlock()
		if len(got) != 0 {
			t.Fatalf("%s: fork credentials = %#v, want none", req.Name, got)
		}
		if stored, _ := s.store.boxCredentials(req.Name); stored == nil || len(stored) != 0 {
			t.Fatalf("%s: stored grants = %#v, want []", req.Name, stored)
		}
	}
	for _, creds := range [][]string{{"*"}, {"gh"}} {
		if _, status, err := s.forkBoxFromReq(ctx, tok, "src-none", forkHTTPRequest{Name: "widened", Credentials: creds}); err == nil || status != http.StatusBadRequest {
			t.Fatalf("fork widened to %v: status=%d err=%v; want 400", creds, status, err)
		}
	}
	if _, ok := forks["widened"]; ok {
		t.Fatal("a widened fork reached the worker")
	}
	// create's from takes the same rule.
	if _, status, err := s.createBoxFromReq(ctx, tok, createBoxHTTPRequest{ID: "widened2", From: "src-none", Credentials: []string{"gh"}}); err == nil || status != http.StatusBadRequest {
		t.Fatalf("create from widened: status=%d err=%v; want 400", status, err)
	}
	if _, _, err := s.createBoxFromReq(ctx, tok, createBoxHTTPRequest{ID: "from-none", From: "src-none"}); err != nil {
		t.Fatal(err)
	}
	if got := forks["from-none"].Credentials; len(got) != 0 {
		t.Fatalf("create from a no-login box granted %v by default", got)
	}
}

func TestScopedRequestLogins(t *testing.T) {
	s := newTestServer(t)
	if err := s.store.ensureWorker("w1", "host"); err != nil {
		t.Fatal(err)
	}
	for id, creds := range map[string][]string{"none": {}, "gh": {"gh"}} {
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		recordOpen(t, s, id)
		if err := s.store.setBoxCredentials(id, creds); err != nil {
			t.Fatal(err)
		}
	}
	for _, scopes := range [][]string{{"boxes:write"}, {"run"}, {"boxes:write", "logins"}} {
		tok := &api.APIToken{Scopes: scopes}
		for _, source := range []string{"", "none"} {
			got, _, err := s.requestLogins(tok, nil, source)
			if err != nil || got == nil || len(got) != 0 {
				t.Fatalf("scopes=%v source=%q: got=%#v err=%v; want []", scopes, source, got, err)
			}
		}
		// Omission must not inherit the source's grants, including for a token
		// that could have explicitly requested them.
		if _, status, err := s.requestLogins(tok, nil, "gh"); err == nil || status != http.StatusForbidden || !strings.Contains(err.Error(), "holds logins (gh)") {
			t.Fatalf("scopes=%v inherited gh: status=%d err=%v", scopes, status, err)
		}
		for _, creds := range [][]string{{"gh"}, {"*"}} {
			got, status, err := s.requestLogins(tok, creds, "")
			if tok.HasScope("logins") {
				if err != nil || !slices.Equal(got, creds) {
					t.Fatalf("scopes=%v credentials=%v: got=%v err=%v", scopes, creds, got, err)
				}
			} else if status != http.StatusForbidden || err == nil || err.Error() != "forbidden: token lacks logins scope" {
				t.Fatalf("scopes=%v credentials=%v: status=%d err=%v", scopes, creds, status, err)
			}
		}
	}
}

func TestHTTPLoginScope(t *testing.T) {
	s := newTestServer(t)
	// Synthetic machine logins exercise placeholder distribution and the keys
	// table without requiring a user's Codex or Claude account.
	for name, data := range map[string]string{
		"codex":  `{"tokens":{"access_token":"synthetic-codex-token"}}`,
		"claude": `{"claudeAiOauth":{"accessToken":"synthetic-claude-token"}}`,
	} {
		a := agents.Builtin()[name]
		files := []guestproto.File{{Path: a.Credentials[0].File, Data: []byte(data)}}
		raw, _ := json.Marshal(files)
		if _, _, err := s.store.putLayerPart(loginFilesPart(defaultProfile, name), 0, raw); err != nil {
			t.Fatal(err)
		}
		if err := s.syncSecrets(defaultProfile, a, files); err != nil {
			t.Fatal(err)
		}
	}

	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, Created: time.Now().UTC()}, nil
		},
	}, nil)
	if err := s.store.putBox(api.Box{ID: "source", Worker: "w1", State: api.BoxRunning, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	recordOpen(t, s, "source")
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	narrow, err := s.createToken(api.TokenCreateParams{Name: "narrow", Scopes: []string{"boxes:write", "exec"}})
	if err != nil {
		t.Fatal(err)
	}
	for path, asked := range map[string]map[string]any{
		"boxes":             {"image": "ubuntu"},
		"run":               {"image": "ubuntu", "command": "true"},
		"boxes/source/fork": {},
	} {
		asked["credentials"] = []string{"gh"}
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/"+path, narrow.Secret, asked)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "token lacks logins scope") || !strings.Contains(string(body), `"code":"forbidden"`) {
			t.Fatalf("%s: status=%d body=%s", path, resp.StatusCode, body)
		}
	}
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	// The public token endpoint grants logins and the resulting token can use it.
	resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/tokens", admin.Secret,
		api.TokenCreateParams{Name: "grantor", Scopes: []string{"boxes:write", "logins"}})
	var grantor api.TokenCreateResult
	if err := json.NewDecoder(resp.Body).Decode(&grantor); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || !grantor.Token.HasScope("logins") {
		t.Fatalf("create grantor: status=%d token=%+v", resp.StatusCode, grantor.Token)
	}
	session, err := s.createSessionToken(nil, time.Hour, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, secret  string
		credentials []string
		want        []string
	}{
		{"narrow", narrow.Secret, nil, []string{}},
		{"grantor-default", grantor.Secret, nil, []string{}},
		{"codex-only", grantor.Secret, []string{"codex"}, []string{"default:codex"}},
		{"admin", admin.Secret, nil, []string{"default:*"}},
		{"console", session.Secret, nil, []string{"default:*"}},
	} {
		body := map[string]any{"id": tc.id, "image": "ubuntu"}
		if tc.credentials != nil {
			body["credentials"] = tc.credentials
		}
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", tc.secret, body)
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s: status=%d body=%s", tc.id, resp.StatusCode, data)
		}
		if got, _ := s.store.boxCredentials(tc.id); got == nil || !slices.Equal(got, tc.want) {
			t.Fatalf("%s: grants=%#v want=%#v", tc.id, got, tc.want)
		}
		table, err := s.keysTable()
		if err != nil {
			t.Fatal(err)
		}
		for _, login := range []string{"default:codex", "default:claude"} {
			if keys.Granted(table.Grants[tc.id], login) != keys.Granted(tc.want, login) {
				t.Fatalf("%s proxy grants %s incorrectly: %v", tc.id, login, table.Grants[tc.id])
			}
		}
		files, err := s.boxFiles(table.Grants[tc.id])
		if err != nil {
			t.Fatal(err)
		}
		if len(tc.want) == 0 && len(files) != 0 {
			t.Fatalf("%s received login files: %v", tc.id, files)
		}
		if tc.id == "codex-only" && (len(files) != 1 || files[0].Path != agents.Builtin()["codex"].Credentials[0].File || strings.Contains(string(files[0].Data), "synthetic-codex-token")) {
			t.Fatalf("codex-only placeholder files = %v", files)
		}
	}
}

func TestExpiredTokensAreDeleted(t *testing.T) {
	s := newTestServer(t)
	expired, err := s.createSessionToken(nil, -time.Hour, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, ttl := range []string{"", "1h"} {
		if _, err := s.createToken(api.TokenCreateParams{Name: "kept" + ttl, TTL: ttl}); err != nil {
			t.Fatal(err)
		}
	}
	s.removeExpired(t.Context())
	left, err := s.store.listAPITokens()
	sessions, serr := s.store.listSessions()
	if err != nil || serr != nil || len(left) != 2 || len(sessions) != 0 {
		t.Fatalf("tokens = %+v, %v: want the expired one gone", left, err)
	}
	if _, err := s.authenticateToken(expired.Secret); err == nil {
		t.Fatal("an expired token was accepted")
	}
}
