package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

const refusedLogins = "forbidden: token lacks logins scope"

// newScopeServer is a limitServer with a custom provider, "gw".
func newScopeServer(t *testing.T) *limitServer {
	t.Helper()
	s := newLimitServer(t)
	addProvider(t, s.Server, api.ProviderAddParams{Name: "gw", Protocol: "anthropic", BaseURL: "https://gw.example.com", APIKey: "sk-made-up-1234567890"})
	return s
}

// builtTemplateBox makes the template box a running build of limitCommit.
func (s *limitServer) builtTemplateBox(t *testing.T, creds []string) {
	t.Helper()
	b, err := s.store.box("app-template")
	if err == nil {
		b.State = api.BoxRunning
		err = s.store.putBox(b)
	}
	if err == nil {
		err = s.store.putMeta(b.ID, boxMeta{environment: limitEnvironment, kind: api.BoxTemplate, commits: map[string]string{api.RootPath: limitCommit}, verified: true})
	}
	if err == nil {
		err = s.store.setBoxCredentials(b.ID, creds)
	}
	var set string
	if err == nil {
		set, err = s.agentSetKey()
	}
	if err == nil {
		err = s.store.setAgents(b.ID, set)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (s *limitServer) noTemplateBox(t *testing.T) {
	t.Helper()
	if err := s.store.deleteBox("app-template", "test"); err != nil {
		t.Fatal(err)
	}
}

// Every request that would give a box a login needs the logins scope, over /v1
// and MCP. Without it nothing is made, replaced, registered or granted.
func TestGrantsNeedLoginsScope(t *testing.T) {
	type m = map[string]any
	gw, all := []string{"default:provider/gw"}, []string{"default:*"}
	noBox := func(t *testing.T, s *limitServer) { s.noTemplateBox(t) }
	built := func(t *testing.T, s *limitServer) { s.builtTemplateBox(t, all) }
	thread := m{"agent": "claude", "provider": "gw"}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *limitServer)
		path  string // /v1 path, or the MCP tool's name
		body  m
		box   string   // the box the request gives logins
		want  []string // its grants once it's allowed
	}{
		{"thread", nil, "/v1/boxes/bare/threads", thread, "bare", gw},
		{"run", nil, "/v1/boxes/bare/run", m{"agent": "claude", "provider": "gw", "prompt": "hi"}, "bare", gw},
		{"run tool", nil, "hutch_run_agent", m{"box": "bare", "agent": "claude", "provider": "gw", "prompt": "hi"}, "bare", gw},
		{"create with a thread", nil, "/v1/boxes", m{"id": "n1", "image": "ubuntu", "thread": thread}, "n1", gw},
		{"create with a thread, tool", nil, "hutch_create_box", m{"id": "n1", "image": "ubuntu", "thread": thread}, "n1", gw},
		{"create", nil, "/v1/boxes", m{"id": "n1", "image": "ubuntu", "credentials": []string{"*"}}, "n1", all},
		{"create tool", nil, "hutch_create_box", m{"id": "n1", "image": "ubuntu", "credentials": []string{"*"}}, "n1", all},
		{"run once", nil, "/v1/run", m{"image": "ubuntu", "command": "true", "credentials": []string{"*"}}, "", nil},
		{"run once tool", nil, "hutch_run_once", m{"image": "ubuntu", "command": "true", "credentials": []string{"*"}}, "", nil},
		{"fork", nil, "/v1/boxes/on-default/fork", m{"name": "n1", "credentials": []string{"*"}}, "n1", all},
		{"fork tool", nil, "hutch_fork_box", m{"box": "on-default", "name": "n1", "credentials": []string{"*"}}, "n1", all},
		{"template box", noBox, "/v1/environments/app/template-box", m{}, "app-template", all},
		{"first template build", noBox, "/v1/environments/app/template-build", m{}, "app-template", all},
		{"template build", nil, "/v1/environments/app/template-build", m{}, "app-template", all},
		{"template publish", nil, "/v1/environments/app/template-publish", m{}, "app-v2", all},
		{"template publish of a build", built, "/v1/environments/app/template-publish", m{}, "app-v2", all},
		{"environment with a template box", nil, "/v1/environments", m{"repos": []map[string]any{{"repo": "github.com/acme/new"}}, "mode": "template_box"}, "new-template", all},
		{"environment with a template", nil, "/v1/environments", m{"repos": []map[string]any{{"repo": "github.com/acme/new"}}, "mode": "publish"}, "new-v1", all},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScopeServer(t)
			if tc.setup != nil {
				tc.setup(t, s)
			}
			s.key = "k1"
			send := func(secret string) (string, bool) {
				if strings.HasPrefix(tc.path, "hutch_") {
					return s.tool(t, secret, tc.path, tc.body)
				}
				status, body := s.post(t, secret, tc.path, tc.body)
				if status >= 300 && (status != http.StatusForbidden || !strings.Contains(body, `"code":"forbidden"`)) {
					t.Errorf("%s = %d %s", tc.path, status, body)
				}
				return body, status >= 300
			}
			before := s.grants(t)
			without := s.token(t, nil, "boxes:read", "boxes:write", "exec", "run").Secret
			// Twice with one key: a refusal isn't kept as the key's result.
			for range 2 {
				if text, failed := send(without); !failed || !strings.Contains(text, refusedLogins) {
					t.Fatalf("without logins: %s", text)
				}
			}
			if len(s.made) > 0 || s.grants(t) != before {
				t.Errorf("a refused request touched %v; grants %s, were %s", s.made, s.grants(t), before)
			}
			if _, err := s.store.environment("github.com/acme/new"); err == nil {
				t.Error("a refused request registered the environment")
			}

			if text, failed := send(s.token(t, nil, "boxes:read", "boxes:write", "exec", "run", "logins").Secret); failed || strings.Contains(text, "thread_error") {
				t.Fatalf("with logins: %s", text)
			}
			if tc.box != "" {
				if got, err := s.store.boxCredentials(tc.box); err != nil || !slices.Equal(got, tc.want) {
					t.Errorf("with logins, %s's grants = %v, %v; want %v", tc.box, got, err, tc.want)
				}
			}
		})
	}
}

// grants is every box's grants, to compare.
func (s *limitServer) grants(t *testing.T) string {
	t.Helper()
	all, err := s.store.allBoxCredentials()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(all)
	return string(data)
}

// What gives a box no login it doesn't have needs no logins scope.
func TestNoGrantNeedsNoLoginsScope(t *testing.T) {
	type m = map[string]any
	// The machine's credentials setting leaves out every login.
	none := func(t *testing.T, s *limitServer) {
		if _, _, err := s.store.putConfig("user", 0, "version = 1\ncredentials = []\n"); err != nil {
			t.Fatal(err)
		}
	}
	noneNoBox := func(t *testing.T, s *limitServer) {
		none(t, s)
		s.noTemplateBox(t)
		if err := s.store.setBoxCredentials("app-v1", []string{}); err != nil {
			t.Fatal(err)
		}
	}
	// The environment's hutch.toml does.
	recipe := func(t *testing.T, s *limitServer) {
		e, err := s.store.environmentBySlug("app")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.saveRecipeFile(e.ID, recipeFileHTTPRequest{Path: "hutch.toml", Text: "credentials = []\n"}); err != nil {
			t.Fatal(err)
		}
	}
	provider := func(t *testing.T, s *limitServer) {
		if err := s.store.setBoxCredentials("bare", []string{"default:provider/gw"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *limitServer)
		path  string
		body  m
		box   string
		want  []string
	}{
		{"thread with a provider it has", provider, "/v1/boxes/bare/threads", m{"agent": "claude", "provider": "gw"}, "bare", []string{"default:provider/gw"}},
		{"run with a provider it has", provider, "/v1/boxes/bare/run", m{"agent": "claude", "provider": "gw", "prompt": "hi"}, "bare", []string{"default:provider/gw"}},
		{"run tool with a provider it has", provider, "hutch_run_agent", m{"box": "bare", "agent": "claude", "provider": "gw", "prompt": "hi"}, "bare", []string{"default:provider/gw"}},
		{"thread without a provider", nil, "/v1/boxes/bare/threads", m{"agent": "claude"}, "bare", []string{}},
		{"create", nil, "/v1/boxes", m{"id": "n1", "image": "ubuntu"}, "n1", []string{}},
		{"template box that's there", nil, "/v1/environments/app/template-box", m{}, "app-template", []string{"default:*"}},
		{"first template build", noneNoBox, "/v1/environments/app/template-build", m{}, "app-template", []string{}},
		{"template build", recipe, "/v1/environments/app/template-build", m{}, "app-template", []string{}},
		{"template publish", recipe, "/v1/environments/app/template-publish", m{}, "app-v2", []string{}},
		{"template publish of a build", func(t *testing.T, s *limitServer) { s.builtTemplateBox(t, []string{}) },
			"/v1/environments/app/template-publish", m{}, "app-v2", []string{}},
		{"environment", nil, "/v1/environments", m{"repos": []m{{"repo": "github.com/acme/new"}}}, "", nil},
		{"environment with a template box", none, "/v1/environments", m{"repos": []map[string]any{{"repo": "github.com/acme/new"}}, "mode": "template_box"}, "new-template", []string{}},
		{"environment with a template", none, "/v1/environments", m{"repos": []map[string]any{{"repo": "github.com/acme/new"}}, "mode": "publish"}, "new-v1", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScopeServer(t)
			if tc.setup != nil {
				tc.setup(t, s)
			}
			tok := s.token(t, nil, "boxes:read", "boxes:write", "exec", "run").Secret
			if strings.HasPrefix(tc.path, "hutch_") {
				if text, failed := s.tool(t, tok, tc.path, tc.body); failed {
					t.Fatal(text)
				}
			} else if status, body := s.post(t, tok, tc.path, tc.body); status >= 300 || strings.Contains(body, "thread_error") {
				t.Fatalf("%d %s", status, body)
			}
			if tc.box == "" {
				return
			}
			if got, err := s.store.boxCredentials(tc.box); err != nil || got == nil || !slices.Equal(got, tc.want) {
				t.Errorf("%s's grants = %#v, %v; want %#v", tc.box, got, err, tc.want)
			}
		})
	}
}

// Recording a provider's login checks the token again, like grantBox.
func TestAddGrantNeedsLoginsScope(t *testing.T) {
	s := newScopeServer(t)
	for _, tc := range []struct {
		scopes []string
		ok     bool
	}{
		{[]string{"boxes:read", "boxes:write", "run"}, false},
		{[]string{"boxes:read", "boxes:write", "run", "logins"}, true},
	} {
		tok := s.token(t, nil, tc.scopes...)
		ctx := limitLogins(t.Context(), &tok.Token)
		err := s.addGrant(ctx, "bare", "default:provider/gw")
		if tc.ok != (err == nil) || (!tc.ok && err.Error() != refusedLogins) {
			t.Errorf("scopes %v: %v", tc.scopes, err)
		}
		got, _ := s.store.boxCredentials("bare")
		if (len(got) > 0) != tc.ok {
			t.Errorf("scopes %v: grants = %v", tc.scopes, got)
		}
	}
}

// A token limited to some boxes, admin or not, makes them without logins: else
// it could delete its box and make it again with every one.
func TestBoxLimitedTokenGivesNoLogins(t *testing.T) {
	type m = map[string]any
	for _, scopes := range [][]string{{"admin"}, {"boxes:read", "boxes:write", "exec", "run", "logins"}} {
		s := newScopeServer(t)
		tok, err := s.createToken(api.TokenCreateParams{Name: "t", Scopes: scopes, Boxes: []string{"n1", "n2", "bare", "on-default"}})
		if err != nil {
			t.Fatal(err)
		}
		before := s.grants(t)
		for _, tc := range []struct {
			path string
			body m
		}{
			{"/v1/boxes", m{"id": "n1", "image": "ubuntu", "credentials": []string{"*"}}},
			{"/v1/boxes", m{"id": "n1", "image": "ubuntu", "thread": m{"agent": "claude", "provider": "gw"}}},
			{"/v1/run", m{"image": "ubuntu", "command": "true", "credentials": []string{"*"}}},
			{"/v1/boxes/bare/fork", m{"name": "n1", "credentials": []string{"*"}}},
			{"/v1/boxes/on-default/fork", m{"name": "n1"}},
			{"/v1/boxes", m{"id": "n1", "from": "on-default"}},
		} {
			if status, body := s.post(t, tok.Secret, tc.path, tc.body); status != http.StatusForbidden {
				t.Errorf("%v: %s %v = %d %s", scopes, tc.path, tc.body, status, body)
			}
		}
		if len(s.made) > 0 || s.grants(t) != before {
			t.Errorf("%v: refused requests touched %v; grants %s, were %s", scopes, s.made, s.grants(t), before)
		}
		for _, tc := range []struct {
			box, path string
			body      m
		}{
			{"n1", "/v1/boxes", m{"id": "n1", "image": "ubuntu"}},
			{"n2", "/v1/boxes/bare/fork", m{"name": "n2"}},
		} {
			if status, body := s.post(t, tok.Secret, tc.path, tc.body); status != http.StatusCreated {
				t.Fatalf("%v: %s = %d %s", scopes, tc.path, status, body)
			}
			if got, err := s.store.boxCredentials(tc.box); err != nil || len(got) != 0 {
				t.Errorf("%v: %s's grants = %v, %v; want none", scopes, tc.box, got, err)
			}
		}
	}
}
