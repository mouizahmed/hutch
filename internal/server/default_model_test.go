package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestDefaultModel(t *testing.T) {
	s := newTestServer(t)
	raw, _ := json.Marshal(api.ConfigPutParams{Name: "user", Content: "[models]\ncodex = \"gpt-6.1-sol\"\ngh = \"nope\"\n"})
	if _, err := s.configPut(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, agent, provider, model, want string }{
		{"configured default", "codex", "", "", "gpt-6.1-sol"},
		{"explicit model wins", "codex", "", "gpt-5", "gpt-5"},
		{"a custom provider keeps the agent's own default", "codex", "openrouter", "", ""},
		{"no default configured", "claude", "", "", ""},
		{"an adapter that can't choose a model ignores it", "gh", "", "", ""},
		{"unknown agent", "nobody", "", "", ""},
	} {
		if got := s.defaultModel(tc.agent, tc.provider, tc.model); got != tc.want {
			t.Errorf("%s: defaultModel(%q, %q, %q) = %q, want %q", tc.name, tc.agent, tc.provider, tc.model, got, tc.want)
		}
	}
}

func TestConfigSetUser(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	set := func(key, value string) error {
		_, err := s.configSetUser(ctx, key, &value)
		return err
	}
	if err := set("models.codex", "gpt-6.1-sol"); err != nil {
		t.Fatal(err)
	}
	if err := set("default_agent", "codex"); err != nil {
		t.Fatal(err)
	}
	if got := s.defaultModel("codex", "", ""); got != "gpt-6.1-sol" {
		t.Fatalf("models.codex = %q after set", got)
	}
	cfg, err := s.settings()
	if err != nil || cfg.String("default_agent") != "codex" {
		t.Fatalf("default_agent = %q, %v", cfg.String("default_agent"), err)
	}
	if _, err := s.configSetUser(ctx, "models.codex", nil); err != nil {
		t.Fatal(err)
	}
	if got := s.defaultModel("codex", "", ""); got != "" {
		t.Fatalf("models.codex = %q after unset", got)
	}
	for key, value := range map[string]string{"no.such.key": "x", "size.cpu": "8", "autonomy": "sometimes"} {
		if err := set(key, value); err == nil {
			t.Errorf("set %s = %s: want an error", key, value)
		}
	}
}

func TestListAgentsDefaults(t *testing.T) {
	s := newTestServer(t)
	for key, value := range map[string]string{"models.codex": "gpt-6.1-sol", "default_agent": "codex"} {
		if _, err := s.configSetUser(t.Context(), key, &value); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	s.httpListAgents(rec, httptest.NewRequest(http.MethodGet, "/v1/agents", nil), nil)
	var list []agentInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	got := map[string]agentInfo{}
	for _, a := range list {
		got[a.Name] = a
	}
	if a := got["codex"]; !a.Default || a.DefaultModel != "gpt-6.1-sol" {
		t.Errorf("codex = default %v model %q, want true gpt-6.1-sol", a.Default, a.DefaultModel)
	}
	if a := got["claude"]; a.Default || a.DefaultModel != "" {
		t.Errorf("claude = default %v model %q, want false and none", a.Default, a.DefaultModel)
	}
	if a := got["gh"]; a.Default || a.DefaultModel != "" {
		t.Errorf("gh, not an agent = default %v model %q", a.Default, a.DefaultModel)
	}
}
